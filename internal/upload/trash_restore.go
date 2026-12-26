package upload

import (
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"strings"

	"version-relay/internal/atomicfile"
)

// Names of the two folders a restore from a trash area on another volume
// uses; both hold copies and are swept at start-up.
const (
	restoreTmpPrefix  = ".vr-restore-"
	restoreDonePrefix = ".vr-restored-"
)

// restoreNote, next to a copy, says what it is a copy of. It is written
// once the copy is complete and flushed: a copy without it is a part.
const restoreNote = "restore.json"

// RestoreFrom names an item restored from another volume.
type RestoreFrom struct {
	Src string `json:"src"` // in the trash
	Dst string `json:"dst"` // where it belongs
}

// MoveOutOfTrash moves an item from the trash back to dst, whose parent
// must exist. On one volume that is a rename. From another volume the
// item is copied to tmpDir first, which the configuration keeps on dst's
// volume, checked there and renamed into place in one step: dst never
// holds a part of it, and the trash keeps the item until the new place is
// on the disk.
func MoveOutOfTrash(trashDir, tmpDir, src, dst string) error {
	err := renameFn(src, dst)
	if err == nil || !errors.Is(err, errCrossDevice) {
		return err
	}
	tmp, err := os.MkdirTemp(tmpDir, restoreTmpPrefix+"*")
	if err != nil {
		return err
	}
	defer dropCopy(tmp)
	item := filepath.Join(tmp, "item")
	if err := copyTree(src, item); err != nil {
		return fmt.Errorf("跨盘复制没有完成，内容仍在回收区: %w", err)
	}
	note, err := json.Marshal(RestoreFrom{Src: src, Dst: dst})
	if err != nil {
		return err
	}
	if err := writeSynced(filepath.Join(tmp, restoreNote), note); err != nil {
		return err
	}
	if _, err := os.Lstat(dst); !os.IsNotExist(err) {
		return errors.New("原位置已有同名内容，内容仍在回收区")
	}
	if err := renameDurableFn(item, dst); err != nil {
		if _, serr := os.Lstat(dst); serr == nil { // moved, but perhaps not for good
			_ = renameFn(dst, item)
		}
		return fmt.Errorf("放回原位没有成功，内容仍在回收区: %w", err)
	}
	// The item is back; what the trash still has is a copy. It leaves the
	// trash in one step too, so that a stop here does not show half of it.
	done, err := os.MkdirTemp(filepath.Dir(trashDir), restoreDonePrefix+"*")
	if err == nil {
		defer os.RemoveAll(done)
		err = renameFn(src, filepath.Join(done, "item"))
	}
	if err != nil {
		_ = os.RemoveAll(src)
	}
	return nil
}

// SweepRestores removes what a restore interrupted by a stop left behind.
// A copy which is the only one left, neither in the trash nor in its
// place, is not a leftover: it goes where it belongs, or stays.
func SweepRestores(trashDir, tmpDir string) (removed int, placed, kept []RestoreFrom) {
	leftovers := func(dir, prefix string) (out []string) {
		entries, _ := os.ReadDir(dir)
		for _, e := range entries {
			if e.IsDir() && strings.HasPrefix(e.Name(), prefix) {
				out = append(out, filepath.Join(dir, e.Name()))
			}
		}
		return out
	}
	for _, tmp := range leftovers(tmpDir, restoreTmpPrefix) {
		if from, only := onlyCopy(tmp); only {
			err := errors.New("unreadable")
			if from.Dst != "" {
				err = os.MkdirAll(filepath.Dir(from.Dst), 0o755)
			}
			if err == nil {
				err = renameDurableFn(filepath.Join(tmp, "item"), from.Dst)
			}
			if err != nil {
				kept = append(kept, from)
				continue
			}
			placed = append(placed, from)
		}
		if dropCopy(tmp) == nil {
			removed++
		}
	}
	for _, done := range leftovers(filepath.Dir(trashDir), restoreDonePrefix) {
		if len(kept) == 0 && os.RemoveAll(done) == nil {
			removed++
		}
	}
	return removed, placed, kept
}

// onlyCopy: the item left the trash, which happens only after the copy
// was complete and flushed, and is not in its place. Anything that cannot
// be told counts as the only copy.
func onlyCopy(tmp string) (from RestoreFrom, only bool) {
	if _, err := os.Lstat(filepath.Join(tmp, "item")); os.IsNotExist(err) {
		return from, false
	}
	b, err := atomicfile.ReadFile(filepath.Join(tmp, restoreNote))
	if err != nil && !os.IsNotExist(err) {
		return from, true
	}
	if json.Unmarshal(b, &from) != nil || from.Src == "" || from.Dst == "" {
		return from, false // a part; the trash was not touched yet
	}
	if _, err := os.Lstat(from.Src); !os.IsNotExist(err) {
		return from, false
	}
	_, err = os.Lstat(from.Dst)
	return from, err != nil
}

// dropCopy deletes a copy's folder, the note first: a copy that is only
// partly deleted, because a file is in use, never counts as complete.
func dropCopy(tmp string) error {
	if err := os.Remove(filepath.Join(tmp, restoreNote)); err != nil && !os.IsNotExist(err) {
		return err
	}
	return os.RemoveAll(tmp)
}

func writeSynced(path string, b []byte) error {
	if err := os.WriteFile(path, b, 0o644); err != nil {
		return err
	}
	if err := atomicfile.SyncFile(path); err != nil {
		return err
	}
	return atomicfile.SyncDir(filepath.Dir(path))
}

// copyTree copies a file or folder with modes and times and reads every
// copy back to compare it.
func copyTree(src, dst string) error {
	var dirs [][2]string
	err := filepath.WalkDir(src, func(p string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		rel, err := filepath.Rel(src, p)
		if err != nil {
			return err
		}
		to := filepath.Join(dst, rel)
		switch {
		case d.IsDir():
			dirs = append(dirs, [2]string{p, to})
			return os.MkdirAll(to, 0o755)
		case !d.Type().IsRegular():
			return fmt.Errorf("遇到非普通文件 %s", rel)
		}
		if err := copyFileChecked(p, to); err != nil {
			return fmt.Errorf("%s: %w", rel, err)
		}
		return sameAttrs(p, to)
	})
	if err != nil {
		return err
	}
	for i := len(dirs) - 1; i >= 0; i-- { // writing into a folder changes its time
		if err := atomicfile.SyncDir(dirs[i][1]); err != nil {
			return err
		}
		if err := sameAttrs(dirs[i][0], dirs[i][1]); err != nil {
			return err
		}
	}
	return nil
}

func copyFileChecked(src, dst string) error {
	in, err := os.Open(src)
	if err != nil {
		return err
	}
	defer in.Close()
	out, err := os.OpenFile(dst, os.O_CREATE|os.O_EXCL|os.O_RDWR, 0o644)
	if err != nil {
		return err
	}
	defer out.Close()
	want, got := sha256.New(), sha256.New()
	n, err := io.Copy(io.MultiWriter(out, want), in)
	if err != nil {
		return err
	}
	if err := out.Sync(); err != nil {
		return err
	}
	if _, err := out.Seek(0, io.SeekStart); err != nil {
		return err
	}
	m, err := io.Copy(got, out)
	if err != nil {
		return err
	}
	if n != m || string(want.Sum(nil)) != string(got.Sum(nil)) {
		return errors.New("复制后核对不一致")
	}
	return out.Close()
}

func sameAttrs(src, dst string) error {
	fi, err := os.Stat(src)
	if err != nil {
		return err
	}
	// The time first: a read-only file does not take it on Windows.
	if err := os.Chtimes(dst, fi.ModTime(), fi.ModTime()); err != nil {
		return err
	}
	return os.Chmod(dst, fi.Mode().Perm())
}
