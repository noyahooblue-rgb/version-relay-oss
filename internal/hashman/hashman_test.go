package hashman

import (
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

// fictional version dir with Chinese file names (plan §8.0 leaf level).
func buildVersionDir(t *testing.T) string {
	t.Helper()
	dir := t.TempDir()
	files := map[string]string{
		"安装说明.txt":       "虚构说明内容\n第二行\n",
		"程序包.bin":        strings.Repeat("fictional-", 1000),
		"子目录/配置文件.ini":   "[demo]\nkey=value\n",
		"子目录/数据 文件.dat":  "space in name",
		"SHA256SUMS.txt": "stale manifest must be excluded\n",
		".hidden":        "hidden file must be excluded\n",
	}
	for rel, content := range files {
		p := filepath.Join(dir, filepath.FromSlash(rel))
		if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(p, []byte(content), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	return dir
}

func TestManifestFormatAndSha256sumC(t *testing.T) {
	dir := buildVersionDir(t)
	entries, err := Collect(dir, "SHA256SUMS.txt")
	if err != nil {
		t.Fatal(err)
	}
	if len(entries) != 4 {
		t.Fatalf("Collect returned %d entries, want 4 (manifest itself + hidden excluded): %+v", len(entries), entries)
	}
	body, err := Manifest(entries)
	if err != nil {
		t.Fatal(err)
	}
	// §6.1 hard rules: LF only, no BOM, two-space separator, '/' paths.
	if strings.Contains(body, "\r") {
		t.Error("manifest contains CR")
	}
	if strings.HasPrefix(body, "\ufeff") {
		t.Error("manifest starts with BOM")
	}
	for _, line := range strings.Split(strings.TrimRight(body, "\n"), "\n") {
		if len(line) < 67 || line[64] != ' ' || line[65] != ' ' {
			t.Errorf("line not in '<hash><2 spaces><path>' form: %q", line)
		}
		if strings.Contains(line, "\\") {
			t.Errorf("line contains backslash separator: %q", line)
		}
	}
	// The real acceptance: GNU sha256sum -c must verify it in place.
	manifestPath := filepath.Join(dir, "SHA256SUMS.txt")
	if err := os.WriteFile(manifestPath, []byte(body), 0o644); err != nil {
		t.Fatal(err)
	}
	cmd := exec.Command("sha256sum", "-c", "SHA256SUMS.txt")
	cmd.Dir = dir
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("sha256sum -c failed: %v\n%s", err, out)
	}
	if got := strings.Count(string(out), ": OK"); got != 4 {
		t.Fatalf("sha256sum -c reported %d OK lines, want 4:\n%s", got, out)
	}
}

func TestCollectRejectsSymlink(t *testing.T) {
	dir := buildVersionDir(t)
	outside := filepath.Join(t.TempDir(), "outside.txt")
	if err := os.WriteFile(outside, []byte("x"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(outside, filepath.Join(dir, "link.txt")); err != nil {
		t.Skipf("symlink not permitted here: %v", err)
	}
	if _, err := Collect(dir, "SHA256SUMS.txt"); err == nil {
		t.Fatal("Collect must refuse a tree containing a symlink")
	}
}
