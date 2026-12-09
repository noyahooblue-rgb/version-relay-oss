//go:build !windows

package jfrog

import (
	"fmt"
	"os"
	"syscall"
	"time"
)

// acquireFileLock takes an OS-level exclusive lock (flock) on the
// lock file, retrying until timeout. The lock is held by the open
// file description: it is released by the OS if the holder dies, so
// no stale-lock heuristic is needed (item ④: the
// settings lock must be an OS file lock, not a create-if-absent
// flag file). The lock file itself is never deleted — deleting it
// while a holder has it open would split the lock domain.
func acquireFileLock(path string, timeout time.Duration) (func(), error) {
	f, err := os.OpenFile(path, os.O_CREATE|os.O_RDWR, 0o644)
	if err != nil {
		return nil, fmt.Errorf("打开设置锁文件失败: %w", err)
	}
	deadline := time.Now().Add(timeout)
	for {
		err := syscall.Flock(int(f.Fd()), syscall.LOCK_EX|syscall.LOCK_NB)
		if err == nil {
			return func() {
				syscall.Flock(int(f.Fd()), syscall.LOCK_UN)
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
