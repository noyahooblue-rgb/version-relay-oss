//go:build windows

package upload

import (
	"errors"
	"syscall"
)

// isCrossDevice reports whether a rename failed only because src
// and dst live on different volumes (ERROR_NOT_SAME_DEVICE) — the
// one rename failure where a copy fallback is safe to attempt.
// Every other failure (sharing violation from a locked file,
// permission, ...) must abort the move with the source intact.
func isCrossDevice(err error) bool {
	return errors.Is(err, syscall.Errno(17)) // ERROR_NOT_SAME_DEVICE
}
