//go:build windows

package hashcache

import (
	"os"
	"syscall"
	"unsafe"
)

// fileBasicInfo mirrors FILE_BASIC_INFO, the info class returned by
// GetFileInformationByHandleEx for FileBasicInfo (0). It is the only
// by-handle info class that carries the NTFS ChangeTime — the classic
// GetFileInformationByHandle (ByHandleFileInformation) does NOT
// expose it, which is why the first Windows implementation degraded
// the change stamp to LastWriteTime and a same-size edit with a
// rolled-back mtime produced an identical cache key (Windows CI run
// 45382354960, TestCacheHitMissAndInvalidation). ChangeTime moves on
// content AND metadata writes (including the SetFileTime call that
// rolls mtime back), so with it in the key the Windows cache has the
// same invalidation strength as the unix ctime key.
type fileBasicInfo struct {
	CreationTime   int64 // FILETIME: 100 ns ticks since 1601-01-01 UTC
	LastAccessTime int64
	LastWriteTime  int64
	ChangeTime     int64
	FileAttributes uint32
	_              uint32
}

const fileBasicInfoClass = 0 // FileBasicInfo

var procGetFileInformationByHandleEx = syscall.NewLazyDLL("kernel32.dll").
	NewProc("GetFileInformationByHandleEx")

// filetimeToUnixNanos converts a FILETIME to Unix-epoch nanoseconds
// (the same epoch the unix side keys on via ctime).
func filetimeToUnixNanos(ft int64) int64 {
	return (ft - 116444736000000000) * 100
}

// changeTimeNanos returns the file's NTFS ChangeTime in Unix
// nanoseconds, or 0 when the call fails or the filesystem does not
// maintain one.
func changeTimeNanos(h syscall.Handle) int64 {
	var basic fileBasicInfo
	r1, _, _ := procGetFileInformationByHandleEx.Call(
		uintptr(h),
		uintptr(fileBasicInfoClass),
		uintptr(unsafe.Pointer(&basic)),
		uintptr(unsafe.Sizeof(basic)),
	)
	if r1 == 0 || basic.ChangeTime == 0 {
		return 0
	}
	return filetimeToUnixNanos(basic.ChangeTime)
}

// fileIdentity returns the Windows cache-key identity extras (§6.4):
// the NTFS file ID (volume-local, stable across renames) and the
// change stamp — the real NTFS ChangeTime via
// GetFileInformationByHandleEx(FileBasicInfo). Only when ChangeTime
// is unobtainable (non-NTFS filesystem, API failure) does the stamp
// fall back to the last write time, i.e. the pre-fix degraded key;
// the seal/verify full-recompute paths (§6.5) remain the integrity
// anchor regardless of cache-key strength.
func fileIdentity(path string, fi os.FileInfo) (uint64, int64) {
	f, err := os.Open(path)
	if err != nil {
		return 0, 0
	}
	defer f.Close()
	id, change, _ := handleIdentity(f, fi)
	return id, change
}

// handleIdentity reads the file ID and change stamp from an open
// handle; ok reports a real ChangeTime (rc5 §11.2).
func handleIdentity(f *os.File, _ os.FileInfo) (uint64, int64, bool) {
	h := syscall.Handle(f.Fd())
	var info syscall.ByHandleFileInformation
	if err := syscall.GetFileInformationByHandle(h, &info); err != nil {
		return 0, 0, false
	}
	id := uint64(info.FileIndexHigh)<<32 | uint64(info.FileIndexLow)
	if change := changeTimeNanos(h); change != 0 {
		return id, change, true
	}
	return id, info.LastWriteTime.Nanoseconds(), false
}
