package seal

import (
	"errors"
	"os"
	"path/filepath"
	"testing"

	"version-relay/internal/store"
)

func TestN9_03_SaveLayerChecksCleansTmpOnWriteFailure(t *testing.T) {
	root := t.TempDir()
	sealsDir := filepath.Join(t.TempDir(), "seals")
	st, err := store.New(root)
	if err != nil {
		t.Fatal(err)
	}
	s, err := New(sealsDir, st, "MANIFEST.sha256")
	if err != nil {
		t.Fatal(err)
	}

	const layerRel = "演示项目/DEMO-B44/正式版本"
	tmpPath := s.checksPath(layerRel) + ".tmp"

	origWrite := writeChecksFile
	t.Cleanup(func() { writeChecksFile = origWrite })
	writeChecksFile = func(p string, data []byte) error {
		// Simulate a partial write that created the .tmp file before failing (e.g. disk full).
		_ = os.WriteFile(p, []byte("partial"), 0o644)
		return errors.New("injected disk full")
	}

	err = s.SaveLayerChecks(layerRel, "deadbeef", []CheckEntry{{Rel: "DEMO-G-APP_V01.1Y_B44.10/demo-app.jar", SHA1: "a", MD5: "b", Size: 1}})
	if err == nil {
		t.Fatal("expected SaveLayerChecks to fail on injected write error")
	}
	if _, statErr := os.Stat(tmpPath); !os.IsNotExist(statErr) {
		t.Fatalf("expected %s to be removed on write failure, stat err = %v", tmpPath, statErr)
	}
}

func TestN9_03_SaveLayerChecksCleansTmpOnReplaceFailure(t *testing.T) {
	root := t.TempDir()
	sealsDir := filepath.Join(t.TempDir(), "seals")
	st, err := store.New(root)
	if err != nil {
		t.Fatal(err)
	}
	s, err := New(sealsDir, st, "MANIFEST.sha256")
	if err != nil {
		t.Fatal(err)
	}

	const layerRel = "演示项目/DEMO-B44/正式版本"
	tmpPath := s.checksPath(layerRel) + ".tmp"

	origReplace := replaceChecksFile
	t.Cleanup(func() { replaceChecksFile = origReplace })
	replaceChecksFile = func(src, dst string) error {
		return errors.New("injected replace lock error")
	}

	err = s.SaveLayerChecks(layerRel, "deadbeef", []CheckEntry{{Rel: "DEMO-G-APP_V01.1Y_B44.10/demo-app.jar", SHA1: "a", MD5: "b", Size: 1}})
	if err == nil {
		t.Fatal("expected SaveLayerChecks to fail on injected replace error")
	}
	if _, statErr := os.Stat(tmpPath); !os.IsNotExist(statErr) {
		t.Fatalf("expected %s to be removed on replace failure, stat err = %v", tmpPath, statErr)
	}
}
