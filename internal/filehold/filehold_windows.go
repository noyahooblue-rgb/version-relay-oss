// Package filehold makes a file unreadable for a while, for tests: on
// Windows by opening it without sharing, as other programs do.
package filehold

import "golang.org/x/sys/windows"

// Hold keeps everyone else from opening p until release is called.
func Hold(p string) (release func(), err error) {
	name, err := windows.UTF16PtrFromString(p)
	if err != nil {
		return nil, err
	}
	h, err := windows.CreateFile(name, windows.GENERIC_READ, 0, nil, windows.OPEN_EXISTING, windows.FILE_ATTRIBUTE_NORMAL, 0)
	if err != nil {
		return nil, err
	}
	return func() { _ = windows.CloseHandle(h) }, nil
}
