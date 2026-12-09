//go:build !windows

package store

import "os"

// isReparsePoint: on unix the reparse-point analogue is a symlink.
func isReparsePoint(fi os.FileInfo) bool {
	return fi.Mode()&os.ModeSymlink != 0
}
