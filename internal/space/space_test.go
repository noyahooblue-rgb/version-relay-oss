package space

import (
	"errors"
	"os"
	"path/filepath"
	"testing"
	"time"
)

func newMgr(t *testing.T, root string) *Manager {
	t.Helper()
	m, err := Open(filepath.Join(t.TempDir(), "space.json"), root, 100, 10*time.Minute)
	if err != nil {
		t.Fatal(err)
	}
	m.FreeBytes = func() (uint64, error) { return 1 << 40, nil }
	return m
}

// §14.3/§14.6: two concurrent reservations whose sum exceeds the
// limit — the second is refused even though nothing has landed.
func TestS1405ReservationBlocksSecondOverLimit(t *testing.T) {
	m := newMgr(t, t.TempDir())
	if _, _, err := m.SetLimit(1000, true); err != nil {
		t.Fatal(err)
	}
	if _, _, err := m.ReserveInit("a", []FileDecl{{Target: "P/B/正式版本/V/f.bin", Size: 700}}); err != nil {
		t.Fatal(err)
	}
	_, _, err := m.ReserveInit("b", []FileDecl{{Target: "P/B/正式版本/V/g.bin", Size: 400}})
	var ref *Refusal
	if !errors.As(err, &ref) || !errors.Is(err, ErrQuota) {
		t.Fatalf("second reserve = %v, want quota refusal", err)
	}
	if ref.Numbers.Reserved != 700 || ref.Numbers.Used != 0 {
		t.Fatalf("numbers = %+v", ref.Numbers)
	}
}

// §14.3: disk check has priority over quota — both failing reports
// the disk refusal.
func TestS1409DiskCheckPriorityOverQuota(t *testing.T) {
	m := newMgr(t, t.TempDir())
	m.FreeBytes = func() (uint64, error) { return 150, nil } // margin 100 → only 50 usable
	_, _, _ = m.SetLimit(10, true)                           // quota would also fail
	_, _, err := m.ReserveInit("a", []FileDecl{{Target: "P/B/正式版本/V/f.bin", Size: 60}})
	if !errors.Is(err, ErrDisk) {
		t.Fatalf("err = %v, want disk refusal first", err)
	}
}

// §14.3: landed converts at actual size and releases the
// difference; actual > declared is refused.
func TestLandedConvertsAtActual(t *testing.T) {
	m := newMgr(t, t.TempDir())
	_, _, _ = m.SetLimit(1000, true)
	r, _, err := m.ReserveInit("a", []FileDecl{
		{Target: "P/B/正式版本/V/f.bin", Size: 500},
		{Target: "P/B/正式版本/V/g.bin", Size: 500},
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := m.Landed(r.ID, "P/B/正式版本/V/f.bin", 300); err != nil {
		t.Fatal(err)
	}
	if got := m.Used(); got != 300 {
		t.Fatalf("used = %d, want 300", got)
	}
	if got := m.ReservedOutstanding(); got != 500 {
		t.Fatalf("outstanding = %d, want 500 (only g remains)", got)
	}
	if err := m.Landed(r.ID, "P/B/正式版本/V/g.bin", 501); err == nil {
		t.Fatal("actual > declared must be refused")
	}
	if _, _, err := m.ReserveInit("b", []FileDecl{{Target: "P/B/正式版本/V/h.bin", Size: 201}}); err == nil {
		t.Fatal("300 used + 500 reserved + 201 must exceed 1000")
	}
}

// §14.3: lowering the limit lets in-flight reservations finish but
// refuses new ones over the new limit.
func TestS1410LimitLoweredInflightFinishes(t *testing.T) {
	m := newMgr(t, t.TempDir())
	_, _, _ = m.SetLimit(1000, true)
	r, _, err := m.ReserveInit("a", []FileDecl{{Target: "P/B/正式版本/V/f.bin", Size: 800}})
	if err != nil {
		t.Fatal(err)
	}
	if _, below, _ := m.SetLimit(500, true); below {
		t.Fatal("limit 500 vs used 0 must not warn below-usage")
	}
	if err := m.Landed(r.ID, "P/B/正式版本/V/f.bin", 800); err != nil {
		t.Fatalf("in-flight reservation must finish: %v", err)
	}
	if _, _, err := m.ReserveInit("b", []FileDecl{{Target: "P/B/正式版本/V/g.bin", Size: 1}}); !errors.Is(err, ErrQuota) {
		t.Fatalf("new reserve over lowered limit = %v", err)
	}
}

// §14.2: restore quota check reports the shortfall.
func TestS1404CheckRestoreShortfall(t *testing.T) {
	m := newMgr(t, t.TempDir())
	_, _, _ = m.SetLimit(100, true)
	m.AddUsage("P/B/正式版本/V/f.bin", 90)
	if short, ok := m.CheckRestore(30); ok || short != 20 {
		t.Fatalf("CheckRestore = %d/%v, want shortfall 20", short, ok)
	}
	if _, ok := m.CheckRestore(10); !ok {
		t.Fatal("restore of 10 must fit exactly")
	}
}

// §14.5: alert levels.
func TestS1418AlertLevels(t *testing.T) {
	m := newMgr(t, t.TempDir())
	if m.Alert() != "" {
		t.Fatal("no limit → no alert")
	}
	_, _, _ = m.SetLimit(100, true)
	m.AddUsage("P/B/f", 90)
	if m.Alert() != "" {
		t.Fatalf("90%% exactly is not >90%%: %q", m.Alert())
	}
	m.AddUsage("P/B/f", 1)
	if m.Alert() != "warn" {
		t.Fatalf("91%% → warn, got %q", m.Alert())
	}
	m.AddUsage("P/B/f", 20)
	if m.Alert() != "over" {
		t.Fatalf("over limit → over, got %q", m.Alert())
	}
}

// §14.3: idle expiry releases reservations.
func TestS1407ExpireIdle(t *testing.T) {
	m := newMgr(t, t.TempDir())
	now := time.Now()
	m.Now = func() time.Time { return now }
	r, _, err := m.ReserveInit("a", []FileDecl{{Target: "P/B/正式版本/V/f.bin", Size: 10}})
	if err != nil {
		t.Fatal(err)
	}
	now = now.Add(11 * time.Minute)
	out := m.ExpireIdle()
	if len(out[r.ID]) != 1 || m.ReservedOutstanding() != 0 {
		t.Fatalf("expired = %v, outstanding %d", out, m.ReservedOutstanding())
	}
}

// §14.4: deleting flag refuses new reservations into the batch.
func TestDeletingRefusesReserve(t *testing.T) {
	m := newMgr(t, t.TempDir())
	m.MarkDeleting("P/B")
	if _, _, err := m.ReserveInit("a", []FileDecl{{Target: "P/B/正式版本/V/f.bin", Size: 1}}); !errors.Is(err, ErrDeleting) {
		t.Fatalf("err = %v, want ErrDeleting", err)
	}
	m.UnmarkDeleting("P/B")
	if _, _, err := m.ReserveInit("a", []FileDecl{{Target: "P/B/正式版本/V/f.bin", Size: 1}}); err != nil {
		t.Fatal(err)
	}
}

// §14.2: calibration counts real files per batch, ignores symlinks,
// and registers empty batch directories.
func TestCalibrate(t *testing.T) {
	root := t.TempDir()
	m := newMgr(t, root)
	batch := filepath.Join(root, "项目X", "B001")
	if err := os.MkdirAll(filepath.Join(batch, "正式版本", "V1"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(batch, "正式版本", "V1", "a.bin"), make([]byte, 100), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(batch, "正式版本", "V1", "SHA256SUMS.txt"), make([]byte, 30), 0o644); err != nil {
		t.Fatal(err)
	}
	empty := filepath.Join(root, "项目X", "B002")
	if err := os.MkdirAll(empty, 0o755); err != nil {
		t.Fatal(err)
	}
	_ = os.Symlink(filepath.Join(batch, "正式版本", "V1", "a.bin"), filepath.Join(batch, "link.bin"))
	if err := m.Calibrate(); err != nil {
		t.Fatal(err)
	}
	if got := m.Used(); got != 130 {
		t.Fatalf("used = %d, want 130 (manifest counted, symlink skipped)", got)
	}
	bs := m.Batches()
	if len(bs) != 2 {
		t.Fatalf("batches = %+v, want B001 + empty B002", bs)
	}
}

// M3 incremental item (R5 follow-up): when the free-space
// probe itself fails, EVERY disk-watermark admission point
// refuses with ErrDiskUnknown — ReserveInit here (it is also
// the implicit-reservation path for session-less inits since
// rc3; the old check-only CheckAdHoc was removed with it),
// CheckRestoreDisk in TestCheckRestoreDiskWatermark below. A
// failed probe never silently passes.
func TestDiskProbeFailureRefusesAdmission(t *testing.T) {
	m := newMgr(t, t.TempDir())
	m.FreeBytes = func() (uint64, error) { return 0, errors.New("statfs down") }

	_, _, err := m.ReserveInit("a", []FileDecl{{Target: "P/B/正式版本/V/f.bin", Size: 10}})
	var ref *Refusal
	if !errors.As(err, &ref) || !errors.Is(err, ErrDiskUnknown) {
		t.Fatalf("ReserveInit with dead probe = %v, want ErrDiskUnknown refusal", err)
	}
	if got := m.ReservedOutstanding(); got != 0 {
		t.Fatalf("outstanding = %d, want 0 (no reservation created)", got)
	}
}

// R5 (M3 review): the restore disk watermark — free bytes
// minus outstanding reservations must cover size + safety margin
// (the test manager's margin is 100 bytes).
func TestCheckRestoreDiskWatermark(t *testing.T) {
	m := newMgr(t, t.TempDir())
	m.FreeBytes = func() (uint64, error) { return 1000, nil }
	if _, err := m.CheckRestoreDisk(500); err != nil {
		t.Fatal("500 with 1000 free and margin 100 must fit")
	}
	if short, err := m.CheckRestoreDisk(950); err == nil || short != 50 {
		t.Fatalf("CheckRestoreDisk(950) = %d/%v, want shortfall 50 with ErrDisk", short, err)
	}
	// An outstanding reservation shrinks the available room.
	if _, _, err := m.ReserveInit("alice", []FileDecl{{Target: "P/B/正式版本/V/f.bin", Size: 300}}); err != nil {
		t.Fatal(err)
	}
	if short, err := m.CheckRestoreDisk(650); err == nil || short != 50 {
		t.Fatalf("CheckRestoreDisk(650) with 300 reserved = %d/%v, want shortfall 50", short, err)
	}
	// A statfs failure REFUSES with ErrDiskUnknown (M3
	// incremental item — this reverses the original
	// skip-on-failure posture by design): a failed probe
	// must not silently pass the watermark.
	m.FreeBytes = func() (uint64, error) { return 0, errors.New("statfs down") }
	if _, err := m.CheckRestoreDisk(1 << 40); !errors.Is(err, ErrDiskUnknown) {
		t.Fatalf("FreeBytes failure = %v, want ErrDiskUnknown refusal", err)
	}
}
