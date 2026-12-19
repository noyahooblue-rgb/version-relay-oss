package fsopen

import (
	"io"
	"os"
	"path/filepath"
	"testing"
)

// The point of the package: a file held open for a download does not
// stop its version folder from being renamed into the trash, and the
// open handle keeps reading the same bytes. On Windows this is the
// FILE_SHARE_DELETE behaviour (windows-ci runs this test); before
// redesign v2 D6 the rename failed with a sharing violation.
func TestOpenDoesNotBlockRenameOfParent(t *testing.T) {
	root := t.TempDir()
	ver := filepath.Join(root, "DEMO-V1")
	if err := os.MkdirAll(ver, 0o755); err != nil {
		t.Fatal(err)
	}
	want := "DEMO 下载内容"
	if err := os.WriteFile(filepath.Join(ver, "a.jar"), []byte(want), 0o644); err != nil {
		t.Fatal(err)
	}
	f, err := Open(filepath.Join(ver, "a.jar"))
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	head := make([]byte, 4)
	if _, err := io.ReadFull(f, head); err != nil {
		t.Fatal(err)
	}
	trash := filepath.Join(root, "trash-DEMO-V1")
	if err := os.Rename(ver, trash); err != nil {
		t.Fatalf("rename of a folder holding an open download must succeed: %v", err)
	}
	rest, err := io.ReadAll(f)
	if err != nil {
		t.Fatalf("download must keep reading after the move: %v", err)
	}
	if got := string(head) + string(rest); got != want {
		t.Fatalf("read %q, want %q", got, want)
	}
	if _, err := os.Stat(filepath.Join(trash, "a.jar")); err != nil {
		t.Fatal(err)
	}
}

func TestOpenRenameOfFileItself(t *testing.T) {
	dir := t.TempDir()
	p := filepath.Join(dir, "b.jar")
	if err := os.WriteFile(p, []byte("DEMO"), 0o644); err != nil {
		t.Fatal(err)
	}
	f, err := Open(p)
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	if err := os.Rename(p, filepath.Join(dir, "b.jar.trash")); err != nil {
		t.Fatalf("rename of an open file must succeed: %v", err)
	}
	if fi, err := f.Stat(); err != nil || fi.Size() != 4 {
		t.Fatalf("stat via handle after move: %v %v", fi, err)
	}
}

func TestOpenDirectoryAndMissing(t *testing.T) {
	d, err := Open(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	d.Close()
	if _, err := Open(filepath.Join(t.TempDir(), "nope")); !os.IsNotExist(err) {
		t.Fatalf("missing file: %v", err)
	}
}
