package diffstore

// rc5 batch 3b (design-rc5-field-fixes §2.2(2)-(4), §2.3-4/5/6/9/12):
// snapshots are kept while some baseline needs them, recycled after a
// grace period otherwise, the space cap never removes a needed one,
// and blob GC runs once per pass and never removes a pinned blob.

import (
	"fmt"
	"os"
	"path/filepath"
	"testing"
	"time"
)

type b3Clock struct{ t time.Time }

func (c *b3Clock) now() time.Time { return c.t }

func b3RetainStore(t *testing.T) (*Store, *b3Clock) {
	t.Helper()
	s := b3Store(t)
	clk := &b3Clock{t: time.Unix(1_800_000_000, 0)}
	s.now = clk.now
	s.SetFolderExists(func(string) bool { return false }) // every source folder deleted
	return s, clk
}

func b3Cap(t *testing.T, s *Store, rel, body string) SnapshotMeta {
	t.Helper()
	snap, err := s.CaptureFolder(rel, b3Dir(t, map[string]string{"demo-a/BOOT-INF/classes/a.txt": body, "demo.xml": "<x>" + body + "</x>"}), "seal")
	if err != nil {
		t.Fatal(err)
	}
	time.Sleep(2 * time.Millisecond) // distinct sealed_at
	return snap.Meta
}

func metaByID(s *Store, id string) SnapshotMeta {
	for _, m := range s.ListSnapshotsAll("", true) {
		if m.ID == id {
			return m
		}
	}
	s.mu.RLock()
	defer s.mu.RUnlock()
	for _, m := range s.state.Snapshots {
		if m.ID == id {
			return m
		}
	}
	return SnapshotMeta{}
}

// §2.2(3) / §2.3-4: the reasons to keep a snapshot.
func TestRC5B3RetentionReasons(t *testing.T) {
	s, _ := b3RetainStore(t)
	f42 := b3Cap(t, s, "DEMO-PROJ/DEMO-B42/正式版本/DEMO-G-APP_V01.1Y_B42", "42")
	f43 := b3Cap(t, s, "DEMO-PROJ/DEMO-B43/正式版本/DEMO-G-APP_V01.1Y_B43", "43")
	f44a := b3Cap(t, s, "DEMO-PROJ/DEMO-B44/正式版本/DEMO-G-APP_V01.1Y_B44", "44a")
	f44b := b3Cap(t, s, "DEMO-PROJ/DEMO-B44/正式版本/DEMO-G-APP_V01.1Y_B44.02", "44b")
	g1 := b3Cap(t, s, "DEMO-PROJ/DEMO-B44/功能版本/DEMO-G-APP_V01.1Y_B44.01", "g1")
	g2 := b3Cap(t, s, "DEMO-PROJ/DEMO-B44/功能版本/DEMO-G-APP_V01.1Y_B44.02", "g2")
	prod := b3Cap(t, s, "DEMO-PROJ/DEMO-B40/正式版本/DEMO-G-APP_V01.1O_B40", "p")
	b3Cap(t, s, "DEMO-PROJ/DEMO-B41/正式版本/DEMO-G-APP_V01.1O_B41", "o41")
	b3Cap(t, s, "DEMO-PROJ/DEMO-B42/正式版本/DEMO-G-APP_V01.1O_B42", "o42")
	manual := b3Cap(t, s, "DEMO-PROJ/DEMO-B39/正式版本/DEMO-G-APP_V01.1M_B39", "m")
	b3Cap(t, s, "DEMO-PROJ/DEMO-B41/正式版本/DEMO-G-APP_V01.1M_B41", "m41")
	b3Cap(t, s, "DEMO-PROJ/DEMO-B42/正式版本/DEMO-G-APP_V01.1M_B42", "m42")
	pend := b3Cap(t, s, "DEMO-PROJ/DEMO-B38/正式版本/DEMO-G-APP_V01.1M_B38", "pend")
	if _, err := s.SetProduction(prod.ID, true, "demo-admin"); err != nil {
		t.Fatal(err)
	}
	_ = s.SetCardSummary(&CardSummary{VersionRel: "DEMO-PROJ/DEMO-B45/正式版本/DEMO-G-APP_V01.1M_B45", State: "pending", BaselineID: pend.ID})
	s.RunRetention()

	want := map[string]string{
		f42.ID: "recyclable", f43.ID: "keep", f44a.ID: "keep", f44b.ID: "keep",
		// rc6 B1: 功能版本 are never a baseline, so both recycle.
		g1.ID: "recyclable", g2.ID: "recyclable", prod.ID: "keep", manual.ID: "recyclable", pend.ID: "keep",
	}
	for id, st := range want {
		m := metaByID(s, id)
		if m.RetainState != st {
			t.Errorf("%s: retain_state %q (%s), want %q", m.VersionRel, m.RetainState, m.RetainReason, st)
		}
		if st == "keep" && m.RetainReason == "" {
			t.Errorf("%s kept without a reason", m.VersionRel)
		}
	}
	if r := metaByID(s, f43.ID).RetainReason; r == "" {
		t.Error("B43 has no reason")
	}

	// A folder that still exists keeps its snapshot (reason 5) — for
	// 正式版本 only since rc6 B1.
	s.SetFolderExists(func(rel string) bool { return rel == g1.VersionRel || rel == f44a.VersionRel })
	s.RunRetention()
	if m := metaByID(s, f44a.ID); m.RetainState != "keep" {
		t.Errorf("existing folder formal B44: %q, want keep", m.RetainState)
	}
	if m := metaByID(s, g1.ID); m.RetainState != "recyclable" {
		t.Errorf("existing folder feature B44.01: %q, want recyclable (rc6: 功能版本 are not compared)", m.RetainState)
	}
}

// §2.3-5: after the grace period recyclable snapshots are recycled:
// file gone, metadata kept as recycled, report still readable and
// flagged; needed snapshots untouched.
func TestRC5B3GraceRecycle(t *testing.T) {
	s, clk := b3RetainStore(t)
	g1 := b3Cap(t, s, "DEMO-PROJ/DEMO-B44/正式版本/DEMO-G-APP_V01.1Y_B44.01", "g1")
	g2 := b3Cap(t, s, "DEMO-PROJ/DEMO-B44/正式版本/DEMO-G-APP_V01.1Y_B44.02", "g2")
	b3Cap(t, s, "DEMO-PROJ/DEMO-B44/正式版本/DEMO-G-APP_V01.1Y_B44.03", "g3") // the last two releases of a module stay
	rep, err := s.Compare(g1.ID, g2.ID, "chain")
	if err != nil {
		t.Fatal(err)
	}
	s.RunRetention()
	if metaByID(s, g1.ID).RetainState != "recyclable" {
		t.Fatal("B44.01 not recyclable")
	}
	clk.t = clk.t.Add(6 * 24 * time.Hour)
	s.RunRetention()
	if _, err := os.Stat(s.snapshotPath(g1.ID)); err != nil {
		t.Fatal("recycled before the 7-day grace period")
	}
	clk.t = clk.t.Add(25 * time.Hour)
	s.RunRetention()
	if _, err := os.Stat(s.snapshotPath(g1.ID)); !os.IsNotExist(err) {
		t.Fatal("snapshot file still there after the grace period")
	}
	if m := metaByID(s, g1.ID); m.RetainState != "recycled" {
		t.Fatalf("state %q, want recycled", m.RetainState)
	}
	if _, err := os.Stat(s.snapshotPath(g2.ID)); err != nil {
		t.Fatal("needed snapshot removed")
	}
	for _, m := range s.ListSnapshots("") {
		if m.ID == g1.ID {
			t.Fatal("recycled snapshot still offered in the lists")
		}
	}
	r, err := s.LoadReport(rep.ID)
	if err != nil || len(r.Added)+len(r.Modified)+len(r.Deleted) == 0 {
		t.Fatalf("report unreadable after recycling: %v", err)
	}
	if !s.ReportSnapshotsRecycled(r) {
		t.Fatal("report not flagged as having a recycled snapshot")
	}
}

// §2.3-6: a tiny cap removes recyclable snapshots early but never a
// needed one, and raises the administrator alert.
func TestRC5B3SpaceCapKeepsNeeded(t *testing.T) {
	s, _ := b3RetainStore(t)
	g1 := b3Cap(t, s, "DEMO-PROJ/DEMO-B44/正式版本/DEMO-G-APP_V01.1Y_B44.01", "g1")
	g2 := b3Cap(t, s, "DEMO-PROJ/DEMO-B44/正式版本/DEMO-G-APP_V01.1Y_B44.02", "g2")
	b3Cap(t, s, "DEMO-PROJ/DEMO-B44/正式版本/DEMO-G-APP_V01.1Y_B44.03", "g3") // the last two releases of a module stay
	s.mu.Lock()
	s.cfg.MaxSpaceBytes = 1
	s.mu.Unlock()
	s.RunRetention()
	if _, err := os.Stat(s.snapshotPath(g1.ID)); !os.IsNotExist(err) {
		t.Error("recyclable snapshot kept although over the cap")
	}
	if _, err := os.Stat(s.snapshotPath(g2.ID)); err != nil {
		t.Error("needed baseline removed by the space cap")
	}
	if sp := s.SpaceSummary(); !sp.RetentionAlert || sp.KeepCount != 2 {
		t.Errorf("space summary %+v, want alert and 2 kept", sp)
	}
}

// §2.3-12: one pass recycling 100 of 1000 snapshots runs blob GC once.
func TestRC5B3GCOncePerPass(t *testing.T) {
	if testing.Short() {
		t.Skip("1000 snapshots")
	}
	s, clk := b3RetainStore(t)
	for i := 0; i < 1000; i++ {
		// 900 kept (each the latest of its own chain), 100 recyclable.
		// rc6: own chains are separate projects (正式版本 keep the two
		// newest batches per sub-version).
		layer := fmt.Sprintf("DEMO-P%04d/DEMO-K/正式版本/DEMO-G-APP_V01.1Y_B44.01", i)
		if i < 100 {
			layer = fmt.Sprintf("DEMO-PROJ/DEMO-R/正式版本/DEMO-G-APP_V01.1Y_B44.%03d", i)
		}
		if _, err := s.CaptureFolder(layer, b3Dir(t, map[string]string{"a.txt": fmt.Sprint(i)}), "seal"); err != nil {
			t.Fatal(err)
		}
	}
	s.RunRetention()
	clk.t = clk.t.Add(8 * 24 * time.Hour)
	before := s.GCRuns()
	start := time.Now()
	res := s.RunRetention()
	took := time.Since(start)
	if res.Recycled != 99 { // B44.099 is the newest of chain DEMO-R and stays
		t.Fatalf("recycled %d, want 99", res.Recycled)
	}
	if n := s.GCRuns() - before; n != 1 {
		t.Fatalf("blob GC ran %d times in one pass, want 1", n)
	}
	t.Logf("recycled %d of 1000 snapshots in %s (one GC)", res.Recycled, took)
}

// §2.3-9: a blob that a capture is about to reuse survives a recycle
// pass that removes its only other reference.
func TestRC5B3PinnedBlobSurvivesGC(t *testing.T) {
	s, clk := b3RetainStore(t)
	shared := "<sql>shared-demo</sql>"
	old := b3Cap(t, s, "DEMO-PROJ/DEMO-B44/正式版本/DEMO-G-APP_V01.1Y_B44.01", "x")
	b3Cap(t, s, "DEMO-PROJ/DEMO-B44/正式版本/DEMO-G-APP_V01.1Y_B44.02", "y")
	// old references blob(shared) through demo.xml? Make it explicit:
	oldDir := b3Dir(t, map[string]string{"shared.xml": shared})
	if _, err := s.CaptureFolder(old.VersionRel, oldDir, "seal"); err != nil {
		t.Fatal(err)
	}
	s.RunRetention()
	clk.t = clk.t.Add(8 * 24 * time.Hour)

	var gcDone bool
	testCaptureHook = func(stage string) {
		if stage == "blobs-written" && !gcDone {
			gcDone = true
			s.RunRetention() // recycles every older snapshot that held shared.xml
		}
	}
	defer func() { testCaptureHook = nil }()
	b, err := s.CaptureFolder("DEMO-PROJ/DEMO-B44/正式版本/DEMO-G-APP_V01.1Y_B44.03", b3Dir(t, map[string]string{"shared.xml": shared}), "seal")
	if err != nil {
		t.Fatal(err)
	}
	if !gcDone {
		t.Fatal("hook did not run")
	}
	snap, err := s.LoadSnapshot(b.Meta.ID)
	if err != nil {
		t.Fatal(err)
	}
	for _, f := range snap.Files {
		if f.HasBlob {
			if _, err := s.ReadBlob(f.SHA256); err != nil {
				t.Errorf("blob of %s gone after a concurrent recycle: %v", f.Path, err)
			}
		}
	}
	if _, err := os.Stat(filepath.Join(s.dir, "blobs")); err != nil {
		t.Fatal(err)
	}
}

// §18.4: diff-fsck understands recycled snapshots (no file expected)
// and reports a blob missing for a live snapshot.
func TestRC5B3FsckAfterRecycle(t *testing.T) {
	s, clk := b3RetainStore(t)
	b3Cap(t, s, "DEMO-PROJ/DEMO-B44/正式版本/DEMO-G-APP_V01.1Y_B44.01", "g1")
	g2 := b3Cap(t, s, "DEMO-PROJ/DEMO-B44/正式版本/DEMO-G-APP_V01.1Y_B44.02", "g2")
	s.RunRetention()
	clk.t = clk.t.Add(8 * 24 * time.Hour)
	s.RunRetention()
	s.Close()
	if p, err := Fsck(s.dir); err != nil || len(p) != 0 {
		t.Fatalf("fsck after recycling: %v %v", p, err)
	}
	snap, _ := s.LoadSnapshot(g2.ID)
	for _, f := range snap.Files {
		if f.HasBlob {
			_ = os.Remove(s.blobPath(f.SHA256))
			break
		}
	}
	if p, _ := Fsck(s.dir); len(p) == 0 {
		t.Fatal("fsck did not notice a missing blob of a live snapshot")
	}
}

// Found by vrstress gckill: a pass killed after its metadata save but
// before the files are removed left the files of recycled rows behind
// for good, because the next pass recycled nothing new and skipped GC.
func TestRC5B3LeftoverFilesAfterKill(t *testing.T) {
	s, clk := b3RetainStore(t)
	g1 := b3Cap(t, s, "DEMO-PROJ/DEMO-B44/正式版本/DEMO-G-APP_V01.1Y_B44.01", "g1")
	b3Cap(t, s, "DEMO-PROJ/DEMO-B44/正式版本/DEMO-G-APP_V01.1Y_B44.02", "g2")
	b3Cap(t, s, "DEMO-PROJ/DEMO-B44/正式版本/DEMO-G-APP_V01.1Y_B44.03", "g3") // the last two releases of a module stay
	raw, err := os.ReadFile(s.snapshotPath(g1.ID))
	if err != nil {
		t.Fatal(err)
	}
	s.RunRetention()
	clk.t = clk.t.Add(8 * 24 * time.Hour)
	s.RunRetention()
	if metaByID(s, g1.ID).RetainState != "recycled" {
		t.Fatal("B44.01 not recycled")
	}
	// Simulate the kill: the row says recycled, the file is still there.
	if err := os.WriteFile(s.snapshotPath(g1.ID), raw, 0o644); err != nil {
		t.Fatal(err)
	}
	r := s.RunRetention()
	if r.Recycled != 0 {
		t.Fatalf("recycled %d new snapshots, want 0", r.Recycled)
	}
	if _, err := os.Stat(s.snapshotPath(g1.ID)); !os.IsNotExist(err) {
		t.Fatal("leftover file of a recycled row not removed by the next pass")
	}
}
