// Package fsopen opens storage files for reading without blocking
// their deletion (redesign v2 D6).
//
// On Windows os.Open shares a file for read and write but NOT for
// delete, so while anyone downloads a file, moving it — or its version
// folder — into the trash fails with "文件被占用". Read opens of
// storage content go through Open, which on Windows also grants
// FILE_SHARE_DELETE: a delete (a rename into the trash) can proceed
// while a download is running, and the download keeps reading the same
// bytes from the moved file. On other systems Open is os.Open (POSIX
// never blocks a rename on an open file).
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
