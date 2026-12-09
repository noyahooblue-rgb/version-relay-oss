//go:build windows

package seal

import "syscall"

// setReadOnly toggles FILE_ATTRIBUTE_READONLY (§6.3 auxiliary line:
// an anti-fumble marker an admin can clear by hand, not a boundary).
func setReadOnly(path string, ro bool) error {
	p, err := syscall.UTF16PtrFromString(path)
	if err != nil {
		return err
	}
	attrs, err := syscall.GetFileAttributes(p)
	if err != nil {
		return err
	}
	if ro {
		attrs |= syscall.FILE_ATTRIBUTE_READONLY
	} else {
		attrs &^= syscall.FILE_ATTRIBUTE_READONLY
	}
	return syscall.SetFileAttributes(p, attrs)
}
