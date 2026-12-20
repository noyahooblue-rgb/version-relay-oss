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
	old := fi.Mode().Perm()
	mode := old
	if ro {
		mode &^= 0o222
	} else {
		mode |= 0o200
	}
	if mode == old {
		// Already in the wanted state: chmod would still bump ctime, which changes the
		// file identity the hash cache keys on and appends a duplicate record.
		return nil
	}
	return os.Chmod(path, mode)
}
