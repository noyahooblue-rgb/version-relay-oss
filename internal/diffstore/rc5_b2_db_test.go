package diffstore

// rc5 batch 2 (design-rc5-field-fixes §12): the diff state lives in
// <data_dir>/vr.db (SQLite, WAL); the legacy state.json is migrated
// once with a read-only backup; a failed migration degrades to
// "read old snapshots only" and keeps the JSON untouched; export-legacy
// writes the JSON back for a rollback; diff-fsck checks consistency.

import (
	"bytes"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// legacyFixture writes a pre-rc5 diff directory: state.json with two
// snapshots (and their .json.gz files), one card, one chain baseline,
// and one report file.
func legacyFixture(t *testing.T) (dataDir, diffDir string, stateRaw []byte) {
	t.Helper()
	dataDir = t.TempDir()
	diffDir = filepath.Join(dataDir, "diff")
	src := t.TempDir()
	if err := os.WriteFile(filepath.Join(src, "a.txt"), []byte("DEMO-A"), 0o644); err != nil {
		t.Fatal(err)
	}
	// Build the fixture with the legacy JSON backend, exactly as a
	// pre-rc5 exe would have left it.
	s, err := openStore(diffDir, nil, nil, openOpts{legacyJSON: true})
	if err != nil {
		t.Fatal(err)
	}
	for _, v := range []string{"DEMO-G-APP_V01.1Y_B43", "DEMO-G-APP_V01.1Y_B44"} {
		if _, err := s.CaptureFolder("DEMO-PROJ/DEMO-BATCH/正式版本/"+v, src, "seal"); err != nil {
			t.Fatal(err)
		}
	}
	snaps := s.ListSnapshots("")
	if err := s.SetCardSummary(&CardSummary{VersionRel: snaps[0].VersionRel, VersionName: snaps[0].VersionName, State: "no_baseline", SnapshotID: snaps[0].ID}); err != nil {
		t.Fatal(err)
	}
	s.mu.Lock()
	s.state.ChainBaselines[snaps[1].ChainKey] = snaps[0].ID
	err = s.saveStateLocked()
	s.mu.Unlock()
	if err != nil {
		t.Fatal(err)
	}
	if _, err := s.Compare(snaps[0].ID, snaps[1].ID, "chain"); err != nil {
		t.Fatal(err)
	}
	s.WaitReconcile()
	stateRaw, err = os.ReadFile(filepath.Join(diffDir, "state.json"))
	if err != nil {
		t.Fatalf("legacy fixture has no state.json: %v", err)
	}
	return dataDir, diffDir, stateRaw
}

func TestRC5B2FreshStoreUsesVRDB(t *testing.T) {
	dataDir := t.TempDir()
	diffDir := filepath.Join(dataDir, "diff")
	s, err := Open(diffDir, nil)
	if err != nil {
		t.Fatal(err)
	}
	src := t.TempDir()
	_ = os.WriteFile(filepath.Join(src, "a.txt"), []byte("x"), 0o644)
	if _, err := s.CaptureFolder("DEMO-PROJ/DEMO-BATCH/正式版本/DEMO-G-APP_V01.1Y_B44", src, "seal"); err != nil {
		t.Fatal(err)
	}
	s.WaitReconcile()
	if err := s.Close(); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(filepath.Join(dataDir, "vr.db")); err != nil {
		t.Fatalf("vr.db not created: %v", err)
	}
	if _, err := os.Stat(filepath.Join(diffDir, "state.json")); err == nil {
		t.Fatal("a fresh store must not write state.json")
	}
	s2, err := Open(diffDir, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer s2.Close()
	if n := len(s2.ListSnapshots("")); n != 1 {
		t.Fatalf("after reopen %d snapshots, want 1", n)
	}
	if mode := s2.JournalMode(); mode != "wal" {
		t.Fatalf("journal_mode = %q, want wal", mode)
	}
}

func TestRC5B2MigratesLegacyJSONWithBackup(t *testing.T) {
	dataDir, diffDir, stateRaw := legacyFixture(t)
	s, err := Open(diffDir, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	if deg, why := s.Degraded(); deg {
		t.Fatalf("migration degraded: %s", why)
	}
	ev := s.TakeMigrationEvent()
	if ev == nil || ev.Failed || ev.Snapshots != 2 || ev.Cards != 1 || ev.Reports != 1 {
		t.Fatalf("migration event = %+v, want 2 snapshots / 1 card / 1 report", ev)
	}
	if _, err := os.Stat(filepath.Join(dataDir, "vr.db")); err != nil {
		t.Fatal("vr.db missing after migration")
	}
	backup, err := os.ReadFile(filepath.Join(ev.BackupDir, "state.json"))
	if err != nil || !bytes.Equal(backup, stateRaw) {
		t.Fatalf("backup state.json differs from the original (err %v)", err)
	}
	if !strings.HasPrefix(filepath.Base(ev.BackupDir), "migrate-backup-") || filepath.Dir(ev.BackupDir) != dataDir {
		t.Fatalf("backup dir %s, want <data_dir>/migrate-backup-*", ev.BackupDir)
	}
	if now, _ := os.ReadFile(filepath.Join(diffDir, "state.json")); !bytes.Equal(now, stateRaw) {
		t.Fatal("the original state.json was changed by the migration")
	}
	if n := len(s.ListSnapshots("")); n != 2 {
		t.Fatalf("%d snapshots after migration, want 2", n)
	}
	_, ok43 := s.GetCardSummary("DEMO-PROJ/DEMO-BATCH/正式版本/DEMO-G-APP_V01.1Y_B43")
	_, ok44 := s.GetCardSummary("DEMO-PROJ/DEMO-BATCH/正式版本/DEMO-G-APP_V01.1Y_B44")
	if !ok43 && !ok44 {
		t.Fatal("card lost in migration")
	}
	if s.TakeMigrationEvent() != nil {
		t.Fatal("migration event must be handed out once")
	}
}

func TestRC5B2MigrationFailureDegradesAndRetries(t *testing.T) {
	for _, stage := range []string{"import", "verify", "rename"} {
		t.Run(stage, func(t *testing.T) {
			dataDir, diffDir, stateRaw := legacyFixture(t)
			testMigrateFail = func(at string) error {
				if at == stage {
					return errors.New("injected failure at " + at)
				}
				return nil
			}
			defer func() { testMigrateFail = nil }()
			s, err := Open(diffDir, nil)
			if err != nil {
				t.Fatalf("a failed migration must not stop the service: %v", err)
			}
			defer s.Close()
			deg, why := s.Degraded()
			if !deg || why == "" {
				t.Fatal("store not degraded after a failed migration")
			}
			if ev := s.TakeMigrationEvent(); ev == nil || !ev.Failed {
				t.Fatalf("failure event = %+v", ev)
			}
			// The temporary database must be CLOSED, not only unlinked:
			// Windows cannot delete an open file (CI caught this). On
			// Linux an open handle shows up in /proc/self/fd.
			if fds, err := os.ReadDir("/proc/self/fd"); err == nil {
				for _, fd := range fds {
					if target, _ := os.Readlink(filepath.Join("/proc/self/fd", fd.Name())); strings.Contains(target, "vr.db.migrating") {
						t.Errorf("handle to %s still open after a failed migration", target)
					}
				}
			}
			for _, leftover := range []string{"vr.db", "vr.db.migrating", "vr.db.migrating-wal"} {
				if _, err := os.Stat(filepath.Join(dataDir, leftover)); err == nil {
					t.Errorf("%s left behind after a failed migration", leftover)
				}
			}
			if now, _ := os.ReadFile(filepath.Join(diffDir, "state.json")); !bytes.Equal(now, stateRaw) {
				t.Fatal("state.json changed by a failed migration")
			}
			// Old snapshots and reports stay readable.
			snaps := s.ListSnapshots("")
			if len(snaps) != 2 {
				t.Fatalf("%d readable snapshots in degraded mode, want 2", len(snaps))
			}
			if _, err := s.LoadSnapshot(snaps[0].ID); err != nil {
				t.Fatalf("old snapshot unreadable in degraded mode: %v", err)
			}
			// New snapshots are paused, without touching disk state.
			src := t.TempDir()
			_ = os.WriteFile(filepath.Join(src, "b.txt"), []byte("y"), 0o644)
			if _, err := s.CaptureFolder("DEMO-PROJ/DEMO-BATCH/正式版本/DEMO-G-APP_V01.1Y_B45", src, "seal"); !errors.Is(err, ErrDiffPaused) {
				t.Fatalf("CaptureFolder in degraded mode = %v, want ErrDiffPaused", err)
			}
			if err := s.SetCardSummary(&CardSummary{VersionRel: "x/y/z/w", State: "pending"}); !errors.Is(err, ErrDiffPaused) {
				t.Fatalf("SetCardSummary in degraded mode = %v, want ErrDiffPaused", err)
			}
			s.NotePausedLayer("DEMO-PROJ/DEMO-BATCH/正式版本")
			if now, _ := os.ReadFile(filepath.Join(diffDir, "state.json")); !bytes.Equal(now, stateRaw) {
				t.Fatal("state.json written in degraded mode")
			}
			// The administrator retries once the cause is gone.
			testMigrateFail = nil
			if err := s.RetryMigration(); err != nil {
				t.Fatalf("retry: %v", err)
			}
			if deg, _ := s.Degraded(); deg {
				t.Fatal("still degraded after a successful retry")
			}
			if got := s.TakePausedLayers(); len(got) != 1 || got[0] != "DEMO-PROJ/DEMO-BATCH/正式版本" {
				t.Fatalf("paused layers = %v, want the one sealed while paused", got)
			}
			if _, err := s.CaptureFolder("DEMO-PROJ/DEMO-BATCH/正式版本/DEMO-G-APP_V01.1Y_B45", src, "seal"); err != nil {
				t.Fatalf("capture after retry: %v", err)
			}
		})
	}
}

// A state.json that does not parse is a real (not injected) failure:
// same degrade, JSON untouched.
func TestRC5B2CorruptLegacyStateDegrades(t *testing.T) {
	dataDir := t.TempDir()
	diffDir := filepath.Join(dataDir, "diff")
	_ = os.MkdirAll(diffDir, 0o755)
	bad := []byte(`{"next_seq": 3, "snapshots": [`)
	_ = os.WriteFile(filepath.Join(diffDir, "state.json"), bad, 0o644)
	s, err := Open(diffDir, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	if deg, _ := s.Degraded(); !deg {
		t.Fatal("corrupt state.json must degrade, not start empty")
	}
	if _, err := os.Stat(filepath.Join(dataDir, "vr.db")); err == nil {
		t.Fatal("vr.db created from a corrupt state.json")
	}
	if now, _ := os.ReadFile(filepath.Join(diffDir, "state.json")); !bytes.Equal(now, bad) {
		t.Fatal("corrupt state.json was modified")
	}
}
