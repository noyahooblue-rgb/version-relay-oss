package upload

// rc6 B2 final-review P1: movePath must never lose files. A same-volume
// rename that fails leaves everything untouched; a cross-volume copy
// that fails part-way moves what it already moved back, never deletes.

import (
	"errors"
	"os"
	"path/filepath"
	"sort"
	"strings"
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
		if !strings.HasPrefix(b, dst) { // a rollback move: let it through
			return moveFile(a, b)
		}
		if len(moved) == 2 { // third forward file fails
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

// Rollback itself fails for one file: nothing is lost — every file is
// either back at the source or still in the trash, and the error says so.
func TestMovePathCrossVolumeRollbackStuckKeepsFiles(t *testing.T) {
	src := filepath.Join(t.TempDir(), "v")
	dst := filepath.Join(t.TempDir(), "trash", "v")
	seedTree(t, src, sampleTree)
	_ = os.MkdirAll(filepath.Dir(dst), 0o755)
	oldRename, oldMove := renameFn, moveFileFn
	defer func() { renameFn, moveFileFn = oldRename, oldMove }()
	first := true
	renameFn = func(a, b string) error {
		if first {
			first = false
			return &os.LinkError{Op: "rename", Old: a, New: b, Err: errCrossDevice}
		}
		return os.Rename(a, b)
	}
	forward := 0
	moveFileFn = func(a, b string) error {
		if filepath.Dir(b) == filepath.Dir(src) || strings.HasPrefix(b, src+string(os.PathSeparator)) {
			// a rollback move: the first one back fails
			if forward == 2 {
				forward = 99
				return errors.New("injected rollback failure")
			}
			return moveFile(a, b)
		}
		if forward == 2 {
			return errors.New("injected copy failure")
		}
		forward++
		return moveFile(a, b)
	}
	err := movePath(src, dst)
	if err == nil || !strings.Contains(err.Error(), "未能移回") {
		t.Fatalf("err = %v, want a 未能移回 report", err)
	}
	all := treeFiles(t, src)
	for k, v := range treeFiles(t, dst) {
		all[k] = v
	}
	for k, v := range sampleTree {
		if all[k] != v {
			t.Fatalf("%s lost (src+trash = %v)", k, all)
		}
	}
}

func TestMovePathCrossVolumeSingleFile(t *testing.T) {
	dir := t.TempDir()
	src := filepath.Join(dir, "a.txt")
	dst := filepath.Join(t.TempDir(), "a.txt")
	if err := os.WriteFile(src, []byte("A"), 0o644); err != nil {
		t.Fatal(err)
	}
	oldRename := renameFn
	defer func() { renameFn = oldRename }()
	renameFn = func(a, b string) error {
		return &os.LinkError{Op: "rename", Old: a, New: b, Err: errCrossDevice}
	}
	if err := movePath(src, dst); err != nil {
		t.Fatal(err)
	}
	if b, _ := os.ReadFile(dst); string(b) != "A" {
		t.Fatal("not moved")
	}
	if _, err := os.Stat(src); !os.IsNotExist(err) {
		t.Fatal("source still there")
	}
}
