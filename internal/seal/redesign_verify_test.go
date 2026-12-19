package seal

// Redesign v2 batch 5: VerifyLayerQuick (publish path) and the
// parallel full reads of VerifyLayer / VerifyFoldersRecheck.

import (
	"errors"
	"os"
	"path/filepath"
	"testing"

	"version-relay/internal/hashcache"
	"version-relay/internal/users"
)

func b5Store(t *testing.T, withCache bool) (*Store, string, int) {
	t.Helper()
	ss, root := newLayerStore(t)
	if withCache {
		cache, err := hashcache.Open(filepath.Join(t.TempDir(), "hashcache.db"))
		if err != nil {
			t.Fatal(err)
		}
		ss.SetHashCache(cache)
	}
	n := b7bSeed(t, root, 4, 6)
	if _, _, err := ss.SealLayer(testLayer, "alice"); err != nil {
		t.Fatal(err)
	}
	return ss, root, n
}

func TestRedesignB5QuickVerifyReadsNothingAfterSeal(t *testing.T) {
	ss, _, _ := b5Store(t, true)
	before := ContentReads()
	d, err := ss.VerifyLayerQuick(testLayer)
	if err != nil || !d.OK {
		t.Fatalf("quick verify: %+v %v", d, err)
	}
	if got := ContentReads() - before; got != 0 {
		t.Fatalf("quick verify read %d files, want 0", got)
	}
}

func TestRedesignB5QuickVerifyWithoutCacheReadsEverything(t *testing.T) {
	ss, _, n := b5Store(t, false)
	before := ContentReads()
	if d, err := ss.VerifyLayerQuick(testLayer); err != nil || !d.OK {
		t.Fatalf("quick verify: %+v %v", d, err)
	}
	if got := ContentReads() - before; got != int64(n) {
		t.Fatalf("quick verify without cache read %d files, want all %d", got, n)
	}
}

func TestRedesignB5FullVerifyStillReadsEverything(t *testing.T) {
	ss, _, n := b5Store(t, true)
	before := ContentReads()
	if d, err := ss.VerifyLayer(testLayer); err != nil || !d.OK {
		t.Fatalf("full verify: %+v %v", d, err)
	}
	if got := ContentReads() - before; got != int64(n) {
		t.Fatalf("full verify read %d files, want all %d (never from the cache)", got, n)
	}
}

func TestRedesignB5QuickVerifyCatchesChanges(t *testing.T) {
	victim := testLayer + "/V1.2.0/lib/demo-003.jar"
	cases := map[string]struct {
		mutate func(t *testing.T, root string)
		check  func(d *LayerDiff) bool
	}{
		"same size, mtime put back": {func(t *testing.T, root string) {
			abs := filepath.Join(root, filepath.FromSlash(victim))
			fi, _ := os.Stat(abs)
			b, _ := os.ReadFile(abs)
			b[3] ^= 0x20
			writeFile(t, root, victim, string(b))
			_ = os.Chtimes(abs, fi.ModTime(), fi.ModTime())
		}, func(d *LayerDiff) bool { return len(d.Changed) == 1 && d.Changed[0] == "V1.2.0/lib/demo-003.jar" }},
		"file added": {func(t *testing.T, root string) {
			writeFile(t, root, testLayer+"/V1.2.0/lib/sneaky.jar", "x")
		}, func(d *LayerDiff) bool { return len(d.Extra) == 1 }},
		"file removed": {func(t *testing.T, root string) {
			abs := filepath.Join(root, filepath.FromSlash(victim))
			_ = os.Chmod(abs, 0o644)
			if err := os.Remove(abs); err != nil {
				t.Fatal(err)
			}
		}, func(d *LayerDiff) bool { return len(d.Missing) == 1 }},
	}
	for name, c := range cases {
		t.Run(name, func(t *testing.T) {
			ss, root, _ := b5Store(t, true)
			c.mutate(t, root)
			d, err := ss.VerifyLayerQuick(testLayer)
			if err != nil || d.OK || !c.check(d) {
				t.Fatalf("quick verify after %s: %+v %v", name, d, err)
			}
			if lr := ss.LayerRecordOf(testLayer); lr == nil || lr.State != StateAbnormal {
				t.Fatalf("layer = %+v, want abnormal", lr)
			}
		})
	}
}

func TestRedesignB5QuickVerifyNeverClearsAbnormal(t *testing.T) {
	ss, root, _ := b5Store(t, true)
	victim := filepath.Join(root, filepath.FromSlash(testLayer+"/V1.0.0/lib/demo-000.jar"))
	orig, _ := os.ReadFile(victim)
	writeFile(t, root, testLayer+"/V1.0.0/lib/demo-000.jar", "tampered")
	if d, _ := ss.VerifyLayerQuick(testLayer); d == nil || d.OK {
		t.Fatalf("want a diff, got %+v", d)
	}
	writeFile(t, root, testLayer+"/V1.0.0/lib/demo-000.jar", string(orig)) // put back
	if _, err := ss.VerifyLayerQuick(testLayer); !errors.Is(err, ErrSealAbnormal) {
		t.Fatalf("quick verify on an abnormal layer: err = %v, want ErrSealAbnormal", err)
	}
	if lr := ss.LayerRecordOf(testLayer); lr.State != StateAbnormal {
		t.Fatalf("quick verify moved the layer to %s", lr.State)
	}
	// Only the full verify brings it back.
	if d, err := ss.VerifyLayer(testLayer); err != nil || !d.OK {
		t.Fatalf("full verify after restore: %+v %v", d, err)
	}
	if lr := ss.LayerRecordOf(testLayer); lr.State != StateSealed {
		t.Fatalf("after full verify: %s, want sealed", lr.State)
	}
}

func TestRedesignB5ParallelRecheckReadsAndCatches(t *testing.T) {
	ss, root, _ := b5Store(t, true)
	before := ContentReads()
	if err := ss.VerifyFoldersRecheck(testLayer, []string{"V1.0.0", "V1.3.0"}); err != nil {
		t.Fatal(err)
	}
	if got := ContentReads() - before; got != 12 {
		t.Fatalf("recheck read %d files, want 12 (2 folders x 6, always full)", got)
	}
	writeFile(t, root, testLayer+"/V1.3.0/lib/demo-005.jar", "changed")
	err := ss.VerifyFoldersRecheck(testLayer, []string{"V1.0.0", "V1.3.0"})
	if !errors.Is(err, ErrSealAbnormal) {
		t.Fatalf("recheck after change: %v, want ErrSealAbnormal", err)
	}
}

// Batch 4 review P1-1: closing the delete window of the last version.
func TestRedesignB4RevReleaseEmptyAfterDelete(t *testing.T) {
	for _, tamper := range []bool{false, true} {
		ss, root := newLayerStore(t)
		writeFile(t, root, testLayer+"/V1.0.0/a.jar", "only")
		writeFile(t, root, testLayer+"/note.txt", "root")
		if _, _, err := ss.SealLayer(testLayer, "alice"); err != nil {
			t.Fatal(err)
		}
		op := users.Operator{Login: "alice"}
		if err := ss.ReleaseEmptyAfterDelete(testLayer, op); err == nil {
			t.Fatal("a sealed layer has no delete window to close")
		}
		if err := ss.UnsealLayerMode(testLayer, op, UnsealDelete, "V1.0.0"); err != nil {
			t.Fatal(err)
		}
		if err := ss.ReleaseEmptyAfterDelete(testLayer, op); err == nil {
			t.Fatal("the version is still there")
		}
		if err := os.RemoveAll(filepath.Join(root, filepath.FromSlash(testLayer+"/V1.0.0"))); err != nil {
			t.Fatal(err)
		}
		if tamper {
			writeFile(t, root, testLayer+"/note.txt", "changed")
		}
		err := ss.ReleaseEmptyAfterDelete(testLayer, op)
		lr := ss.LayerRecordOf(testLayer)
		if tamper {
			if err == nil || lr.Guard == nil {
				t.Fatalf("a changed layer root must keep the window: %v %+v", err, lr)
			}
			continue
		}
		if err != nil || lr.State != StateUnsealed || lr.Guard != nil {
			t.Fatalf("release: %v %+v", err, lr)
		}
	}
}
