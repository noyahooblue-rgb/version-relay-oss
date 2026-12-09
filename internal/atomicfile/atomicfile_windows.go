//go:build windows

package atomicfile

import (
	"errors"
	"syscall"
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
