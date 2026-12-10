package diffstore

import (
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"testing"
)

// TestRC5WriteLegacyFixture writes a pre-rc5 diff directory (legacy
// state.json backend) for the Windows CI kill-loop scenario
// (quality/vrstress killloop). It only runs when VR_LEGACY_FIXTURE_DIR
// names an output data_dir; VR_LEGACY_FIXTURE_N sets the snapshot count.
func TestRC5WriteLegacyFixture(t *testing.T) {
	out := os.Getenv("VR_LEGACY_FIXTURE_DIR")
	if out == "" {
		t.Skip("VR_LEGACY_FIXTURE_DIR not set")
	}
	n, _ := strconv.Atoi(os.Getenv("VR_LEGACY_FIXTURE_N"))
	if n <= 0 {
		n = 300
	}
	src := t.TempDir()
	for i := 0; i < 20; i++ {
		p := filepath.Join(src, "com", "demo", fmt.Sprintf("Class%02d.class", i))
		_ = os.MkdirAll(filepath.Dir(p), 0o755)
		if err := os.WriteFile(p, []byte(fmt.Sprintf("DEMO-%d", i)), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	s, err := openStore(filepath.Join(out, "diff"), nil, nil, openOpts{legacyJSON: true})
	if err != nil {
		t.Fatal(err)
	}
	for i := 0; i < n; i++ {
		rel := fmt.Sprintf("DEMO-PROJ/DEMO-BATCH-%04d/正式版本/DEMO-G-APP_V01.1Y_B44", i)
		if _, err := s.CaptureFolder(rel, src, "seal"); err != nil {
			t.Fatal(err)
		}
	}
	s.WaitReconcile()
	t.Logf("legacy fixture: %d snapshots in %s", len(s.ListSnapshots("")), out)
}
