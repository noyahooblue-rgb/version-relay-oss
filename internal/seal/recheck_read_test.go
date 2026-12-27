package seal

import (
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"version-relay/internal/atomicfile"
)

// 0.9.3: a file that cannot be read right now stops the push, but does
// not turn the layer into 需要处理.
func TestRecheckReadErrorKeepsLayerSealed(t *testing.T) {
	ss, root := newLayerStore(t)
	seedLayer(t, root)
	if _, _, err := ss.SealLayer(testLayer, "alice"); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { recheckHashFn, readManifestFn = hashFilesParallel, atomicfile.ReadFile })
	manifest := filepath.Join(root, filepath.FromSlash(testLayer), ss.manifestName)
	aside := manifest + ".aside"
	if err := os.Rename(manifest, aside); err != nil {
		t.Fatal(err)
	}
	if err := os.Mkdir(manifest, 0o755); err != nil { // there, but not readable as a file
		t.Fatal(err)
	}
	check := func(folder string) {
		t.Helper()
		err := ss.VerifyFoldersRecheck(testLayer, []string{folder})
		if err == nil || errors.Is(err, ErrSealAbnormal) || errors.Is(err, ErrManifestTampered) || strings.Contains(err.Error(), root) {
			t.Fatalf("want a retryable reason without a path, got %v", err)
		}
		if st := ss.LayerStatus(testLayer).State; st != StateSealed {
			t.Fatalf("state = %s, want sealed", st)
		}
	}
	check("V1.2.0A")
	if err := os.Remove(manifest); err != nil {
		t.Fatal(err)
	}
	if err := os.Rename(aside, manifest); err != nil {
		t.Fatal(err)
	}
	recheckHashFn = func(paths []string) ([]string, error) { // listed, but held by a scanner
		return nil, &fs.PathError{Op: "open", Path: paths[0], Err: errors.New("sharing violation")}
	}
	check("V1.2.0A")
	recheckHashFn = hashFilesParallel
	readManifestFn = func(p string) ([]byte, error) {
		return nil, &fs.PathError{Op: "open", Path: p, Err: errors.New("sharing violation")}
	}
	info := ss.LayerStatus(testLayer) // asked before a push starts
	if info.Unreadable == "" || info.ManifestStale || strings.Contains(info.Unreadable, root) {
		t.Fatalf("a manifest that cannot be read is not a missing one: %+v", info)
	}
	if _, err := ss.LayerManifestBody(testLayer); err == nil || strings.Contains(err.Error(), root) {
		t.Fatalf("LayerManifestBody: %v", err)
	}
	for _, verify := range []func(string) (*LayerDiff, error){ss.VerifyLayer, ss.VerifyLayerQuick} { // the page; one-click publish
		if _, err := verify(testLayer); err == nil || !strings.Contains(err.Error(), SealUnchanged) || strings.Contains(err.Error(), root) {
			t.Fatalf("verify: %v", err)
		}
	}
	readManifestFn = atomicfile.ReadFile
	check(strings.Repeat("V", 300)) // a folder the file system cannot open
	if err := ss.VerifyFoldersRecheck(testLayer, []string{"V1.2.0A"}); err != nil {
		t.Fatalf("the push must work again: %v", err)
	}
	// A manifest that is really gone still needs an admin.
	if err := os.Remove(manifest); err != nil {
		t.Fatal(err)
	}
	if err := ss.VerifyFoldersRecheck(testLayer, []string{"V1.2.0A"}); !errors.Is(err, ErrManifestTampered) {
		t.Fatalf("missing manifest: %v", err)
	}
	if st := ss.LayerStatus(testLayer).State; st != StateAbnormal {
		t.Fatalf("state = %s, want abnormal", st)
	}
}

// On Windows hashOne reports a held file as errFileBusy, without the
// path error it came from.
func TestRecheckReadErrorKnowsBusyFile(t *testing.T) {
	err := recheckReadError(fmt.Errorf("计算 a.jar 的哈希失败: %w", errFileBusy), "版本里的文件")
	if err == nil || !strings.Contains(err.Error(), SealUnchanged) {
		t.Fatalf("err = %v", err)
	}
	if err := recheckReadError(errChangedDuringSeal, "版本里的文件"); err != nil {
		t.Fatalf("changed content is not a read error: %v", err)
	}
}
