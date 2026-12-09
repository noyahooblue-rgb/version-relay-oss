//go:build windows

package store

import (
	"os"
	"syscall"
)

// isReparsePoint reports any FILE_ATTRIBUTE_REPARSE_POINT (symlinks,
// junctions, mount points — all types, per §4.4.5), not just the symlink
// subset that os.ModeSymlink exposes.
func isReparsePoint(fi os.FileInfo) bool {
	if fi.Mode()&os.ModeSymlink != 0 {
		return true
	}
	if d, ok := fi.Sys().(*syscall.Win32FileAttributeData); ok {
		return d.FileAttributes&syscall.FILE_ATTRIBUTE_REPARSE_POINT != 0
	}
	return false
}
