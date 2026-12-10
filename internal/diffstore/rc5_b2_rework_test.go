package diffstore

// rc5 batch 2 rework (review qm7zsdrk #390, P2-5a/P2-5c): retry after a
// failed fresh-install create; reconcile legacy chains after a retry.

import (
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"testing"
)

// P2-5a: a fresh install (no vr.db, no state.json) whose vr.db could
// not be created degrades; once the cause is gone, retry must create
// vr.db instead of looking for a state.json that never existed.
func TestRC5B2RetryAfterFreshCreateFailure(t *testing.T) {
	dataDir := t.TempDir()
	diffDir := filepath.Join(dataDir, "diff")
	// Block creation: a directory where the vr.db file should go.
	blocker := filepath.Join(dataDir, "vr.db")
	if err := os.MkdirAll(filepath.Join(blocker, "x"), 0o755); err != nil {
		t.Fatal(err)
	}
	s, err := Open(diffDir, nil)
	if err != nil {
		t.Fatalf("a failed create must not stop the service: %v", err)
	}
	defer s.Close()
	if deg, _ := s.Degraded(); !deg {
		t.Fatal("store not degraded when vr.db cannot be opened or created")
	}
	if err := os.RemoveAll(blocker); err != nil {
		t.Fatal(err)
	}
	if err := s.RetryMigration(); err != nil {
		t.Fatalf("retry after the cause is gone: %v", err)
	}
	if deg, _ := s.Degraded(); deg {
		t.Fatal("still degraded after a successful retry")
	}
	if fi, err := os.Stat(blocker); err != nil || fi.IsDir() {
		t.Fatalf("vr.db not created by the retry: %v", err)
	}
	if _, err := os.Stat(filepath.Join(diffDir, "state.json")); err == nil {
		t.Fatal("retry on a fresh install wrote a state.json")
	}
	src := t.TempDir()
	_ = os.WriteFile(filepath.Join(src, "a.txt"), []byte("DEMO"), 0o644)
	if _, err := s.CaptureFolder("DEMO-PROJ/DEMO-BATCH/正式版本/DEMO-G-APP_V01.1Y_B45", src, "seal"); err != nil {
		t.Fatalf("capture after retry: %v", err)
	}
}

// P2-5c: a startup that degrades skips ReconcileLegacyChains; a
// successful retry must run it, so legacy chain keys are migrated and
// orphans are reported exactly as on a normal start.
func TestRC5B2RetryReconcilesLegacyChains(t *testing.T) {
	_, diffDir, _ := legacyFixture(t)
	statePath := filepath.Join(diffDir, "state.json")
	raw, err := os.ReadFile(statePath)
	if err != nil {
		t.Fatal(err)
	}
	var st storeState
	if err := json.Unmarshal(raw, &st); err != nil {
		t.Fatal(err)
	}
	baseID := st.Snapshots[0].ID
	wantKey := st.Snapshots[0].ChainKey
	st.ChainBaselines = map[string]string{
		"DEMO-PROJ|DEMO-BATCH|正式版本|DEMO": baseID,            // pre-rc4 key, mappable
		"DEMO-PROJ|OLD-BATCH|正式版本|OLD":   "missing-snap-id", // orphan
	}
	if raw, err = json.Marshal(st); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(statePath, raw, 0o644); err != nil {
		t.Fatal(err)
	}

	testMigrateFail = func(at string) error {
		if at == "import" {
			return errors.New("injected failure at import")
		}
		return nil
	}
	defer func() { testMigrateFail = nil }()
	s, err := Open(diffDir, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	if deg, _ := s.Degraded(); !deg {
		t.Fatal("not degraded")
	}
	testMigrateFail = nil
	if err := s.RetryMigration(); err != nil {
		t.Fatalf("retry: %v", err)
	}
	s.WaitReconcile()
	s.mu.RLock()
	got := s.state.ChainBaselines[wantKey]
	_, legacyLeft := s.state.ChainBaselines["DEMO-PROJ|DEMO-BATCH|正式版本|DEMO"]
	_, orphanLeft := s.state.ChainBaselines["DEMO-PROJ|OLD-BATCH|正式版本|OLD"]
	s.mu.RUnlock()
	if got != baseID || legacyLeft || orphanLeft {
		t.Fatalf("after retry: baseline[%q]=%q (want %q), legacy left=%v, orphan left=%v", wantKey, got, baseID, legacyLeft, orphanLeft)
	}
	if dropped := s.TakeDroppedBaselines(); len(dropped) != 1 || dropped[0].BaselineID != "missing-snap-id" {
		t.Fatalf("dropped baselines after retry = %+v, want the orphan", dropped)
	}
}

// Found by quality/vrstress concurrent: a legacy state.json whose lists
// are present but empty ("snapshots": [], e.g. after retention removed
// every snapshot) must migrate, not fail verification forever.
func TestRC5B2MigratesEmptyLegacyLists(t *testing.T) {
	for _, raw := range []string{
		`{"next_seq":1,"snapshots":[],"chain_baselines":{},"cards":{}}`,
		`{"next_seq":7,"snapshots":null}`,
		`{}`,
	} {
		dataDir := t.TempDir()
		diffDir := filepath.Join(dataDir, "diff")
		_ = os.MkdirAll(diffDir, 0o755)
		if err := os.WriteFile(filepath.Join(diffDir, "state.json"), []byte(raw), 0o644); err != nil {
			t.Fatal(err)
		}
		s, err := Open(diffDir, nil)
		if err != nil {
			t.Fatal(err)
		}
		deg, why := s.Degraded()
		s.Close()
		if deg {
			t.Errorf("%s: degraded: %s", raw, why)
		}
		if _, err := os.Stat(filepath.Join(dataDir, "vr.db")); err != nil {
			t.Errorf("%s: vr.db not created: %v", raw, err)
		}
	}
}
