//go:build !windows

package upload

import "syscall"

// FreeSpace returns the bytes available to unprivileged users on the
// volume holding path.
func FreeSpace(path string) (uint64, error) {
	var st syscall.Statfs_t
	if err := syscall.Statfs(path, &st); err != nil {
		return 0, err
	}
	return st.Bavail * uint64(st.Bsize), nil
}
