//go:build !windows

package web

import (
	"os"
	"syscall"
)

// handoffLinkInfo reports a path's (not followed) hard-link count,
// volume id and whether it is a reparse point (never on unix).
func handoffLinkInfo(path string) (nlink uint64, volume uint64, reparse bool, err error) {
	fi, err := os.Lstat(path)
	if err != nil {
		return 0, 0, false, err
	}
	st, ok := fi.Sys().(*syscall.Stat_t)
	if !ok {
		return 0, 0, false, os.ErrInvalid
	}
	return uint64(st.Nlink), uint64(st.Dev), false, nil
}
