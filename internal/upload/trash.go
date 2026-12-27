package upload

// Trash-area helpers shared by the upload overwrite backup (§4.3) and
// the version delete flow (§6.3): both park removed data under
// <data_dir>/trash/<YYYYMMDD-HHMMSS>-<tag>/<original relative path>
// and both are subject to the same retention cleanup.

import (
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"time"

	"version-relay/internal/atomicfile"
)

// ErrMoveRollbackFailed indicates a cross-volume move failed AND some
// already-moved files could not be moved back (they stay in the trash session).
var ErrMoveRollbackFailed = errors.New("跨盘移动失败且部分文件未能移回原位")

// MoveToTrash moves the file or directory at abs into the trash area,
// preserving its storage-relative path under a timestamped session
// folder, and returns the trash-side path. Rename is tried first; a
// cross-volume move falls back to copy + remove (the trash area may
// live on a different drive than the storage root).
//
// The session folder is claimed exclusively (os.Mkdir) and is
// therefore unique PER CALL: the timestamp has one-second
// resolution, so two deletions landing in the same second — a
// multi-batch delete loop, or two quick deletions in a row — would
// otherwise share one "<ts>-<tag>" folder. The trash index maps a
// session to exactly ONE original path and restore removes the
// session folder once its item is back, so a shared folder would
// strand the second item invisibly and then delete it un-restored
// (M5 incremental confirmation, C6 follow-up). On collision a
// numeric suffix is appended ("<ts>-<tag>-2", "-3", …); the name
// still starts with the 15-char timestamp every consumer parses.
func MoveToTrash(trashDir, abs, rel, tag string) (string, error) {
	session, err := NewTrashSession(trashDir, tag)
	if err != nil {
		return "", err
	}
	return MoveIntoTrashSession(trashDir, session, abs, rel)
}

// NewTrashSession claims a fresh, unique session folder (see
// MoveToTrash). rc5 §2.2(1): split out so a caller can register the
// session for its pre-delete capture before the move.
func NewTrashSession(trashDir, tag string) (string, error) {
	if err := os.MkdirAll(trashDir, 0o755); err != nil {
		return "", fmt.Errorf("创建回收区目录失败: %w", err)
	}
	base := time.Now().Format("20060102-150405") + "-" + tag
	session := base
	for n := 2; ; n++ {
		err := os.Mkdir(filepath.Join(trashDir, session), 0o755)
		if err == nil {
			return session, nil
		}
		if !os.IsExist(err) {
			return "", fmt.Errorf("创建回收区目录失败: %w", err)
		}
		session = fmt.Sprintf("%s-%d", base, n)
	}
}

// MoveIntoTrashSession moves abs to <trash>/<session>/<rel>.
func MoveIntoTrashSession(trashDir, session, abs, rel string) (string, error) {
	dst := filepath.Join(trashDir, session, filepath.FromSlash(rel))
	if err := os.MkdirAll(filepath.Dir(dst), 0o755); err != nil {
		return "", fmt.Errorf("创建回收区目录失败: %w", err)
	}
	if err := movePath(abs, dst); err != nil {
		return "", err
	}
	return dst, nil
}

// renameFn / moveFileFn are seams for fault-injection tests.
var (
	renameFn        = os.Rename
	renameDurableFn = atomicfile.RenameDurable
	moveFileFn      = moveFile
)

// movePath moves src to dst without ever losing a file:
//   - same volume: one rename of the whole file or directory. If it
//     fails (a file held open, no permission) nothing is touched and
//     the caller is told to try again later;
//   - another volume (the rename says so): files are copied one by one
//     (moveFile). If one fails, every file already moved is moved back
//     to where it was; nothing is deleted. Only after all files are
//     across is the emptied source tree removed.
func movePath(src, dst string) error {
	err := renameFn(src, dst)
	if err == nil {
		return nil
	}
	if !errors.Is(err, errCrossDevice) {
		if _, serr := os.Lstat(src); os.IsNotExist(serr) {
			return fmt.Errorf("要移动的内容已不存在: %w", err)
		}
		return fmt.Errorf("文件被占用或无权限，未做任何移动，请稍后再试: %w", err)
	}
	fi, serr := os.Stat(src)
	if serr != nil {
		return serr
	}
	if !fi.IsDir() {
		return moveFileFn(src, dst)
	}
	type pair struct{ from, to string }
	var moved []pair
	var made []string // directories created under dst, outermost first
	werr := filepath.WalkDir(src, func(path string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		rel, err := filepath.Rel(src, path)
		if err != nil {
			return err
		}
		target := filepath.Join(dst, rel)
		if d.IsDir() {
			info, err := d.Info()
			if err != nil {
				return err
			}
			if _, err := os.Stat(target); os.IsNotExist(err) {
				if err := os.MkdirAll(target, info.Mode().Perm()); err != nil {
					return err
				}
				made = append(made, target)
			}
			return nil
		}
		if !d.Type().IsRegular() {
			return fmt.Errorf("回收区移动遇到非普通文件 %s", path)
		}
		if err := moveFileFn(path, target); err != nil {
			return err
		}
		moved = append(moved, pair{path, target})
		return nil
	})
	if werr == nil {
		return os.RemoveAll(src) // only empty directories are left there
	}
	// Roll back: every moved file goes home; nothing is deleted.
	var stuck []string
	for i := len(moved) - 1; i >= 0; i-- {
		p := moved[i]
		if err := os.MkdirAll(filepath.Dir(p.from), 0o755); err == nil {
			if err = moveFileFn(p.to, p.from); err == nil {
				continue
			}
		}
		stuck = append(stuck, p.to)
	}
	if len(stuck) == 0 {
		for i := len(made) - 1; i >= 0; i-- {
			_ = os.Remove(made[i]) // empty now; a non-empty one stays
		}
		return fmt.Errorf("跨盘移动失败，已移动的文件已全部移回原位: %w", werr)
	}
	return fmt.Errorf("%w，%d 个文件仍保留在回收区（未删除），请人工核对: %v", ErrMoveRollbackFailed, len(stuck), werr)
}

// CleanupTrash physically removes trash session folders whose
// timestamped name is older than the retention window (§6.3: deleted
// versions rest in trash for N days, then the cleanup task removes
// them for real). Entries whose names do not parse are left alone.
// Returns how many session folders were removed.
func CleanupTrash(trashDir string, retentionDays int, now time.Time) int {
	return len(CleanupTrashSessions(trashDir, retentionDays, now))
}

// CleanupTrashSessions is CleanupTrash returning the removed
// session NAMES: the web layer must reconcile its per-session
// metadata (file-meta, trash index, space archive) for every
// physically removed session — the count-only form let the
// retention path skip that reconciliation, leaving metadata
// entries for sessions that no longer exist (0.8.2 backend
// walkthrough condition C-4; the manual empty/restore paths
// always reconciled).
func CleanupTrashSessions(trashDir string, retentionDays int, now time.Time) []string {
	return CleanupTrashSessionsSkip(trashDir, retentionDays, now, nil)
}

// CleanupTrashSessionsSkip is CleanupTrashSessions leaving alone every
// expired session skip reports busy (rc5 §2.2(1): a pre-delete capture
// still reads it).
func CleanupTrashSessionsSkip(trashDir string, retentionDays int, now time.Time, skip func(string) bool) []string {
	if retentionDays < 0 {
		return nil
	}
	entries, err := os.ReadDir(trashDir)
	if err != nil {
		return nil
	}
	cutoff := now.Add(-time.Duration(retentionDays) * 24 * time.Hour)
	var removed []string
	for _, e := range entries {
		if !e.IsDir() {
			continue
		}
		name := e.Name()
		if len(name) < 15 {
			continue
		}
		ts, err := time.ParseInLocation("20060102-150405", name[:15], now.Location())
		if err != nil || !strings.HasPrefix(name[15:], "-") {
			continue
		}
		if ts.Before(cutoff) {
			if skip != nil && skip(name) {
				continue
			}
			if os.RemoveAll(filepath.Join(trashDir, name)) == nil {
				removed = append(removed, name)
			}
		}
	}
	return removed
}
