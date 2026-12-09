//go:build !windows

package atomicfile

import (
	"errors"
	"syscall"
)

// isTransientRenameError: unix renames within one filesystem do not
// hit Windows-style sharing locks; only an interrupted syscall is
// worth an immediate retry.
func isTransientRenameError(err error) bool {
	return errors.Is(err, syscall.EINTR)
}
