//go:build !windows

package web

import "os"

func isShareReparsePoint(fi os.FileInfo) bool {
	return false
}
