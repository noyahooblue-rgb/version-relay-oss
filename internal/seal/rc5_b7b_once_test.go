package seal

// rc5 batch 7b (design-rc5-field-fixes §11.2): sealing reads every
// file once. The second pass re-walks the layer (no content reads) and
// compares (file ID, size, modification time, change time) of every
// file with what was recorded around its hash; any difference fails
// the seal exactly like the old second hash pass. Files whose identity
// is unchanged since the hash cache filed them are not read at all.

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"version-relay/internal/hashcache"
)

// b7bCountReads counts content reads made by the seal pass.
func b7bCountReads(t *testing.T) *atomic.Int64 {
	t.Helper()
	n := new(atomic.Int64)
	orig := sealReadHook
	sealReadHook = func(abs string) { n.Add(1) }
	t.Cleanup(func() { sealReadHook = orig })
	return n
}

func b7bSeed(t *testing.T, root string, folders, files int) int {
	t.Helper()
	for f := 0; f < folders; f++ {
		for i := 0; i < files; i++ {
			writeFile(t, root, fmt.Sprintf("%s/V1.%d.0/lib/demo-%03d.jar", testLayer, f, i), strings.Repeat(fmt.Sprintf("%d-%d|", f, i), 500))
		}
	}
	writeFile(t, root, testLayer+"/root-note.txt", "loose")
	return folders*files + 1
}

func TestRC5B7bSealReadsEachFileOnce(t *testing.T) {
	ss, root := newLayerStore(t)
	n := b7bSeed(t, root, 3, 7)
	reads := b7bCountReads(t)
	if _, _, err := ss.SealLayer(testLayer, "alice"); err != nil {
		t.Fatal(err)
	}
	if got := reads.Load(); got != int64(n) {
		t.Fatalf("seal read file contents %d times for %d files, want once each", got, n)
	}
	// The manifest still verifies byte for byte against a full recompute.
	d, err := ss.VerifyLayer(testLayer)
	if err != nil || d == nil || !d.OK {
		t.Fatalf("verify after one-pass seal: %+v %v", d, err)
	}
}

func TestRC5B7bResealFromHashCache(t *testing.T) {
	ss, root := newLayerStore(t)
	cache, err := hashcache.Open(filepath.Join(t.TempDir(), "hashcache.db"))
	if err != nil {
		t.Fatal(err)
	}
	ss.SetHashCache(cache)
	n := b7bSeed(t, root, 2, 5)
	if _, _, err := ss.SealLayer(testLayer, "alice"); err != nil {
		t.Fatal(err)
	}
	body1, _ := ss.LayerManifestBody(testLayer)
	if err := ss.UnsealLayer(testLayer, "alice"); err != nil {
		t.Fatal(err)
	}
	writeFile(t, root, testLayer+"/V9.0.0/new.txt", "added after unseal")
	reads := b7bCountReads(t)
	if _, _, err := ss.SealLayer(testLayer, "alice"); err != nil {
		t.Fatal(err)
	}
	if got := reads.Load(); got != 1 {
		t.Fatalf("reseal read %d files, want only the 1 new one (%d unchanged from the cache)", got, n)
	}
	body2, _ := ss.LayerManifestBody(testLayer)
	if !strings.Contains(body2, "V9.0.0/new.txt") || len(body2) <= len(body1) {
		t.Fatalf("manifest after reseal:\n%s", body2)
	}
	if d, err := ss.VerifyLayer(testLayer); err != nil || !d.OK {
		t.Fatalf("verify after reseal: %+v %v", d, err)
	}
}

// Changes made after a file was hashed and before the manifest is
// final must fail the seal, without a second content pass.
func TestRC5B7bChangeDuringSealDetected(t *testing.T) {
	victim := testLayer + "/V1.1.0/lib/demo-002.jar"
	cases := map[string]func(t *testing.T, root string){
		"same size, mtime put back": func(t *testing.T, root string) {
			abs := filepath.Join(root, filepath.FromSlash(victim))
			fi, _ := os.Stat(abs)
			b, _ := os.ReadFile(abs)
			b[10] ^= 0x20
			_ = os.Chmod(abs, 0o644)
			time.Sleep(20 * time.Millisecond) // past the change-time tick
			if err := os.WriteFile(abs, b, 0o644); err != nil {
				t.Fatal(err)
			}
			if err := os.Chtimes(abs, fi.ModTime(), fi.ModTime()); err != nil {
				t.Fatal(err)
			}
		},
		"file added": func(t *testing.T, root string) {
			writeFile(t, root, testLayer+"/V1.1.0/lib/late.jar", "late")
		},
		"file removed": func(t *testing.T, root string) {
			abs := filepath.Join(root, filepath.FromSlash(victim))
			_ = os.Chmod(abs, 0o644)
			if err := os.Remove(abs); err != nil {
				t.Fatal(err)
			}
		},
	}
	for name, change := range cases {
		t.Run(name, func(t *testing.T) {
			ss, root := newLayerStore(t)
			b7bSeed(t, root, 2, 4)
			ss.SetAfterHashHook(func() { change(t, root) })
			_, _, err := ss.SealLayer(testLayer, "alice")
			if err == nil || !strings.Contains(err.Error(), "封版期间发生变化") {
				t.Fatalf("seal = %v, want the changed-during-seal refusal", err)
			}
			if st := ss.LayerStatus(testLayer).State; st != StateUnsealed {
				t.Fatalf("state after refused seal = %s", st)
			}
		})
	}
}

// A file being hashed is opened without write/delete sharing on
// Windows: another writer is refused while its hash runs.
func TestRC5B7bWriterBlockedWhileHashing(t *testing.T) {
	if runtime.GOOS != "windows" {
		t.Skip("share modes are a Windows guarantee")
	}
	ss, root := newLayerStore(t)
	b7bSeed(t, root, 1, 2)
	var blocked, tried atomic.Int64
	orig := sealReadHook
	sealReadHook = func(abs string) {
		tried.Add(1)
		f, err := os.OpenFile(abs, os.O_WRONLY, 0)
		if err == nil {
			f.Close()
			return
		}
		var pe *os.PathError
		if errors.As(err, &pe) {
			blocked.Add(1)
		}
	}
	t.Cleanup(func() { sealReadHook = orig })
	if _, _, err := ss.SealLayer(testLayer, "alice"); err != nil {
		t.Fatal(err)
	}
	if tried.Load() == 0 || blocked.Load() != tried.Load() {
		t.Fatalf("writers blocked on %d of %d files being hashed", blocked.Load(), tried.Load())
	}
}

// P2-2 & P2-3: setReadOnlyKeep must not pollute cache hit/miss counters
// and must not append duplicate records when file identity is unchanged.
func TestRC5B7bSetReadOnlyKeepNoStatsOrDuplicate(t *testing.T) {
	ss, root := newLayerStore(t)
	dbPath := filepath.Join(t.TempDir(), "hashcache.db")
	cache, err := hashcache.Open(dbPath)
	if err != nil {
		t.Fatal(err)
	}
	ss.SetHashCache(cache)
	rel := testLayer + "/V1.0.0/demo-ro.txt"
	writeFile(t, root, rel, "DEMO-readonly-content")
	abs := filepath.Join(root, filepath.FromSlash(rel))
	id, err := hashcache.Identify(abs)
	if err != nil {
		t.Fatal(err)
	}
	cache.PutID(id, rel, hashcache.Hashes{
		SHA256: strings.Repeat("a", 64),
		SHA1:   strings.Repeat("b", 40),
		MD5:    strings.Repeat("c", 32),
	})
	h0, m0 := cache.Stats()
	if err := ss.setReadOnlyKeep(abs, rel, true); err != nil {
		t.Fatal(err)
	}
	h1, m1 := cache.Stats()
	if h1 != h0 || m1 != m0 {
		t.Fatalf("setReadOnlyKeep polluted cache stats: hits %d->%d misses %d->%d", h0, h1, m0, m1)
	}
	fi1, err := os.Stat(dbPath)
	if err != nil {
		t.Fatal(err)
	}
	// Second no-op toggle (already read-only): must not append duplicate line.
	if err := ss.setReadOnlyKeep(abs, rel, true); err != nil {
		t.Fatal(err)
	}
	fi2, err := os.Stat(dbPath)
	if err != nil {
		t.Fatal(err)
	}
	if fi2.Size() != fi1.Size() {
		t.Fatalf("no-op setReadOnlyKeep appended duplicate record to hashcache.db: size %d -> %d", fi1.Size(), fi2.Size())
	}
}
