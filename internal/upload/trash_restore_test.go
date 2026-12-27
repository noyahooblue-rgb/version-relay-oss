package upload

import (
	"encoding/json"
	"errors"
	"maps"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// 0.9.3: a restore from a trash area on another volume.

// crossVolume lets renames between trash and the rest fail as they do
// between two volumes; fail may add another error.
func crossVolume(t *testing.T, trash string, fail func(from, to string) error) {
	old, oldDurable := renameFn, renameDurableFn
	t.Cleanup(func() { renameFn, renameDurableFn = old, oldDurable })
	side := func(p string) bool { return strings.HasPrefix(p, filepath.Dir(trash)) }
	renameFn = func(from, to string) error {
		if side(from) != side(to) {
			return &os.LinkError{Op: "rename", Old: from, New: to, Err: errCrossDevice}
		}
		if fail != nil {
			if err := fail(from, to); err != nil {
				return err
			}
		}
		return os.Rename(from, to)
	}
	renameDurableFn = renameFn
}

func TestMoveOutOfTrashFromAnotherVolume(t *testing.T) {
	trash, tmp, root := filepath.Join(t.TempDir(), "trash"), t.TempDir(), t.TempDir()
	src, dst := filepath.Join(trash, "s1", "v"), filepath.Join(root, "v")
	seedTree(t, src, sampleTree)
	at := time.Date(2025, 1, 2, 3, 4, 5, 0, time.UTC)
	for _, p := range []string{"a.txt", "sub"} {
		if err := os.Chtimes(filepath.Join(src, p), at, at); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.Chmod(filepath.Join(src, "a.txt"), 0o444); err != nil {
		t.Fatal(err)
	}
	crossVolume(t, trash, nil)
	if err := MoveOutOfTrash(trash, tmp, src, dst); err != nil {
		t.Fatal(err)
	}
	if got := treeFiles(t, dst); !maps.Equal(got, sampleTree) {
		t.Fatalf("restored %v", got)
	}
	for _, p := range []string{"a.txt", "sub"} {
		if fi, err := os.Stat(filepath.Join(dst, p)); err != nil || !fi.ModTime().Equal(at) {
			t.Errorf("%s: %v %v", p, fi, err)
		}
	}
	if fi, _ := os.Stat(filepath.Join(dst, "a.txt")); fi.Mode().Perm()&0o200 != 0 {
		t.Error("the read-only attribute is lost")
	}
	if _, err := os.Stat(src); !os.IsNotExist(err) {
		t.Errorf("the trash still has it: %v", err)
	}
	if n, _, _ := SweepRestores(trash, tmp); n != 0 {
		t.Errorf("%d folders left", n)
	}
	// A single file.
	seedTree(t, filepath.Join(trash, "s2"), map[string]string{"one.txt": "1"})
	if err := MoveOutOfTrash(trash, tmp, filepath.Join(trash, "s2", "one.txt"), filepath.Join(root, "one.txt")); err != nil {
		t.Fatal(err)
	}
	if b, _ := os.ReadFile(filepath.Join(root, "one.txt")); string(b) != "1" {
		t.Errorf("file %q", b)
	}
}

func TestMoveOutOfTrashFailureKeepsTheItem(t *testing.T) {
	trash, tmp, root := filepath.Join(t.TempDir(), "trash"), t.TempDir(), t.TempDir()
	src, dst := filepath.Join(trash, "s1", "v"), filepath.Join(root, "v")
	seedTree(t, src, sampleTree)
	crossVolume(t, trash, func(_, to string) error {
		if to == dst {
			return errors.New("sharing violation")
		}
		return nil
	})
	if err := MoveOutOfTrash(trash, tmp, src, dst); err == nil {
		t.Fatal("want an error")
	}
	if got := treeFiles(t, src); !maps.Equal(got, sampleTree) {
		t.Fatalf("the trash lost files: %v", got)
	}
	if _, err := os.Stat(dst); !os.IsNotExist(err) {
		t.Fatal("something is at the target")
	}
	if left, _ := os.ReadDir(tmp); len(left) != 0 {
		t.Fatalf("temp not empty: %v", left)
	}
}

func TestSweepRestores(t *testing.T) {
	trash, tmp := filepath.Join(t.TempDir(), "trash"), t.TempDir()
	seedTree(t, tmp, map[string]string{restoreTmpPrefix + "1/item/a": "x", "keep/a": "x"})
	seedTree(t, filepath.Dir(trash), map[string]string{restoreDonePrefix + "1/item/a": "x", "trash/s/a": "x"})
	if n, placed, kept := SweepRestores(trash, tmp); n != 2 || len(placed)+len(kept) != 0 {
		t.Fatalf("swept %d", n)
	}
	if len(treeFiles(t, tmp)) != 1 || len(treeFiles(t, trash)) != 1 {
		t.Fatal("swept too much")
	}
}

// The new place did not reach the disk for sure: the trash keeps its item.
func TestMoveOutOfTrashNotYetOnDisk(t *testing.T) {
	trash, tmp, root := filepath.Join(t.TempDir(), "trash"), t.TempDir(), t.TempDir()
	src, dst := filepath.Join(trash, "s1", "v"), filepath.Join(root, "v")
	seedTree(t, src, sampleTree)
	crossVolume(t, trash, nil)
	renameDurableFn = func(from, to string) error {
		if err := os.Rename(from, to); err != nil {
			return err
		}
		return errors.New("flush failed")
	}
	if err := MoveOutOfTrash(trash, tmp, src, dst); err == nil {
		t.Fatal("want an error")
	}
	if got := treeFiles(t, src); !maps.Equal(got, sampleTree) {
		t.Fatalf("the trash lost files: %v", got)
	}
	if _, err := os.Stat(dst); !os.IsNotExist(err) {
		t.Fatal("a failed restore must not stay in place")
	}
}

// A power cut took back the rename while the trash was already emptied.
func TestSweepRestoresKeepsTheOnlyCopy(t *testing.T) {
	trash, tmp, root := filepath.Join(t.TempDir(), "trash"), t.TempDir(), t.TempDir()
	dst := filepath.Join(root, "layer", "v")
	copyOf := func(name string) string {
		dir := filepath.Join(tmp, restoreTmpPrefix+name)
		seedTree(t, filepath.Join(dir, "item"), sampleTree)
		note, _ := json.Marshal(RestoreFrom{Src: filepath.Join(trash, "s1", "v"), Dst: dst})
		if err := os.WriteFile(filepath.Join(dir, restoreNote), note, 0o644); err != nil {
			t.Fatal(err)
		}
		return dir
	}
	dir := copyOf("1")
	seedTree(t, filepath.Dir(trash), map[string]string{restoreDonePrefix + "1/item/a": "x"})
	old := renameDurableFn
	t.Cleanup(func() { renameDurableFn = old })
	renameDurableFn = func(string, string) error { return errors.New("disk trouble") }
	if n, _, kept := SweepRestores(trash, tmp); n != 0 || len(kept) != 1 {
		t.Fatalf("swept %d, kept %v", n, kept)
	}
	if got := treeFiles(t, filepath.Join(dir, "item")); !maps.Equal(got, sampleTree) {
		t.Fatalf("the only copy lost files: %v", got)
	}
	renameDurableFn = old
	if n, placed, _ := SweepRestores(trash, tmp); n != 2 || len(placed) != 1 {
		t.Fatalf("swept %d, placed %v", n, placed)
	}
	if got := treeFiles(t, dst); !maps.Equal(got, sampleTree) {
		t.Fatalf("placed %v", got)
	}
	// In place, or still in the trash: the copy is a leftover.
	dir = copyOf("2")
	if n, placed, _ := SweepRestores(trash, tmp); n != 1 || len(placed) != 0 {
		t.Fatalf("swept %d, placed %v", n, placed)
	}
	if _, err := os.Stat(dir); !os.IsNotExist(err) {
		t.Fatal("the leftover stays")
	}
}

func TestLockVersionHoldsBrowserLandings(t *testing.T) {
	m := &Manager{locks: newKeyedMutex()}
	unlock := m.LockVersion("p/b/功能版本/v")
	got := make(chan struct{})
	go func() {
		m.LockVersion("p/b/功能版本/v/sub")()
		close(got)
	}()
	select {
	case <-got:
		t.Fatal("a landing below the version must wait")
	case <-time.After(50 * time.Millisecond):
	}
	unlock()
	<-got
}

func TestDropCopyTakesTheNoteFirst(t *testing.T) {
	tmp := t.TempDir()
	seedTree(t, tmp, map[string]string{"item/a": "x", restoreNote + "/in-the-way": "x"}) // cannot be removed
	if err := dropCopy(tmp); err == nil {
		t.Fatal("want an error")
	}
	if _, err := os.Stat(filepath.Join(tmp, "item", "a")); err != nil {
		t.Fatalf("the copy must stay whole while its note stays: %v", err)
	}
}
