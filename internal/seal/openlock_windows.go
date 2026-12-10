//go:build windows

package seal

import (
	"errors"
	"os"

	"golang.org/x/sys/windows"
)

// openForSeal opens a file for hashing without write or delete
// sharing (rc5 §11.2): while its hash runs, nobody can write to it or
// remove it. A file already open for writing elsewhere fails with a
// sharing violation, which refuses the seal like a change would.
func openForSeal(path string) (*os.File, error) {
	p, err := windows.UTF16PtrFromString(path)
	if err != nil {
		return nil, err
	}
	h, err := windows.CreateFile(p, windows.GENERIC_READ, windows.FILE_SHARE_READ, nil,
		windows.OPEN_EXISTING, windows.FILE_ATTRIBUTE_NORMAL|windows.FILE_FLAG_SEQUENTIAL_SCAN, 0)
	if err != nil {
		if errors.Is(err, windows.ERROR_SHARING_VIOLATION) {
			return nil, &os.PathError{Op: "open", Path: path, Err: errFileBusy}
		}
		return nil, &os.PathError{Op: "open", Path: path, Err: err}
	}
	return os.NewFile(uintptr(h), path), nil
}
