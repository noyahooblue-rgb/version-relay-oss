package fsopen

import (
	"io"
	"os"
	"path/filepath"
	"runtime"
	"testing"
)

// A folder holding a file open for a download: on POSIX the folder
// rename succeeds and the download reads on; on Windows the rename is
// refused even with FILE_SHARE_DELETE (windows-ci, PR #40) — the
// delete then reports "文件被占用" and moves nothing. Either way the
// open handle keeps reading the full content and nothing is lost.
func TestOpenParentRenameKeepsReading(t *testing.T) {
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
	rerr := os.Rename(ver, trash)
	if runtime.GOOS == "windows" {
		if rerr == nil {
			t.Log("Windows allowed the folder rename; the D6 limit note in fsopen.go can be dropped")
		} else if _, err := os.Stat(filepath.Join(ver, "a.jar")); err != nil {
			t.Fatalf("refused folder rename must leave the file in place: %v", err)
		}
	} else if rerr != nil {
		t.Fatalf("rename of a folder holding an open download: %v", rerr)
	}
	rest, err := io.ReadAll(f)
	if err != nil {
		t.Fatalf("download must keep reading: %v", err)
	}
	if got := string(head) + string(rest); got != want {
		t.Fatalf("read %q, want %q", got, want)
	}
}

// The case D6 fixes on Windows: the open FILE itself can be moved (a
// single-file delete or a shared-area delete during a download).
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
