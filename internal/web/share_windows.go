//go:build windows

package web

import (
	"os"
	"syscall"
)

// isShareReparsePoint reports whether fi is a Windows reparse point
// (directory junction, mount point, symlink, etc.). Go 1.23+ no longer
// sets os.ModeSymlink on directory junctions, so checking the raw Win32
// FILE_ATTRIBUTE_REPARSE_POINT flag is required.
func isShareReparsePoint(fi os.FileInfo) bool {
	if fi == nil {
		return true
	}
	if d, ok := fi.Sys().(*syscall.Win32FileAttributeData); ok {
		if d.FileAttributes&syscall.FILE_ATTRIBUTE_REPARSE_POINT != 0 {
			return true
		}
	}
	return false
}
