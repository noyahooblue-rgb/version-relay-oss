//go:build !windows

package seal

import "os"

// setReadOnly toggles the write bits (unix form of the read-only
// attribute, §6.3 auxiliary line).
func setReadOnly(path string, ro bool) error {
	fi, err := os.Stat(path)
	if err != nil {
		return err
	}
	mode := fi.Mode().Perm()
	if ro {
		mode &^= 0o222
	} else {
		mode |= 0o200
	}
	return os.Chmod(path, mode)
}
