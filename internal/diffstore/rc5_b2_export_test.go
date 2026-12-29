package diffstore

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestRC5B2ExportLegacyRoundTrip(t *testing.T) {
	dataDir, diffDir, _ := legacyFixture(t)
	s, err := Open(diffDir, nil)
	if err != nil {
		t.Fatal(err)
	}
	src := t.TempDir()
	_ = os.WriteFile(filepath.Join(src, "c.txt"), []byte("z"), 0o644)
	if _, err := s.CaptureFolder("DEMO-PROJ/DEMO-BATCH/正式版本/DEMO-G-APP_V01.1Y_B46", src, "seal"); err != nil {
		t.Fatal(err)
	}
	s.WaitReconcile()
	_ = s.Close()

	res, err := ExportLegacy(diffDir)
	if err != nil {
		t.Fatal(err)
	}
	if res.Snapshots != 3 || res.Cards != 1 {
		t.Fatalf("export = %+v, want 3 snapshots / 1 card", res)
	}
	raw, err := os.ReadFile(filepath.Join(diffDir, "state.json"))
	if err != nil {
		t.Fatal(err)
	}
	// The exported file reads with the pre-rc5 structure.
	var st storeState
	if err := json.Unmarshal(raw, &st); err != nil {
		t.Fatalf("exported state.json does not parse as the legacy format: %v", err)
	}
	if len(st.Snapshots) != 3 || len(st.Cards) != 1 || len(st.ChainBaselines) != 0 || // retired by 0.9.4
		st.NextSeq < 3 {
		t.Fatalf("exported state = %d snaps / %d cards / %d baselines / next %d", len(st.Snapshots), len(st.Cards), len(st.ChainBaselines), st.NextSeq)
	}
	// A legacy-JSON reader (the old exe) sees all three.
	old, err := openStore(diffDir, nil, nil, openOpts{legacyJSON: true})
	if err != nil {
		t.Fatal(err)
	}
	if n := len(old.ListSnapshots("")); n != 3 {
		t.Fatalf("legacy reader sees %d snapshots, want 3", n)
	}
	_ = dataDir
}

func TestRC5B2Fsck(t *testing.T) {
	_, diffDir, _ := legacyFixture(t)
	s, err := Open(diffDir, nil)
	if err != nil {
		t.Fatal(err)
	}
	snaps := s.ListSnapshots("")
	_ = s.Close()
	if probs, err := Fsck(diffDir); err != nil || len(probs) != 0 {
		t.Fatalf("clean store: problems %v, err %v", probs, err)
	}
	_ = os.Remove(filepath.Join(diffDir, "snapshots", snaps[0].ID+".json.gz"))
	_ = os.WriteFile(filepath.Join(diffDir, "reports", "orphan.json.gz.tmp"), []byte("x"), 0o644)
	probs, err := Fsck(diffDir)
	if err != nil {
		t.Fatal(err)
	}
	joined := strings.Join(probs, "\n")
	if !strings.Contains(joined, snaps[0].ID) || !strings.Contains(joined, "orphan.json.gz.tmp") {
		t.Fatalf("fsck missed the planted problems:\n%s", joined)
	}
}
