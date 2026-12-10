//go:build windows

package web

import (
	"syscall"
)

// handoffLinkInfo reports a path's hard-link count, volume serial and
// whether it is a reparse point (symlink, junction, mount point). The
// handle is opened without following reparse points.
func handoffLinkInfo(path string) (nlink uint64, volume uint64, reparse bool, err error) {
	p, err := syscall.UTF16PtrFromString(path)
	if err != nil {
		return 0, 0, false, err
	}
	h, err := syscall.CreateFile(p, 0,
		syscall.FILE_SHARE_READ|syscall.FILE_SHARE_WRITE|syscall.FILE_SHARE_DELETE,
		nil, syscall.OPEN_EXISTING,
		syscall.FILE_FLAG_BACKUP_SEMANTICS|syscall.FILE_FLAG_OPEN_REPARSE_POINT, 0)
	if err != nil {
		return 0, 0, false, err
	}
	defer syscall.CloseHandle(h)
	var info syscall.ByHandleFileInformation
	if err := syscall.GetFileInformationByHandle(h, &info); err != nil {
		return 0, 0, false, err
	}
	reparse = info.FileAttributes&syscall.FILE_ATTRIBUTE_REPARSE_POINT != 0
	return uint64(info.NumberOfLinks), uint64(info.VolumeSerialNumber), reparse, nil
}
