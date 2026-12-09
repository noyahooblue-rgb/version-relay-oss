//go:build windows

package instancelock

import (
	"errors"
	"os"
	"syscall"
)

// lockFile uses sharing mode as the mutex: the holder opens the file
// for read+write while allowing only other READERS. A second opener
// asking for write access therefore fails with ERROR_SHARING_VIOLATION
// (32) while the first is alive, and the OS closes the handle when the
// process dies. OPEN_ALWAYS never truncates, so a loser cannot damage
// the holder's pid text. Readers (the loser reading the pid for its
// message) still get through because the holder allows FILE_SHARE_READ.
func lockFile(path string) (*os.File, error) {
	p, err := syscall.UTF16PtrFromString(path)
	if err != nil {
		return nil, err
	}
	h, err := syscall.CreateFile(p,
		syscall.GENERIC_READ|syscall.GENERIC_WRITE,
		syscall.FILE_SHARE_READ,
		nil,
		syscall.OPEN_ALWAYS,
		syscall.FILE_ATTRIBUTE_NORMAL,
		0)
	if err != nil {
		var en syscall.Errno
		if errors.As(err, &en) && (en == 32 || en == 33) { // SHARING / LOCK VIOLATION
			return nil, errBusy
		}
		return nil, err
	}
	return os.NewFile(uintptr(h), path), nil
}

// unlockFile is a no-op: closing the handle releases the share mode.
func unlockFile(f *os.File) {}
