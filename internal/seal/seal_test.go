package seal

import (
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"version-relay/internal/hashman"
	"version-relay/internal/store"
)

const testVersionRel = "DEMO-演示项目/DEMO-BATCH-001/正式版本/V1.0.0-demo"

// newFixture builds a fictional four-level tree (§8.0) and a seal
// store over it.
func newFixture(t *testing.T) (*Store, string, string) {
	t.Helper()
	root := t.TempDir()
	dataDir := t.TempDir()
	st, err := store.New(root)
	if err != nil {
		t.Fatal(err)
	}
	ss, err := New(filepath.Join(dataDir, "seals"), st, "SHA256SUMS.txt")
	if err != nil {
		t.Fatal(err)
	}
	verAbs := filepath.Join(root, filepath.FromSlash(testVersionRel))
	files := map[string]string{
		"安装说明.txt":       "虚构说明\n",
		"程序包.bin":        strings.Repeat("abcd", 1024),
		"子目录/配置 (1).ini": "[demo]\n",
	}
	for rel, content := range files {
		p := filepath.Join(verAbs, filepath.FromSlash(rel))
		if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(p, []byte(content), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	return ss, root, verAbs
}

// writable clears the read-only bit the way an admin would before
// tampering (§6.3: the attribute is an auxiliary line, removable by
// hand — the hash state is the real boundary).
func writable(t *testing.T, path string) {
	t.Helper()
	if err := os.Chmod(path, 0o644); err != nil {
		t.Fatal(err)
	}
}

func TestSealChainAndManifestFormat(t *testing.T) {
	ss, _, verAbs := newFixture(t)
	rec, warnings, err := ss.Seal(testVersionRel, "tester")
	if err != nil {
		t.Fatalf("seal: %v", err)
	}
	if len(warnings) != 0 {
		t.Fatalf("seal warnings: %v", warnings)
	}
	if rec.State != StateSealed || rec.FileCount != 3 || rec.ManifestSHA256 == "" {
		t.Fatalf("record = %+v", rec)
	}
	// Files are read-only after sealing (§6.3 auxiliary line).
	fi, err := os.Stat(filepath.Join(verAbs, "程序包.bin"))
	if err != nil {
		t.Fatal(err)
	}
	if fi.Mode().Perm()&0o222 != 0 {
		t.Fatalf("sealed file still writable: %v", fi.Mode().Perm())
	}
	// The manifest passes the real GNU sha256sum check (T7).
	cmd := exec.Command("sha256sum", "-c", "SHA256SUMS.txt")
	cmd.Dir = verAbs
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("sha256sum -c: %v\n%s", err, out)
	}
	if strings.Count(string(out), ": OK") != 3 {
		t.Fatalf("sha256sum output:\n%s", out)
	}
	// Manifest format hard rules (§6.1): parseable, sorted, excludes itself.
	body, err := ss.ManifestBody(testVersionRel)
	if err != nil {
		t.Fatal(err)
	}
	pairs, err := hashman.Parse(body)
	if err != nil {
		t.Fatal(err)
	}
	if len(pairs) != 3 {
		t.Fatalf("manifest pairs = %d", len(pairs))
	}
	for _, p := range pairs {
		if p.Rel == "SHA256SUMS.txt" {
			t.Fatal("manifest lists itself")
		}
	}
	// Effective state + governing-version semantics.
	if !ss.IsSealed(testVersionRel) {
		t.Fatal("version dir not sealed")
	}
	if !ss.IsSealed(testVersionRel + "/子目录") {
		t.Fatal("subdirectory of sealed version not covered")
	}
	if ss.IsSealed("DEMO-演示项目/DEMO-BATCH-001/正式版本") {
		t.Fatal("ancestor directory wrongly sealed")
	}
	if ss.IsSealed("DEMO-演示项目/DEMO-BATCH-001/功能版本/V9.9.9") {
		t.Fatal("sibling version wrongly sealed")
	}
	// Second seal is a conflict.
	if _, _, err := ss.Seal(testVersionRel, "tester"); !errors.Is(err, ErrAlreadySealed) {
		t.Fatalf("re-seal err = %v", err)
	}
	// Clean verification.
	diff, err := ss.Verify(testVersionRel)
	if err != nil {
		t.Fatal(err)
	}
	if !diff.OK {
		t.Fatalf("verify diff = %+v", diff)
	}
}

func TestVerifyCatchesTampering(t *testing.T) {
	cases := []struct {
		name   string
		tamper func(t *testing.T, verAbs string)
		check  func(d *Diff) bool
	}{
		{
			name: "内容被改",
			tamper: func(t *testing.T, verAbs string) {
				p := filepath.Join(verAbs, "安装说明.txt")
				writable(t, p)
				if err := os.WriteFile(p, []byte("被改过的说明\n"), 0o644); err != nil {
					t.Fatal(err)
				}
			},
			check: func(d *Diff) bool { return len(d.Changed) == 1 && d.Changed[0] == "安装说明.txt" },
		},
		{
			name: "改内容并回滚 mtime",
			tamper: func(t *testing.T, verAbs string) {
				p := filepath.Join(verAbs, "程序包.bin")
				fi, _ := os.Stat(p)
				writable(t, p)
				// Same length, different bytes; then roll mtime back
				// to the exact pre-tamper value (§6.5 attack).
				if err := os.WriteFile(p, []byte(strings.Repeat("wxyz", 1024)), 0o644); err != nil {
					t.Fatal(err)
				}
				if err := os.Chtimes(p, fi.ModTime(), fi.ModTime()); err != nil {
					t.Fatal(err)
				}
			},
			check: func(d *Diff) bool { return len(d.Changed) == 1 && d.Changed[0] == "程序包.bin" },
		},
		{
			name: "文件被删",
			tamper: func(t *testing.T, verAbs string) {
				if err := os.Remove(filepath.Join(verAbs, "子目录", "配置 (1).ini")); err != nil {
					t.Fatal(err)
				}
			},
			check: func(d *Diff) bool { return len(d.Missing) == 1 && d.Missing[0] == "子目录/配置 (1).ini" },
		},
		{
			name: "新增文件",
			tamper: func(t *testing.T, verAbs string) {
				if err := os.WriteFile(filepath.Join(verAbs, "偷塞.txt"), []byte("x"), 0o644); err != nil {
					t.Fatal(err)
				}
			},
			check: func(d *Diff) bool { return len(d.Extra) == 1 && d.Extra[0] == "偷塞.txt" },
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			ss, _, verAbs := newFixture(t)
			if _, _, err := ss.Seal(testVersionRel, "tester"); err != nil {
				t.Fatal(err)
			}
			tc.tamper(t, verAbs)
			diff, err := ss.Verify(testVersionRel)
			if err != nil {
				t.Fatal(err)
			}
			if diff.OK || !tc.check(diff) {
				t.Fatalf("diff = %+v", diff)
			}
		})
	}
}

func TestManifestBodyTamperDetected(t *testing.T) {
	ss, _, verAbs := newFixture(t)
	if _, _, err := ss.Seal(testVersionRel, "tester"); err != nil {
		t.Fatal(err)
	}
	// Rewrite the manifest so it "agrees" with a tampered file: the
	// service-private body hash must expose it before any use (§6.2).
	mp := filepath.Join(verAbs, "SHA256SUMS.txt")
	body, _ := os.ReadFile(mp)
	forged := strings.Replace(string(body), "  ", "  ", 1)
	forged = strings.Replace(forged, string(body[0:1]), map[string]string{"a": "b", "b": "a"}[string(body[0:1])], 1)
	if forged == string(body) {
		// First char was neither a nor b; flip it to a different hex digit.
		repl := "0"
		if body[0] == '0' {
			repl = "1"
		}
		forged = repl + string(body[1:])
	}
	if err := os.WriteFile(mp, []byte(forged), 0o644); err != nil {
		t.Fatal(err)
	}
	diff, err := ss.Verify(testVersionRel)
	if err != nil {
		t.Fatal(err)
	}
	if !diff.ManifestTampered {
		t.Fatalf("diff = %+v, want manifest_tampered", diff)
	}
	if _, err := ss.ManifestBody(testVersionRel); !errors.Is(err, ErrManifestTampered) {
		t.Fatalf("ManifestBody err = %v", err)
	}
	// Status semantics for a forged body: the file set still matches
	// the record, so this is tamper evidence — the directory stays
	// sealed (fail-closed) and is flagged, never silently degraded
	// to unsealed.
	info := ss.Status(testVersionRel)
	if !info.Sealed || !info.ManifestTampered {
		t.Fatalf("status = %+v", info)
	}
	if !ss.IsSealed(testVersionRel) {
		t.Fatal("tampered manifest unlocked the directory")
	}
}

func TestFB1UnsealAndReseal(t *testing.T) {
	ss, _, verAbs := newFixture(t)
	if _, _, err := ss.Seal(testVersionRel, "tester"); err != nil {
		t.Fatal(err)
	}
	if err := ss.Unseal(testVersionRel, "tester"); err != nil {
		t.Fatal(err)
	}
	if ss.IsSealed(testVersionRel) {
		t.Fatal("still sealed after unseal")
	}
	// Read-only cleared.
	fi, _ := os.Stat(filepath.Join(verAbs, "程序包.bin"))
	if fi.Mode().Perm()&0o200 == 0 {
		t.Fatal("file still read-only after unseal")
	}
	// Unsealing twice is an error.
	if err := ss.Unseal(testVersionRel, "tester"); !errors.Is(err, ErrNotSealed) {
		t.Fatalf("second unseal err = %v", err)
	}
	// Verify on an unsealed version refuses.
	if _, err := ss.Verify(testVersionRel); !errors.Is(err, ErrNotSealed) {
		t.Fatalf("verify unsealed err = %v", err)
	}
	// Modify, re-seal: the manifest is regenerated to the new content.
	p := filepath.Join(verAbs, "安装说明.txt")
	if err := os.WriteFile(p, []byte("第二版说明\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if _, _, err := ss.Seal(testVersionRel, "tester"); err != nil {
		t.Fatalf("re-seal: %v", err)
	}
	diff, err := ss.Verify(testVersionRel)
	if err != nil || !diff.OK {
		t.Fatalf("verify after re-seal: diff=%+v err=%v", diff, err)
	}
}

func TestStaleFingerprintAfterDirectorySwap(t *testing.T) {
	ss, root, verAbs := newFixture(t)
	if _, _, err := ss.Seal(testVersionRel, "tester"); err != nil {
		t.Fatal(err)
	}
	// Out-of-band: the whole version directory is replaced by a
	// different one at the same path (§6.2 misattribution scenario).
	if err := os.RemoveAll(verAbs); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(verAbs, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(verAbs, "别的东西.txt"), []byte("x"), 0o644); err != nil {
		t.Fatal(err)
	}
	info := ss.Status(testVersionRel)
	if info.Sealed {
		t.Fatal("swapped directory inherited the seal")
	}
	if !info.Stale {
		t.Fatalf("status = %+v, want stale", info)
	}
	if ss.IsSealed(testVersionRel) {
		t.Fatal("IsSealed true for swapped directory")
	}
	_ = root
}
