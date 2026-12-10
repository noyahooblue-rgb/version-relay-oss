package diffstore

import (
	"path/filepath"
	"testing"
)

// rc5 batch 3c (§2.2(1)): a deletion registers a pending capture in
// diff/pending_capture/; the trash session it names is busy until the
// capture is done or has failed PendingMaxAttempts times. Any process
// (the service or `cleanup -confirm`) may register; only the service
// processes.
func TestRC5B3cPendingRegistry(t *testing.T) {
	dir := t.TempDir()
	s, err := Open(dir, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	if err := RegisterPendingCapture(dir, "20261210-090000-del", "DEMO-PROJ/DEMO-B1/功能版本/DEMO-V1"); err != nil {
		t.Fatal(err)
	}
	if err := RegisterPendingCapture(dir, "20261210-090001-cleanup", "DEMO-PROJ/DEMO-B1"); err != nil {
		t.Fatal(err)
	}
	if err := RegisterPendingCapture(dir, "../evil", "x"); err == nil {
		t.Fatal("a path-like session name was accepted")
	}
	got := s.PendingCaptures()
	if len(got) != 2 || got[0].Session != "20261210-090000-del" || got[0].Scope != "DEMO-PROJ/DEMO-B1/功能版本/DEMO-V1" || got[0].RegisteredAt == 0 {
		t.Fatalf("pending = %+v", got)
	}
	if !s.PendingBusy("20261210-090000-del") || s.PendingBusy("20261210-000000-del") {
		t.Fatal("busy flags wrong")
	}
	for i := 1; i < PendingMaxAttempts; i++ {
		if n := s.FailPending("20261210-090000-del", "boom"); n != i {
			t.Fatalf("attempt %d reported as %d", i, n)
		}
		if !s.PendingBusy("20261210-090000-del") {
			t.Fatalf("released after %d failures, want %d", i, PendingMaxAttempts)
		}
	}
	if n := s.FailPending("20261210-090000-del", "boom"); n != PendingMaxAttempts || s.PendingBusy("20261210-090000-del") {
		t.Fatalf("not released after %d failures", PendingMaxAttempts)
	}
	s.DonePending("20261210-090001-cleanup")
	if len(s.PendingCaptures()) != 0 {
		t.Fatal("entries left after done")
	}
	left, _ := filepath.Glob(filepath.Join(dir, "pending_capture", "*"))
	if len(left) != 0 {
		t.Fatalf("files left in pending_capture: %v", left)
	}
}

// source_deleted_at marks (and unmarks on restore) the current
// snapshot of a deleted version; HasLiveSnapshot ignores recycled ones.
func TestRC5B3cSourceDeletedMark(t *testing.T) {
	s, clk := b3RetainStore(t)
	g1 := b3Cap(t, s, "DEMO-PROJ/DEMO-B44/功能版本/DEMO-G-APP_V01.1Y_B44.01", "g1")
	b3Cap(t, s, "DEMO-PROJ/DEMO-B44/功能版本/DEMO-G-APP_V01.1Y_B44.02", "g2")
	rel := g1.VersionRel
	if !s.HasLiveSnapshot(rel) {
		t.Fatal("no live snapshot right after capture")
	}
	s.MarkSourceDeleted(rel, true)
	if metaByID(s, g1.ID).SourceDeletedAt == 0 {
		t.Fatal("source_deleted_at not set")
	}
	s.MarkSourceDeleted(rel, false)
	if metaByID(s, g1.ID).SourceDeletedAt != 0 {
		t.Fatal("source_deleted_at not cleared on restore")
	}
	s.MarkSourceDeleted(rel, true)
	s.SetFolderExists(func(r string) bool { return r != rel })
	s.RunRetention()
	clk.t = clk.t.AddDate(0, 0, 8)
	s.RunRetention()
	if metaByID(s, g1.ID).RetainState != RetainRecycled {
		t.Fatal("deleted, unneeded snapshot not recycled")
	}
	if s.HasLiveSnapshot(rel) {
		t.Fatal("HasLiveSnapshot counts a recycled snapshot")
	}
}
