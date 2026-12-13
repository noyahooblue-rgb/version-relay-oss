//go:build windows

package upload

import "syscall"

// errCrossDevice is ERROR_NOT_SAME_DEVICE (17): a rename to another
// volume.
var errCrossDevice error = syscall.Errno(17)
