//go:build !windows

package hashcache

import (
	"os"
	"syscall"
)

// fileIdentity returns the unix cache-key identity extras (§6.4): the
// inode number as file ID and the inode change time (ctime — the unix
// equivalent of NTFS ChangeTime: it moves on content AND metadata
// writes, so a content edit with a rolled-back mtime still changes the
// key via size/ctime unless both are forged too).
func fileIdentity(_ string, fi os.FileInfo) (uint64, int64) {
	if st, ok := fi.Sys().(*syscall.Stat_t); ok {
		return st.Ino, st.Ctim.Sec*1_000_000_000 + st.Ctim.Nsec
	}
	return 0, 0
}
