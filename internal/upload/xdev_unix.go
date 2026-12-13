//go:build !windows

package upload

import "syscall"

// errCrossDevice is the rename error for a move to another volume.
var errCrossDevice error = syscall.EXDEV
