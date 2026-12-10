package main

import (
	"os"
	"path/filepath"
	"testing"

	"version-relay/internal/diffstore"
)

// rc5 §12.4: export-legacy and diff-fsck as command-line tools for
// 回退.bat and the operator.
func TestRC5B2ExportLegacyAndFsckCommands(t *testing.T) {
	dir := t.TempDir()
	root := filepath.Join(dir, "root")
	data := filepath.Join(dir, "data")
	_ = os.MkdirAll(root, 0o755)
	cfgPath := filepath.Join(dir, "version-relay.yaml")
	yaml := "storage:\n  root: " + root + "\n  data_dir: " + data + "\n"
	if err := os.WriteFile(cfgPath, []byte(yaml), 0o644); err != nil {
		t.Fatal(err)
	}
	// Nothing to export yet: a clear non-zero exit, nothing written.
	if code := cmdExportLegacy([]string{"-config", cfgPath}); code == 0 {
		t.Fatal("export-legacy without vr.db must fail")
	}
	s, err := diffstore.Open(filepath.Join(data, "diff"), nil)
	if err != nil {
		t.Fatal(err)
	}
	src := t.TempDir()
	_ = os.WriteFile(filepath.Join(src, "a.txt"), []byte("demo"), 0o644)
	if _, err := s.CaptureFolder("DEMO-PROJ/DEMO-BATCH/正式版本/DEMO-G-APP_V01.1Y_B44", src, "seal"); err != nil {
		t.Fatal(err)
	}
	_ = s.Close()
	if code := cmdDiffFsck([]string{"-config", cfgPath}); code != 0 {
		t.Fatalf("diff-fsck on a clean store = %d", code)
	}
	if code := cmdExportLegacy([]string{"-config", cfgPath}); code != 0 {
		t.Fatalf("export-legacy = %d", code)
	}
	if _, err := os.Stat(filepath.Join(data, "diff", "state.json")); err != nil {
		t.Fatal("export-legacy wrote no state.json")
	}
	_ = os.WriteFile(filepath.Join(data, "diff", "left.tmp"), []byte("x"), 0o644)
	if code := cmdDiffFsck([]string{"-config", cfgPath}); code != 1 {
		t.Fatalf("diff-fsck with a leftover temp file = %d, want 1", code)
	}
}
