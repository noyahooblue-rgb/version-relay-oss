//go:build windows

package atomicfile

import (
	"errors"
	"os"
	"path/filepath"
	"strings"
	"syscall"

	"golang.org/x/sys/windows"
)

// isTransientRenameError: on Windows the transient lock shows up as
// ERROR_SHARING_VIOLATION (32), ERROR_ACCESS_DENIED (5) or
// ERROR_LOCK_VIOLATION (33) — an AV scanner or indexer holding the
// temp or destination file open for a few dozen milliseconds.
func isTransientRenameError(err error) bool {
	var errno syscall.Errno
	if !errors.As(err, &errno) {
		return false
	}
	switch errno {
	case syscall.Errno(32), // ERROR_SHARING_VIOLATION
		syscall.Errno(5),  // ERROR_ACCESS_DENIED
		syscall.Errno(33): // ERROR_LOCK_VIOLATION
		return true
	}
	return false
}

// renameDurable: with WRITE_THROUGH the call returns after the move is on
// the disk. Like os.Rename it replaces a file at to, not a folder.
func renameDurable(from, to string) error {
	f, err := windows.UTF16PtrFromString(longPath(from))
	if err != nil {
		return err
	}
	t, err := windows.UTF16PtrFromString(longPath(to))
	if err != nil {
		return err
	}
	if err := windows.MoveFileEx(f, t, windows.MOVEFILE_REPLACE_EXISTING|windows.MOVEFILE_WRITE_THROUGH); err != nil {
		return &os.LinkError{Op: "rename", Old: from, New: to, Err: err}
	}
	return nil
}

// longPath lets the call take paths of 260 characters and more, which
// the os package does by itself.
func longPath(p string) string {
	if len(p) < 240 || strings.HasPrefix(p, `\\?\`) || !filepath.IsAbs(p) {
		return p
	}
	p = filepath.Clean(p)
	if strings.HasPrefix(p, `\\`) {
		return `\\?\UNC\` + p[2:]
	}
	return `\\?\` + p
}

// SyncDir: Windows has no flush for a folder; renameDurable and the flush
// of the files in it cover the names.
func SyncDir(string) error { return nil }
