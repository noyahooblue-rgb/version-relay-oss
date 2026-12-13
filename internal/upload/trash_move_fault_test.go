package upload

// rc6 B2 final-review P1: movePath must never lose files. A same-volume
// rename that fails leaves everything untouched; a cross-volume copy
// that fails part-way moves what it already moved back, never deletes.

import (
	"errors"
	"os"
	"path/filepath"
	"sort"
	"testing"
)

func seedTree(t *testing.T, root string, files map[string]string) {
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

func treeFiles(t *testing.T, root string) map[string]string {
	t.Helper()
	out := map[string]string{}
	_ = filepath.WalkDir(root, func(p string, d os.DirEntry, err error) error {
		if err != nil || d.IsDir() {
			return nil
		}
		rel, _ := filepath.Rel(root, p)
		b, _ := os.ReadFile(p)
		out[filepath.ToSlash(rel)] = string(b)
		return nil
	})
	return out
}

var sampleTree = map[string]string{"a.txt": "A", "sub/b.txt": "B", "sub/c.txt": "C", "z.txt": "Z"}

func TestMovePathSameVolumeRenameFailureTouchesNothing(t *testing.T) {
	src := filepath.Join(t.TempDir(), "v")
	dst := filepath.Join(t.TempDir(), "trash", "v")
	seedTree(t, src, sampleTree)
	_ = os.MkdirAll(filepath.Dir(dst), 0o755)
	oldRename := renameFn
	defer func() { renameFn = oldRename }()
	renameFn = func(a, b string) error {
		return &os.LinkError{Op: "rename", Old: a, New: b, Err: errors.New("sharing violation")}
	}
	err := movePath(src, dst)
	if err == nil {
		t.Fatal("a failed same-volume rename must be an error")
	}
	if got := treeFiles(t, src); len(got) != len(sampleTree) {
		t.Fatalf("source changed: %v", got)
	}
	if _, err := os.Stat(dst); !os.IsNotExist(err) {
		t.Fatalf("destination created: %v", err)
	}
}

func TestMovePathCrossVolumeFailureMovesBack(t *testing.T) {
	src := filepath.Join(t.TempDir(), "v")
	dst := filepath.Join(t.TempDir(), "trash", "v")
	seedTree(t, src, sampleTree)
	_ = os.MkdirAll(filepath.Dir(dst), 0o755)
	oldRename, oldMove := renameFn, moveFileFn
	defer func() { renameFn, moveFileFn = oldRename, oldMove }()
	crossOnce := true
	renameFn = func(a, b string) error {
		if crossOnce { // the whole-directory rename: another volume
			crossOnce = false
			return &os.LinkError{Op: "rename", Old: a, New: b, Err: errCrossDevice}
		}
		return os.Rename(a, b)
	}
	var moved []string
	moveFileFn = func(a, b string) error {
		if len(moved) == 2 { // third file fails
			return errors.New("injected copy failure")
		}
		moved = append(moved, a)
		return moveFile(a, b)
	}
	if err := movePath(src, dst); err == nil {
		t.Fatal("injected failure not reported")
	}
	got := treeFiles(t, src)
	var keys []string
	for k := range got {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	if len(got) != len(sampleTree) {
		t.Fatalf("files lost from the source after rollback: %v", keys)
	}
	for k, v := range sampleTree {
		if got[k] != v {
			t.Fatalf("%s = %q, want %q", k, got[k], v)
		}
	}
	if left := treeFiles(t, dst); len(left) != 0 {
		t.Fatalf("files left in trash: %v", left)
	}
}

func TestMovePathCrossVolumeSuccess(t *testing.T) {
	src := filepath.Join(t.TempDir(), "v")
	dst := filepath.Join(t.TempDir(), "trash", "v")
	seedTree(t, src, sampleTree)
	_ = os.MkdirAll(filepath.Dir(dst), 0o755)
	oldRename := renameFn
	defer func() { renameFn = oldRename }()
	first := true
	renameFn = func(a, b string) error {
		if first {
			first = false
			return &os.LinkError{Op: "rename", Old: a, New: b, Err: errCrossDevice}
		}
		return os.Rename(a, b)
	}
	if err := movePath(src, dst); err != nil {
		t.Fatal(err)
	}
	if got := treeFiles(t, dst); len(got) != len(sampleTree) {
		t.Fatalf("trash has %v", got)
	}
	if _, err := os.Stat(src); !os.IsNotExist(err) {
		t.Fatal("source still there")
	}
}
