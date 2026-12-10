package seal

import (
	"crypto/sha256"
	"encoding/hex"
	"errors"

	"os"
	"path/filepath"
	"strings"
	"testing"

	"version-relay/internal/store"
	"version-relay/internal/users"
)

const (
	testLayer   = "DEMO-演示项目/2026Q4/功能版本"
	testLayerB  = "DEMO-演示项目/2026Q4/正式版本"
	testVersion = testLayer + "/V1.2.0A"
)

func newLayerStore(t *testing.T) (*Store, string) {
	t.Helper()
	root := t.TempDir()
	st, err := store.New(root)
	if err != nil {
		t.Fatal(err)
	}
	ss, err := New(filepath.Join(t.TempDir(), "seals"), st, "SHA256SUMS.txt")
	if err != nil {
		t.Fatal(err)
	}
	return ss, root
}

func writeFile(t *testing.T, root, rel, content string) {
	t.Helper()
	abs := filepath.Join(root, filepath.FromSlash(rel))
	if err := os.MkdirAll(filepath.Dir(abs), 0o755); err != nil {
		t.Fatal(err)
	}
	if fi, err := os.Stat(abs); err == nil && fi.Mode()&0o200 == 0 {
		_ = os.Chmod(abs, 0o644) // sealed files are read-only; tests may rewrite
	}
	if err := os.WriteFile(abs, []byte(content), 0o644); err != nil {
		t.Fatal(err)
	}
}

// seedLayer builds 功能版本 with folders V1.2.0A (2 files), V1.2.0B
// (1 file), an empty folder and one root loose file.
func seedLayer(t *testing.T, root string) {
	t.Helper()
	writeFile(t, root, testVersion+"/app.bin", "AAAA")
	writeFile(t, root, testVersion+"/sub/readme.txt", "hello")
	writeFile(t, root, testLayer+"/V1.2.0B/tool.exe", "BBBBBB")
	writeFile(t, root, testLayer+"/root-note.txt", "loose")
	if err := os.MkdirAll(filepath.Join(root, filepath.FromSlash(testLayer+"/V1.2.0C-empty")), 0o755); err != nil {
		t.Fatal(err)
	}
}

func TestFB7SealLayerManifestComposition(t *testing.T) {
	ss, root := newLayerStore(t)
	seedLayer(t, root)
	rec, _, err := ss.SealLayer(testLayer, "alice")
	if err != nil {
		t.Fatal(err)
	}
	if rec.State != StateSealed || rec.FolderCount() != 2 {
		t.Fatalf("folders = %d, state = %s", rec.FolderCount(), rec.State)
	}
	// 2 + 1 folder files + 1 root loose file.
	if rec.FileCount != 4 || rec.RootFileCount != 1 {
		t.Fatalf("file_count = %d root = %d, want 4/1", rec.FileCount, rec.RootFileCount)
	}
	body, err := ss.LayerManifestBody(testLayer)
	if err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{"V1.2.0A/app.bin", "V1.2.0A/sub/readme.txt", "V1.2.0B/tool.exe", "root-note.txt"} {
		if !strings.Contains(body, "  "+want+"\n") {
			t.Errorf("manifest missing entry %q:\n%s", want, body)
		}
	}
	if strings.Contains(body, "V1.2.0C-empty") || strings.Contains(body, "SHA256SUMS.txt") {
		t.Errorf("manifest must not list empty folders or itself:\n%s", body)
	}
	// Root segment comes after folder segments.
	if strings.Index(body, "root-note.txt") < strings.Index(body, "V1.2.0B/tool.exe") {
		t.Error("root segment must follow folder segments")
	}
	info := ss.LayerStatus(testLayer)
	if info.State != StateSealed || !info.Frozen || info.ManifestStale {
		t.Fatalf("status = %+v", info)
	}
	// The root loose file is frozen too (writes anywhere under the layer refuse).
	if !ss.IsSealed(testLayer) || !ss.IsSealed(testVersion) || !ss.IsSealed(testLayer+"/V1.2.0C-empty") {
		t.Error("layer seal must freeze the whole layer subtree")
	}
	if ss.IsSealed(testLayerB) {
		t.Error("sibling layer must stay unsealed")
	}
}

// Regression: startup reconciliation removes a seals directory that
// holds ONLY orphan manifests — afterwards record writes must still
// succeed (the write path recreates the directory).
func TestSealAfterReconcileRemovedDir(t *testing.T) {
	root := t.TempDir()
	st, err := store.New(root)
	if err != nil {
		t.Fatal(err)
	}
	sealsDir := filepath.Join(t.TempDir(), "seals")
	if err := os.MkdirAll(sealsDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(sealsDir, "orphan.manifest"), []byte("x"), 0o644); err != nil {
		t.Fatal(err)
	}
	s, err := New(sealsDir, st, "SHA256SUMS.txt")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := s.ReconcileStartup(); err != nil {
		t.Fatal(err)
	}
	writeFile(t, root, testLayer+"/V1/a.txt", "a")
	if _, _, err := s.SealLayer(testLayer, "admin"); err != nil {
		t.Fatalf("seal after reconcile wiped dir: %v", err)
	}
	if !s.LayerFrozen(testLayer) {
		t.Fatal("layer not frozen after seal")
	}
}

func TestSealLayerZeroFoldersRefused(t *testing.T) {
	ss, root := newLayerStore(t)
	// Only a root loose file.
	writeFile(t, root, testLayer+"/only.txt", "x")
	if _, _, err := ss.SealLayer(testLayer, "alice"); !errors.Is(err, ErrNoVersionFolders) {
		t.Fatalf("err = %v, want ErrNoVersionFolders", err)
	}
	// Only an EMPTY version folder counts as 0 too (附带口径）.
	writeFile(t, root, testLayerB+"/readme.txt", "x")
	if err := os.MkdirAll(filepath.Join(root, filepath.FromSlash(testLayerB+"/V9")), 0o755); err != nil {
		t.Fatal(err)
	}
	if _, _, err := ss.SealLayer(testLayerB, "alice"); !errors.Is(err, ErrNoVersionFolders) {
		t.Fatalf("err = %v, want ErrNoVersionFolders (empty folder only)", err)
	}
}

func TestSealLayerTypeNameWhitelist(t *testing.T) {
	ss, root := newLayerStore(t)
	bad := "DEMO-演示项目/2026Q4/测试版本"
	writeFile(t, root, bad+"/V1/f.bin", "x")
	if _, _, err := ss.SealLayer(bad, "alice"); !errors.Is(err, ErrTypeName) {
		t.Fatalf("err = %v, want ErrTypeName", err)
	}
	// Version paths and layer paths are not interchangeable.
	if _, _, err := ss.SealLayer(testVersion, "alice"); !errors.Is(err, ErrNotTypeLayer) {
		t.Fatalf("err = %v, want ErrNotTypeLayer", err)
	}
}

func TestDigestSpecAndStability(t *testing.T) {
	// §1.9 worked example: entries sorted by byte order, raw bytes.
	entries := []ManifestEntry{
		{Rel: "b.txt", Size: 3, Hash: strings.Repeat("b", 64)},
		{Rel: "a.txt", Size: 1, Hash: strings.Repeat("a", 64)},
	}
	raw := "a.txt\x001\x00" + strings.Repeat("a", 64) + "\n" + "b.txt\x003\x00" + strings.Repeat("b", 64)
	sum := sha256.Sum256([]byte(raw))
	if got := Digest(entries); got != hex.EncodeToString(sum[:]) {
		t.Fatalf("Digest = %s, want %s", got, hex.EncodeToString(sum[:]))
	}

	ss, root := newLayerStore(t)
	seedLayer(t, root)
	rec1, _, err := ss.SealLayer(testLayer, "alice")
	if err != nil {
		t.Fatal(err)
	}
	digests1 := map[string]string{}
	for _, fd := range rec1.Folders {
		digests1[fd.Name] = fd.Digest
	}
	// P1c: changing an existing folder needs a delete unseal of it.
	if err := ss.UnsealLayerMode(testLayer, users.Operator{Login: "bob"}, UnsealDelete, "V1.2.0B"); err != nil {
		t.Fatal(err)
	}
	// Change ONLY folder B, reseal as another operator: A's digest
	// must be byte-identical, B's must change (§10 摘要稳定性）.
	writeFile(t, root, testLayer+"/V1.2.0B/tool.exe", "CHANGED")
	rec2, _, err := ss.SealLayer(testLayer, "carol")
	if err != nil {
		t.Fatal(err)
	}
	for _, fd := range rec2.Folders {
		switch fd.Name {
		case "V1.2.0A":
			if fd.Digest != digests1["V1.2.0A"] {
				t.Error("digest of untouched folder changed across reseal")
			}
		case "V1.2.0B":
			if fd.Digest == digests1["V1.2.0B"] {
				t.Error("digest of changed folder did not change")
			}
		}
	}
	// Rename inside a folder changes its digest.
	if err := ss.UnsealLayerMode(testLayer, users.Operator{Login: "bob"}, UnsealDelete, "V1.2.0A"); err != nil {
		t.Fatal(err)
	}
	old := filepath.Join(root, filepath.FromSlash(testVersion+"/app.bin"))
	if err := os.Rename(old, filepath.Join(root, filepath.FromSlash(testVersion+"/app2.bin"))); err != nil {
		t.Fatal(err)
	}
	rec3, _, err := ss.SealLayer(testLayer, "alice")
	if err != nil {
		t.Fatal(err)
	}
	for _, fd := range rec3.Folders {
		if fd.Name == "V1.2.0A" && fd.Digest == digests1["V1.2.0A"] {
			t.Error("rename inside folder must change its digest")
		}
	}
}

func TestExclusionListKeepsManifestStable(t *testing.T) {
	ss, root := newLayerStore(t)
	seedLayer(t, root)
	rec1, _, err := ss.SealLayer(testLayer, "alice")
	if err != nil {
		t.Fatal(err)
	}
	if err := ss.UnsealLayer(testLayer, "alice"); err != nil {
		t.Fatal(err)
	}
	// Plant exclusion-list artifacts: a legacy manifest inside a
	// folder (0.7.0 leftover) and a stray manifest-named file at the
	// root (the layer manifest itself is regenerated anyway).
	writeFile(t, root, testVersion+"/SHA256SUMS.txt", "deadbeef  fake\n")
	rec2, _, err := ss.SealLayer(testLayer, "alice")
	if err != nil {
		t.Fatal(err)
	}
	if rec2.FileCount != rec1.FileCount || rec2.ManifestSHA256 != rec1.ManifestSHA256 {
		t.Fatalf("exclusion artifacts changed the manifest: %d/%s vs %d/%s",
			rec2.FileCount, rec2.ManifestSHA256, rec1.FileCount, rec1.ManifestSHA256)
	}
	for _, fd := range rec2.Folders {
		for _, fd1 := range rec1.Folders {
			if fd.Name == fd1.Name && fd.Digest != fd1.Digest {
				t.Errorf("folder %s digest changed by exclusion artifacts", fd.Name)
			}
		}
	}
}

func TestLayerAbnormalEntryAndExits(t *testing.T) {
	ss, root := newLayerStore(t)
	seedLayer(t, root)
	if _, _, err := ss.SealLayer(testLayer, "alice"); err != nil {
		t.Fatal(err)
	}
	// External change under a seal -> verify finds it, layer goes
	// abnormal and stays frozen; JFrog-side recheck agrees.
	writeFile(t, root, testVersion+"/app.bin", "EVIL")
	diff, err := ss.VerifyLayer(testLayer)
	if err != nil {
		t.Fatal(err)
	}
	if diff.OK || len(diff.Changed) != 1 {
		t.Fatalf("diff = %+v", diff)
	}
	info := ss.LayerStatus(testLayer)
	if info.State != StateAbnormal || !info.Frozen {
		t.Fatalf("after bad verify: state = %s frozen = %v", info.State, info.Frozen)
	}
	if err := ss.VerifyFoldersRecheck(testLayer, []string{"V1.2.0A"}); !errors.Is(err, ErrSealAbnormal) {
		t.Fatalf("recheck err = %v, want ErrSealAbnormal", err)
	}
	// Exit ①: restore the content, verify clean -> back to sealed.
	writeFile(t, root, testVersion+"/app.bin", "AAAA")
	diff, err = ss.VerifyLayer(testLayer)
	if err != nil {
		t.Fatal(err)
	}
	if !diff.OK {
		t.Fatalf("restored diff = %+v", diff)
	}
	if info := ss.LayerStatus(testLayer); info.State != StateSealed {
		t.Fatalf("after restore: state = %s, want sealed", info.State)
	}
	// Exit ② (P1c, v1.5): change again; unseal is refused, only the
	// admin clear leaves the abnormal state.
	writeFile(t, root, testVersion+"/app.bin", "EVIL2")
	if _, err := ss.VerifyLayer(testLayer); err != nil {
		t.Fatal(err)
	}
	if err := ss.UnsealLayer(testLayer, "bob"); !errors.Is(err, ErrSealAbnormal) {
		t.Fatalf("unseal of abnormal layer err = %v", err)
	}
	if err := ss.ClearAbnormalBy(testLayer, users.Operator{Login: "admin"}, "已核对"); err != nil {
		t.Fatal(err)
	}
	if info := ss.LayerStatus(testLayer); info.State != StateUnsealed || info.Frozen {
		t.Fatalf("after unseal: %+v", info)
	}
}

func TestSealingStateAndStartupReconcile(t *testing.T) {
	ss, root := newLayerStore(t)
	seedLayer(t, root)
	// Simulate a crash mid-seal: record sits in "sealing".
	rec := &LayerRecord{Rel: testLayer, State: StateSealing}
	if err := ss.saveLayerRecord(rec); err != nil {
		t.Fatal(err)
	}
	writeFile(t, root, testLayer+"/SHA256SUMS.txt", "half-written")
	if info := ss.LayerStatus(testLayer); info.State != StateSealing || !info.Frozen {
		t.Fatalf("sealing state = %+v", info)
	}
	if _, _, err := ss.SealLayer(testLayer, "alice"); !errors.Is(err, ErrAlreadySealing) {
		t.Fatalf("seal while sealing: %v", err)
	}
	n, err := ss.ReconcileStartup()
	if err != nil || n != 1 {
		t.Fatalf("reconcile = %d, %v", n, err)
	}
	if info := ss.LayerStatus(testLayer); info.State != StateUnsealed {
		t.Fatalf("after reconcile: %s", info.State)
	}
	if _, err := os.Stat(filepath.Join(root, filepath.FromSlash(testLayer+"/SHA256SUMS.txt"))); !os.IsNotExist(err) {
		t.Fatal("half-written manifest must be removed by reconcile")
	}
	// And the layer seals cleanly afterwards.
	if _, _, err := ss.SealLayer(testLayer, "alice"); err != nil {
		t.Fatal(err)
	}
}

func TestLayerHistoryKept(t *testing.T) {
	ss, root := newLayerStore(t)
	seedLayer(t, root)
	if _, _, err := ss.SealLayer(testLayer, "alice"); err != nil {
		t.Fatal(err)
	}
	if err := ss.UnsealLayer(testLayer, "bob"); err != nil {
		t.Fatal(err)
	}
	if _, _, err := ss.SealLayer(testLayer, "carol"); err != nil {
		t.Fatal(err)
	}
	hist, err := ss.History(testLayer)
	if err != nil {
		t.Fatal(err)
	}
	if len(hist) != 3 || hist[0].Action != "seal" || hist[1].Action != "unseal" || hist[2].Action != "seal" {
		t.Fatalf("history = %+v", hist)
	}
	if hist[0].ManifestSHA == "" || hist[0].FolderCount != 2 || hist[0].FileCount != 4 {
		t.Fatalf("seal event incomplete: %+v", hist[0])
	}
}

// --- legacy (§7) ---

// seedLegacy seals one folder with the 0.7.0 format-1 machinery.
func seedLegacy(t *testing.T, ss *Store, root string) {
	t.Helper()
	writeFile(t, root, testVersion+"/app.bin", "AAAA")
	writeFile(t, root, testVersion+"/sub/readme.txt", "hello")
	if _, _, err := ss.Seal(testVersion, "oldop"); err != nil {
		t.Fatal(err)
	}
}

func TestLegacyRecognitionAndRelease(t *testing.T) {
	ss, root := newLayerStore(t)
	seedLegacy(t, ss, root)
	writeFile(t, root, testLayer+"/V1.2.0B/tool.exe", "BBBB")

	legacy := ss.LegacySeals(testLayer)
	if len(legacy) != 1 || legacy[0].Folder != "V1.2.0A" || !legacy[0].Effective {
		t.Fatalf("legacy = %+v", legacy)
	}
	// A legacy seal keeps its folder frozen (§7 recognition).
	if !ss.IsSealed(testVersion) {
		t.Error("legacy-sealed folder must be frozen")
	}
	if ss.IsSealed(testLayer + "/V1.2.0B") {
		t.Error("unrelated folder must not be frozen by a legacy seal")
	}
	// The layer cannot seal while a legacy seal exists.
	if _, _, err := ss.SealLayer(testLayer, "alice"); !errors.Is(err, ErrHasLegacySeals) {
		t.Fatalf("seal with legacy present: %v", err)
	}
	// The layer path itself is refused by the legacy entry (format judgement).
	if err := ss.ReleaseLegacy(testLayer, "alice"); !errors.Is(err, ErrNotLegacySeal) {
		t.Fatalf("release layer path: %v", err)
	}
	// One-click release: record flips, manifest archived away.
	if err := ss.ReleaseLegacy(testVersion, "alice"); err != nil {
		t.Fatal(err)
	}
	if ss.HasLegacySeal(testVersion) || ss.IsSealed(testVersion) {
		t.Error("folder must be free after release")
	}
	if _, err := os.Stat(filepath.Join(root, filepath.FromSlash(testVersion+"/SHA256SUMS.txt"))); !os.IsNotExist(err) {
		t.Error("legacy manifest must be archived out of the folder")
	}
	// Now the layer seals, and the new manifest contains no legacy entries.
	rec, _, err := ss.SealLayer(testLayer, "alice")
	if err != nil {
		t.Fatal(err)
	}
	if rec.FileCount != 3 { // A:2 + B:1
		t.Fatalf("file_count = %d, want 3", rec.FileCount)
	}
	// A format-2 record refuses the legacy entry.
	if err := ss.ReleaseLegacy(testVersion, "alice"); !errors.Is(err, ErrNoLegacySeal) {
		t.Fatalf("release after layer seal: %v", err)
	}
	// History carries the release.
	hist, _ := ss.History(testLayer)
	found := false
	for _, ev := range hist {
		if ev.Action == "legacy_release" && ev.Folder == "V1.2.0A" {
			found = true
		}
	}
	if !found {
		t.Fatalf("history missing legacy_release: %+v", hist)
	}
}

func TestReleaseAllLegacy(t *testing.T) {
	ss, root := newLayerStore(t)
	seedLegacy(t, ss, root)
	writeFile(t, root, testLayer+"/V1.2.0B/tool.exe", "BBBB")
	if _, _, err := ss.Seal(testLayer+"/V1.2.0B", "oldop"); err != nil {
		t.Fatal(err)
	}
	released, failed := ss.ReleaseAllLegacy(testLayer, "alice")
	if len(failed) != 0 || len(released) != 2 {
		t.Fatalf("released = %v failed = %v", released, failed)
	}
	if len(ss.LegacySeals(testLayer)) != 0 {
		t.Fatal("all legacy seals must be gone")
	}
}

func TestVerifyLayerCoversRootSegment(t *testing.T) {
	ss, root := newLayerStore(t)
	seedLayer(t, root)
	if _, _, err := ss.SealLayer(testLayer, "alice"); err != nil {
		t.Fatal(err)
	}
	// Tamper with a ROOT loose file: 校验完整性 covers the root
	// segment too (§3 附带口径）, while the per-folder recheck does not.
	writeFile(t, root, testLayer+"/root-note.txt", "tampered")
	if err := ss.VerifyFoldersRecheck(testLayer, []string{"V1.2.0A"}); err != nil {
		t.Fatalf("folder recheck must not cover root segment: %v", err)
	}
	diff, err := ss.VerifyLayer(testLayer)
	if err != nil {
		t.Fatal(err)
	}
	if diff.OK || len(diff.Changed) != 1 || diff.Changed[0] != "root-note.txt" {
		t.Fatalf("diff = %+v", diff)
	}
}
