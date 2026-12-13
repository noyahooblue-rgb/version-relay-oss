//go:build !windows

package upload

import (
	"errors"
	"syscall"
)

// isCrossDevice reports whether a rename failed only because src
// and dst live on different filesystems (EXDEV) — the one rename
// failure where a copy fallback is safe to attempt. Every other
// failure must abort the move with the source intact.
func isCrossDevice(err error) bool {
	return errors.Is(err, syscall.EXDEV)
}
