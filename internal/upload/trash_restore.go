package upload

import (
	"crypto/sha256"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
)

// Names of the two folders a restore from a trash area on another volume
// uses; both hold copies only and are swept at start-up.
const (
	restoreTmpPrefix  = ".vr-restore-"
	restoreDonePrefix = ".vr-restored-"
)

// MoveOutOfTrash moves an item from the trash back to dst, whose parent
// must exist. On one volume that is a rename. From another volume the
// item is copied to tmpDir first, which the configuration keeps on dst's
// volume, checked there and renamed into place in one step: dst never
// holds a part of it, and until then the trash keeps the item.
func MoveOutOfTrash(trashDir, tmpDir, src, dst string) error {
	err := renameFn(src, dst)
	if err == nil || !errors.Is(err, errCrossDevice) {
		return err
	}
	tmp, err := os.MkdirTemp(tmpDir, restoreTmpPrefix+"*")
	if err != nil {
		return err
	}
	defer os.RemoveAll(tmp)
	item := filepath.Join(tmp, "item")
	if err := copyTree(src, item); err != nil {
		return fmt.Errorf("跨盘复制没有完成，内容仍在回收区: %w", err)
	}
	if _, err := os.Lstat(dst); !os.IsNotExist(err) {
		return errors.New("原位置已有同名内容，内容仍在回收区")
	}
	if err := renameFn(item, dst); err != nil {
		return err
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
func SweepRestores(trashDir, tmpDir string) (removed int) {
	for dir, prefix := range map[string]string{tmpDir: restoreTmpPrefix, filepath.Dir(trashDir): restoreDonePrefix} {
		entries, _ := os.ReadDir(dir)
		for _, e := range entries {
			if e.IsDir() && strings.HasPrefix(e.Name(), prefix) && os.RemoveAll(filepath.Join(dir, e.Name())) == nil {
				removed++
			}
		}
	}
	return removed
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
