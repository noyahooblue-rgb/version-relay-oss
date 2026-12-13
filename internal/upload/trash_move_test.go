package upload

// rc6 B2 extra acceptance (2026-12-13): the trash move must be
// failure-atomic. The Windows locked-file case lives in
// internal/web (TestRC6B2ExtraLockedFileMoveFailsVersionIntact);
// these portable cases pin the mechanism: a non-cross-volume
// rename failure aborts with the source complete, and the
// cross-volume copy path restores already-removed files when the
// source removal fails midway.

import (
	"os"
	"path/filepath"
	"testing"
)

func writeTree(t *testing.T, root string, files map[string]string) {
	t.Helper()
	for rel, body := range files {
		p := filepath.Join(root, filepath.FromSlash(rel))
		if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(p, []byte(body), 0o644); err != nil {
			t.Fatal(err)
		}
	}
}

func assertTree(t *testing.T, root string, files map[string]string) {
	t.Helper()
	for rel, want := range files {
		got, err := os.ReadFile(filepath.Join(root, filepath.FromSlash(rel)))
		if err != nil {
			t.Fatalf("%s missing under %s: %v", rel, root, err)
		}
		if string(got) != want {
			t.Fatalf("%s = %q, want %q", rel, got, want)
		}
	}
}

// A rename failure that is NOT cross-volume (here: dst already
// exists as a non-empty directory) must abort the move: no
// copy-then-delete fallback, source complete, dst untouched.
func TestMovePathRenameFailureLeavesSourceIntact(t *testing.T) {
	base := t.TempDir()
	src := filepath.Join(base, "src")
	dst := filepath.Join(base, "dst")
	files := map[string]string{"a.txt": "first", "m.txt": "middle", "sub/z.bin": "last"}
	writeTree(t, src, files)
	writeTree(t, dst, map[string]string{"keep.txt": "pre-existing"})

	if err := movePath(src, dst); err == nil {
		t.Fatal("movePath onto existing non-empty dst succeeded, want error")
	}
	assertTree(t, src, files)
	assertTree(t, dst, map[string]string{"keep.txt": "pre-existing"})
	if _, err := os.Stat(filepath.Join(dst, "a.txt")); !os.IsNotExist(err) {
		t.Fatal("failed move copied files into dst")
	}
}

// The cross-volume helpers: copyTree leaves src untouched, and
// restoreMissing puts back files removed from src (the partial
// removal a locked file causes) from the copies.
func TestCopyTreeAndRestoreMissing(t *testing.T) {
	base := t.TempDir()
	src := filepath.Join(base, "src")
	dst := filepath.Join(base, "dst")
	files := map[string]string{"a.txt": "first", "m.txt": "middle", "sub/z.bin": "last"}
	writeTree(t, src, files)

	if err := copyTree(src, dst); err != nil {
		t.Fatal(err)
	}
	assertTree(t, src, files)
	assertTree(t, dst, files)

	// Simulate the partial src removal: earlier files gone, the
	// locked one still there.
	if err := os.Remove(filepath.Join(src, "a.txt")); err != nil {
		t.Fatal(err)
	}
	if err := os.Remove(filepath.Join(src, "m.txt")); err != nil {
		t.Fatal(err)
	}
	restoreMissing(src, dst)
	assertTree(t, src, files)
}

// moveFile: a non-cross-volume rename failure (dst exists) leaves
// src intact and no copy behind.
func TestMoveFileRenameFailureLeavesSourceIntact(t *testing.T) {
	base := t.TempDir()
	src := filepath.Join(base, "src.txt")
	dst := filepath.Join(base, "dst.txt")
	if err := os.WriteFile(src, []byte("src-body"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(dst, []byte("dst-body"), 0o644); err != nil {
		t.Fatal(err)
	}
	// Rename onto an existing file succeeds on Unix but fails on
	// Windows; only assert the invariant that must hold either
	// way: src content survives somewhere and no data is lost.
	err := moveFile(src, dst)
	if err != nil {
		got, rerr := os.ReadFile(src)
		if rerr != nil || string(got) != "src-body" {
			t.Fatalf("src lost after failed moveFile: %q %v", got, rerr)
		}
		got, rerr = os.ReadFile(dst)
		if rerr != nil || string(got) != "dst-body" {
			t.Fatalf("dst clobbered by failed moveFile: %q %v", got, rerr)
		}
	}
}
