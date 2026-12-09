//go:build windows

package jfrog

import (
	"fmt"
	"os"
	"time"

	"golang.org/x/sys/windows"
)

// acquireFileLock takes an OS-level exclusive lock (LockFileEx) on
// the lock file, retrying with FAIL_IMMEDIATELY until timeout. The
// lock is released by the OS if the holder process dies, so no
// stale-lock heuristic is needed (item ④). The lock
// file itself is never deleted — deleting it while a holder has it
// open would split the lock domain.
func acquireFileLock(path string, timeout time.Duration) (func(), error) {
	f, err := os.OpenFile(path, os.O_CREATE|os.O_RDWR, 0o644)
	if err != nil {
		return nil, fmt.Errorf("打开设置锁文件失败: %w", err)
	}
	h := windows.Handle(f.Fd())
	ol := &windows.Overlapped{}
	deadline := time.Now().Add(timeout)
	for {
		err := windows.LockFileEx(h, windows.LOCKFILE_EXCLUSIVE_LOCK|windows.LOCKFILE_FAIL_IMMEDIATELY, 0, 1, 0, ol)
		if err == nil {
			return func() {
				windows.UnlockFileEx(h, 0, 1, 0, ol)
				f.Close()
			}, nil
		}
		if time.Now().After(deadline) {
			f.Close()
			return nil, fmt.Errorf("等待 JFrog 目标设置文件锁超时（%s）：另一个进程正在修改设置", timeout)
		}
		time.Sleep(50 * time.Millisecond)
	}
}
