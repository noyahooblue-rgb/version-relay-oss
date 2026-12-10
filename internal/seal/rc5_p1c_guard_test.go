package seal

import (
	"errors"
	"os"
	"path/filepath"
	"testing"

	"version-relay/internal/users"
)

// Phase 1 P1c-1 (overall design v1.5, 发错了怎么补救): the two
// unseal modes persist a guard in the layer record; reseal checks
// the locked folders and the root against it.

func p1cOp(login string) users.Operator { return users.Operator{Login: login} }

func p1cWritable(t *testing.T, root, rel string) bool {
	t.Helper()
	fi, err := os.Stat(filepath.Join(root, filepath.FromSlash(rel)))
	if err != nil {
		t.Fatal(err)
	}
	return fi.Mode()&0o200 != 0
}

func p1cSealed(t *testing.T) (*Store, string, *LayerRecord) {
	t.Helper()
	ss, root := newLayerStore(t)
	seedLayer(t, root)
	rec, _, err := ss.SealLayer(testLayer, "alice")
	if err != nil {
		t.Fatal(err)
	}
	return ss, root, rec
}

func p1cGuard(t *testing.T, ss *Store) *UnsealGuard {
	t.Helper()
	info := ss.LayerStatus(testLayer)
	if info.Record == nil {
		t.Fatal("no layer record")
	}
	return info.Record.Guard
}

func TestP1cAppendUnsealLocksExistingFolders(t *testing.T) {
	ss, root, sealed := p1cSealed(t)
	if err := ss.UnsealLayerMode(testLayer, p1cOp("bob"), UnsealAppend, ""); err != nil {
		t.Fatal(err)
	}
	if st := ss.LayerStatus(testLayer).State; st != StateUnsealed {
		t.Fatalf("state %s, want unsealed", st)
	}
	g := p1cGuard(t, ss)
	if g == nil || g.Mode != UnsealAppend || g.Target != "" {
		t.Fatalf("guard = %+v", g)
	}
	if len(g.Locked) != len(sealed.Folders) {
		t.Fatalf("locked %+v, want %+v", g.Locked, sealed.Folders)
	}
	for i := range g.Locked {
		if g.Locked[i] != sealed.Folders[i] {
			t.Fatalf("locked[%d] = %+v, want %+v", i, g.Locked[i], sealed.Folders[i])
		}
	}
	if g.RootDigest != sealed.RootDigest || g.RootFileCount != sealed.RootFileCount {
		t.Fatalf("root baseline %s/%d, want %s/%d", g.RootDigest, g.RootFileCount, sealed.RootDigest, sealed.RootFileCount)
	}
	// Read-only stays on (v1.4: append does not lift it).
	for _, rel := range []string{testVersion + "/app.bin", testLayer + "/V1.2.0B/tool.exe", testLayer + "/root-note.txt"} {
		if p1cWritable(t, root, rel) {
			t.Errorf("%s became writable after an append unseal", rel)
		}
	}
	for path, blocked := range map[string]bool{
		testLayer:                    true, // a loose file at the layer root
		testVersion:                  true,
		testVersion + "/sub":         true,
		testLayer + "/V1.2.0B/x":     true,
		testLayer + "/V1.2.0C-empty": true,  // existing, even if empty
		testLayer + "/V1.3.0":        false, // a new version folder
		testLayer + "/V1.3.0/lib":    false,
		"DEMO-演示项目/2026Q4/正式版本/V1":   false, // another layer
	} {
		if got := ss.WindowRefusal(path) != ""; got != blocked {
			t.Errorf("WindowRefusal(%s) blocked=%v, want %v", path, got, blocked)
		}
	}
	// A new folder may be added and the layer resealed.
	writeFile(t, root, testLayer+"/V1.3.0/new.bin", "NEW")
	rec, _, err := ss.SealLayer(testLayer, "bob")
	if err != nil {
		t.Fatalf("reseal with only a new folder: %v", err)
	}
	if rec.Guard != nil || p1cGuard(t, ss) != nil {
		t.Fatal("guard not cleared by a successful reseal")
	}
	if ss.WindowRefusal(testVersion) != "" {
		t.Fatal("window refusal still active on a sealed layer")
	}
	if len(rec.Folders) != 3 {
		t.Fatalf("folders after reseal = %+v", rec.Folders)
	}
}

func TestP1cDeleteUnsealOnlyTarget(t *testing.T) {
	ss, root, sealed := p1cSealed(t)
	for _, bad := range []string{"", "V9.9.9", "V1.2.0C-empty", "../x", "V1.2.0B/sub"} {
		if err := ss.UnsealLayerMode(testLayer, p1cOp("admin"), UnsealDelete, bad); !errors.Is(err, ErrUnsealTarget) {
			t.Fatalf("delete unseal target %q: err = %v, want ErrUnsealTarget", bad, err)
		}
	}
	if err := ss.UnsealLayerMode(testLayer, p1cOp("admin"), "both", ""); !errors.Is(err, ErrUnsealMode) {
		t.Fatalf("unknown mode err = %v", err)
	}
	if st := ss.LayerStatus(testLayer).State; st != StateSealed {
		t.Fatalf("refused unseal changed the state to %s", st)
	}
	if err := ss.UnsealLayerMode(testLayer, p1cOp("admin"), UnsealDelete, "V1.2.0B"); err != nil {
		t.Fatal(err)
	}
	g := p1cGuard(t, ss)
	if g == nil || g.Mode != UnsealDelete || g.Target != "V1.2.0B" {
		t.Fatalf("guard = %+v", g)
	}
	if !p1cWritable(t, root, testLayer+"/V1.2.0B/tool.exe") {
		t.Error("delete target still read-only")
	}
	if p1cWritable(t, root, testVersion+"/app.bin") || p1cWritable(t, root, testLayer+"/root-note.txt") {
		t.Error("delete unseal lifted read-only outside the target")
	}
	for path, blocked := range map[string]bool{
		testLayer:                 true,
		testVersion:               true,
		testLayer + "/V1.2.0B":    false,
		testLayer + "/V1.2.0B/x":  false,
		testLayer + "/V1.3.0":     true, // no other new folders in a delete window
		testLayer + "/V1.2.0C-e2": true,
	} {
		if got := ss.WindowRefusal(path) != ""; got != blocked {
			t.Errorf("WindowRefusal(%s) blocked=%v, want %v", path, got, blocked)
		}
	}
	// Delete and re-upload the target under the same name.
	if err := os.RemoveAll(filepath.Join(root, filepath.FromSlash(testLayer+"/V1.2.0B"))); err != nil {
		t.Fatal(err)
	}
	writeFile(t, root, testLayer+"/V1.2.0B/tool.exe", "FIXED")
	rec, _, err := ss.SealLayer(testLayer, "admin")
	if err != nil {
		t.Fatalf("reseal after re-upload: %v", err)
	}
	for _, fd := range rec.Folders {
		if fd.Name == "V1.2.0A" && fd.Digest != sealed.Folders[0].Digest {
			t.Fatal("locked folder digest moved")
		}
	}
	if rec.Guard != nil {
		t.Fatal("guard kept after a good reseal")
	}
}

func TestP1cDeleteTargetMayStayDeleted(t *testing.T) {
	ss, root, _ := p1cSealed(t)
	if err := ss.UnsealLayerMode(testLayer, p1cOp("admin"), UnsealDelete, "V1.2.0B"); err != nil {
		t.Fatal(err)
	}
	if err := os.RemoveAll(filepath.Join(root, filepath.FromSlash(testLayer+"/V1.2.0B"))); err != nil {
		t.Fatal(err)
	}
	rec, _, err := ss.SealLayer(testLayer, "admin")
	if err != nil {
		t.Fatalf("reseal without the deleted target: %v", err)
	}
	if len(rec.Folders) != 1 || rec.Folders[0].Name != "V1.2.0A" {
		t.Fatalf("layer folders = %+v, want only V1.2.0A", rec.Folders)
	}
}

func TestP1cResealMismatchGoesAbnormal(t *testing.T) {
	cases := map[string]struct {
		mode, target string
		change       func(t *testing.T, root string)
	}{
		"append: locked file changed": {UnsealAppend, "", func(t *testing.T, root string) {
			writeFile(t, root, testVersion+"/app.bin", "EVIL")
		}},
		"append: file added to a locked folder": {UnsealAppend, "", func(t *testing.T, root string) {
			writeFile(t, root, testVersion+"/sub/extra.txt", "x")
		}},
		"append: locked folder removed": {UnsealAppend, "", func(t *testing.T, root string) {
			_ = os.Chmod(filepath.Join(root, filepath.FromSlash(testLayer+"/V1.2.0B/tool.exe")), 0o644)
			if err := os.RemoveAll(filepath.Join(root, filepath.FromSlash(testLayer+"/V1.2.0B"))); err != nil {
				t.Fatal(err)
			}
		}},
		"append: root file changed": {UnsealAppend, "", func(t *testing.T, root string) {
			writeFile(t, root, testLayer+"/root-note.txt", "changed")
		}},
		"append: root file added": {UnsealAppend, "", func(t *testing.T, root string) {
			writeFile(t, root, testLayer+"/second-note.txt", "x")
		}},
		"delete: other folder changed": {UnsealDelete, "V1.2.0B", func(t *testing.T, root string) {
			writeFile(t, root, testVersion+"/app.bin", "EVIL")
		}},
		"delete: new folder besides the target": {UnsealDelete, "V1.2.0B", func(t *testing.T, root string) {
			writeFile(t, root, testLayer+"/V1.3.0/new.bin", "x")
		}},
	}
	for name, c := range cases {
		t.Run(name, func(t *testing.T) {
			ss, root, _ := p1cSealed(t)
			if err := ss.UnsealLayerMode(testLayer, p1cOp("bob"), c.mode, c.target); err != nil {
				t.Fatal(err)
			}
			c.change(t, root)
			if _, _, err := ss.SealLayer(testLayer, "bob"); !errors.Is(err, ErrResealMismatch) {
				t.Fatalf("reseal err = %v, want ErrResealMismatch", err)
			}
			info := ss.LayerStatus(testLayer)
			if info.State != StateAbnormal || !info.Frozen || info.Record.AbnormalReason == "" {
				t.Fatalf("after mismatch: %+v", info)
			}
			if info.Record.Guard == nil {
				t.Fatal("guard dropped by a refused reseal")
			}
			hist, _ := ss.History(testLayer)
			if len(hist) == 0 || hist[len(hist)-1].Action != "reseal_refused" || hist[len(hist)-1].Detail == "" {
				t.Fatalf("history tail = %+v", hist)
			}
			// Neither unseal nor verify may clear it.
			if err := ss.UnsealLayerMode(testLayer, p1cOp("bob"), UnsealAppend, ""); !errors.Is(err, ErrSealAbnormal) {
				t.Fatalf("unseal from abnormal err = %v", err)
			}
			if _, err := ss.VerifyLayer(testLayer); !errors.Is(err, ErrResealMismatch) {
				t.Fatalf("verify err = %v, want ErrResealMismatch", err)
			}
			if _, _, err := ss.SealLayer(testLayer, "bob"); !errors.Is(err, ErrSealAbnormal) {
				t.Fatalf("seal from abnormal err = %v", err)
			}
			if st := ss.LayerStatus(testLayer).State; st != StateAbnormal {
				t.Fatalf("state %s after refused exits", st)
			}
			// Only the admin clear leaves it: unsealed, no guard, writable.
			if err := ss.ClearAbnormalBy(testLayer, p1cOp("admin"), ""); !errors.Is(err, ErrClearReason) {
				t.Fatalf("clear without reason err = %v", err)
			}
			if err := ss.ClearAbnormalBy(testLayer, p1cOp("admin"), "已核对内容"); err != nil {
				t.Fatal(err)
			}
			info = ss.LayerStatus(testLayer)
			if info.State != StateUnsealed || info.Frozen || info.Record.Guard != nil {
				t.Fatalf("after clear: %+v guard=%+v", info, info.Record.Guard)
			}
			if !p1cWritable(t, root, testLayer+"/root-note.txt") {
				t.Fatal("clear left files read-only")
			}
			hist, _ = ss.History(testLayer)
			if last := hist[len(hist)-1]; last.Action != "abnormal_cleared" || last.User != "admin" || last.Detail != "已核对内容" {
				t.Fatalf("history tail = %+v", last)
			}
		})
	}
}

func TestP1cUnsealStateBoundaries(t *testing.T) {
	ss, root, _ := p1cSealed(t)
	// Verify-caused abnormal also refuses unseal (v1.5).
	writeFile(t, root, testVersion+"/app.bin", "EVIL")
	if _, err := ss.VerifyLayer(testLayer); err != nil {
		t.Fatal(err)
	}
	if err := ss.UnsealLayerBy(testLayer, p1cOp("bob")); !errors.Is(err, ErrSealAbnormal) {
		t.Fatalf("unseal of verify-abnormal err = %v", err)
	}
	if err := ss.ClearAbnormalBy(testLayer, p1cOp("admin"), "外部改动已确认"); err != nil {
		t.Fatal(err)
	}
	// Clear only works on abnormal layers.
	if err := ss.ClearAbnormalBy(testLayer, p1cOp("admin"), "x"); !errors.Is(err, ErrNotAbnormal) {
		t.Fatalf("clear of unsealed err = %v", err)
	}
	writeFile(t, root, testVersion+"/app.bin", "AAAA")
	if _, _, err := ss.SealLayer(testLayer, "bob"); err != nil {
		t.Fatal(err)
	}
	// Mutual exclusion: an open window refuses another unseal of either mode.
	if err := ss.UnsealLayerMode(testLayer, p1cOp("bob"), UnsealAppend, ""); err != nil {
		t.Fatal(err)
	}
	if err := ss.UnsealLayerMode(testLayer, p1cOp("admin"), UnsealDelete, "V1.2.0B"); !errors.Is(err, ErrUnsealWindow) {
		t.Fatalf("delete inside an append window err = %v", err)
	}
	if err := ss.UnsealLayerMode(testLayer, p1cOp("bob"), UnsealAppend, ""); !errors.Is(err, ErrUnsealWindow) {
		t.Fatalf("second append err = %v", err)
	}
	if g := p1cGuard(t, ss); g == nil || g.Mode != UnsealAppend {
		t.Fatalf("guard after refused switch = %+v", g)
	}
	// Sealing refuses unseal.
	rec, _ := ss.loadLayerRecord(testLayer)
	rec.State = StateSealing
	if err := ss.saveLayerRecord(rec); err != nil {
		t.Fatal(err)
	}
	if err := ss.UnsealLayerMode(testLayer, p1cOp("bob"), UnsealAppend, ""); !errors.Is(err, ErrAlreadySealing) {
		t.Fatalf("unseal while sealing err = %v", err)
	}
}

func TestP1cGuardSurvivesFailedSealAndRestart(t *testing.T) {
	ss, root, _ := p1cSealed(t)
	if err := ss.UnsealLayerMode(testLayer, p1cOp("bob"), UnsealAppend, ""); err != nil {
		t.Fatal(err)
	}
	writeFile(t, root, testLayer+"/V1.3.0/new.bin", "NEW")
	// A change between hashing and the recheck fails the seal (fail()).
	ss.afterHashHook = func() { writeFile(t, root, testLayer+"/V1.3.0/new.bin", "NEW-but-longer") }
	if _, _, err := ss.SealLayer(testLayer, "bob"); err == nil {
		t.Fatal("seal with a change during hashing succeeded")
	}
	ss.afterHashHook = nil
	if info := ss.LayerStatus(testLayer); info.State != StateUnsealed || info.Record.Guard == nil {
		t.Fatalf("after fail(): state %s guard %+v", info.State, info.Record.Guard)
	}
	// Crash while sealing: startup reconcile keeps the guard.
	rec, _ := ss.loadLayerRecord(testLayer)
	rec.State = StateSealing
	if err := ss.saveLayerRecord(rec); err != nil {
		t.Fatal(err)
	}
	ss2, err := New(ss.dir, ss.st, "SHA256SUMS.txt")
	if err != nil {
		t.Fatal(err)
	}
	if n, err := ss2.ReconcileStartup(); err != nil || n != 1 {
		t.Fatalf("reconcile = %d, %v", n, err)
	}
	g := ss2.LayerStatus(testLayer).Record.Guard
	if g == nil || g.Mode != UnsealAppend || len(g.Locked) != 2 {
		t.Fatalf("guard after restart = %+v", g)
	}
	if ss2.WindowRefusal(testVersion) == "" {
		t.Fatal("restart degraded the window into an unguarded layer")
	}
	// And the baseline still bites after the restart.
	writeFile(t, root, testVersion+"/app.bin", "EVIL")
	if _, _, err := ss2.SealLayer(testLayer, "bob"); !errors.Is(err, ErrResealMismatch) {
		t.Fatalf("reseal after restart err = %v", err)
	}
}
