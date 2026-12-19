// Package fsopen opens storage files for reading without blocking
// their deletion (redesign v2 D6).
//
// On Windows os.Open shares a file for read and write but NOT for
// delete, so while anyone downloads a file, moving that file into the
// trash fails with "文件被占用". Read opens of storage content go
// through Open, which on Windows also grants FILE_SHARE_DELETE: a
// single file (a file delete, a shared-area delete, an upload
// replacement) can be moved while a download is running, and the
// download keeps reading the same bytes from the moved file. On other
// systems Open is os.Open.
//
// Limit (measured on windows-ci, PR #40): Windows still refuses to
// rename a DIRECTORY while any file inside it is open, share flags or
// not. A version-folder delete during a download therefore still fails
// with "文件被占用……请稍后再试" and moves nothing (the delete is one
// rename; it is never split into per-file moves).
//
// The seal hash deliberately does NOT use this (internal/seal
// openForSeal refuses write and delete sharing while it hashes).
package fsopen

import "os"

// Open opens path for reading. Directories are opened with os.Open.
func Open(path string) (*os.File, error) {
	fi, err := os.Stat(path)
	if err != nil {
		return nil, err
	}
	if fi.IsDir() {
		return os.Open(path)
	}
	return openFile(path)
}
