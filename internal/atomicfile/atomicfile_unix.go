//go:build !windows

package atomicfile

import (
	"errors"
	"os"
	"path/filepath"
	"syscall"
)

// isTransientRenameError: unix renames within one filesystem do not
// hit Windows-style sharing locks; only an interrupted syscall is
// worth an immediate retry.
func isTransientRenameError(err error) bool {
	return errors.Is(err, syscall.EINTR)
}

func renameDurable(from, to string) error {
	if err := os.Rename(from, to); err != nil {
		return err
	}
	if err := SyncDir(filepath.Dir(to)); err != nil {
		return err
	}
	return SyncDir(filepath.Dir(from))
}

// SyncDir puts the names in a folder on the disk. Some file systems do
// not offer that for folders; nothing can be done there.
func SyncDir(dir string) error {
	d, err := os.Open(dir)
	if err != nil {
		return err
	}
	defer d.Close()
	if err := d.Sync(); err != nil && !errors.Is(err, syscall.EINVAL) && !errors.Is(err, syscall.ENOTSUP) {
		return err
	}
	return nil
}
