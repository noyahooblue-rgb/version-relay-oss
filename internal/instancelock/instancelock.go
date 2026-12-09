// Package instancelock gives one server process exclusive ownership
// of a data directory.
//
// Why it exists (0.8.6 pre-tag fix 2): jfrog.Open runs inside web.New
// and reconciles every non-terminal task record to "interrupted"
// ("Startup reconciliation" in internal/jfrog/tasks.go). That is
// correct for the one instance that owns the data directory, but a
// second instance started by mistake reaches that code BEFORE it
// fails on the listen port, and would mark the first instance's
// in-flight tasks interrupted. Taking this lock as the very first
// step of web.New means a losing instance exits having written
// nothing under the data directory except (at most) creating the
// empty lock file itself.
//
// The lock is an OS-level file lock on <dir>/server.lock, so it is
// released by the kernel when the holder dies, however it dies. There
// is no stale-lock state to clean up after a crash (which is why this
// is not a pidfile). The file's text content is the holder's pid and
// is informational only; the lock, not the content, is authoritative.
package instancelock

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
)

// FileName is the lock file created inside the data directory.
const FileName = "server.lock"

// ErrHeld is returned (wrapped) by Acquire when another live process
// already holds the lock. Test with errors.Is.
var ErrHeld = errors.New("数据目录已被另一个服务实例占用")

// errBusy is what the platform layer returns when the OS refuses the
// lock because someone else holds it.
var errBusy = errors.New("lock busy")

// Lock is a held instance lock. The zero value and nil are valid and
// Release on them is a no-op.
type Lock struct {
	mu   sync.Mutex
	f    *os.File
	path string
}

// Acquire takes the exclusive lock for dir without blocking. It
// creates dir if missing. It never truncates or rewrites the lock
// file unless it wins the lock, so a losing contender leaves the
// holder's pid text intact.
func Acquire(dir string) (*Lock, error) {
	if strings.TrimSpace(dir) == "" {
		return nil, errors.New("instancelock: 数据目录为空，无法取得实例锁")
	}
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return nil, fmt.Errorf("instancelock: 创建数据目录失败: %w", err)
	}
	path := filepath.Join(dir, FileName)
	f, err := lockFile(path)
	if err != nil {
		if errors.Is(err, errBusy) {
			return nil, fmt.Errorf("%w（%s，持有者 pid %s）：未对数据目录做任何写入，请先停止另一个实例",
				ErrHeld, path, holderPID(path))
		}
		return nil, fmt.Errorf("instancelock: 取得实例锁失败 (%s): %w", path, err)
	}
	// Best effort: record our pid for the next loser's message.
	// Failure here never fails the acquire, the lock is already ours.
	if err := f.Truncate(0); err == nil {
		_, _ = f.WriteAt([]byte(strconv.Itoa(os.Getpid())+"\n"), 0)
	}
	return &Lock{f: f, path: path}, nil
}

// Release drops the lock. It is idempotent and safe on nil. The lock
// file itself is left in place: deleting it would let a contender that
// already opened the old inode lock a file nobody else can see.
func (l *Lock) Release() error {
	if l == nil {
		return nil
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.f == nil {
		return nil
	}
	f := l.f
	l.f = nil
	unlockFile(f)
	return f.Close()
}

// Path returns the lock file path ("" for nil).
func (l *Lock) Path() string {
	if l == nil {
		return ""
	}
	return l.path
}

// holderPID reads the pid text for the error message, best effort.
func holderPID(path string) string {
	b, err := os.ReadFile(path)
	if err != nil {
		return "未知"
	}
	s := strings.TrimSpace(string(b))
	if s == "" {
		return "未知"
	}
	if _, err := strconv.Atoi(s); err != nil {
		return "未知"
	}
	return s
}
