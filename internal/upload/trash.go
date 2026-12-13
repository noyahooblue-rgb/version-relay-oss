package upload

// Trash-area helpers shared by the upload overwrite backup (§4.3) and
// the version delete flow (§6.3): both park removed data under
// <data_dir>/trash/<YYYYMMDD-HHMMSS>-<tag>/<original relative path>
// and both are subject to the same retention cleanup.

import (
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"time"
)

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

// movePath moves src to dst failure-atomically: on ANY error the
// source tree is still complete in place (rc6 B2 extra acceptance,
// 2026-12-13: a version file held open without delete sharing must
// leave the version intact, not half-moved).
//
// Rename is tried first. Only a cross-volume rename failure falls
// back to copying: any other rename failure (locked file, sharing
// violation, permission) aborts with src untouched — the old
// copy-file-by-file fallback removed each source file as it went,
// so hitting a locked file midway had already deleted the earlier
// files from src, and the rollback then deleted their only copies.
// The cross-volume path copies the WHOLE tree before removing
// anything from src, and if the src removal still fails midway
// (locked file), the already-removed files are restored from the
// copies before the copies are dropped.
func movePath(src, dst string) error {
	if err := os.Rename(src, dst); err == nil {
		return nil
	} else if !isCrossDevice(err) {
		return err
	}
	fi, err := os.Stat(src)
	if err != nil {
		return err
	}
	if !fi.IsDir() {
		return moveFile(src, dst)
	}
	if err := copyTree(src, dst); err != nil {
		os.RemoveAll(dst)
		return err
	}
	if err := os.RemoveAll(src); err != nil {
		restoreMissing(src, dst)
		os.RemoveAll(dst)
		return err
	}
	return nil
}

// copyTree copies the directory tree src to dst without removing
// anything from src.
func copyTree(src, dst string) error {
	return filepath.WalkDir(src, func(path string, d fs.DirEntry, err error) error {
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
			return os.MkdirAll(target, info.Mode().Perm())
		}
		if !d.Type().IsRegular() {
			return fmt.Errorf("回收区移动遇到非普通文件 %s", path)
		}
		return copyFileContents(path, target)
	})
}

// restoreMissing copies back every file of dst that is missing
// under src (best effort; used to undo a partial src removal).
func restoreMissing(src, dst string) {
	_ = filepath.WalkDir(dst, func(path string, d fs.DirEntry, err error) error {
		if err != nil || d.IsDir() || !d.Type().IsRegular() {
			return nil
		}
		rel, err := filepath.Rel(dst, path)
		if err != nil {
			return nil
		}
		target := filepath.Join(src, rel)
		if _, err := os.Stat(target); err == nil {
			return nil // still in place
		}
		if err := os.MkdirAll(filepath.Dir(target), 0o755); err != nil {
			return nil
		}
		_ = copyFileContents(path, target)
		return nil
	})
}

// copyFileContents copies one regular file, refusing to overwrite.
func copyFileContents(src, dst string) error {
	in, err := os.Open(src)
	if err != nil {
		return err
	}
	defer in.Close()
	out, err := os.OpenFile(dst, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0o644)
	if err != nil {
		return err
	}
	if _, err := io.Copy(out, in); err != nil {
		out.Close()
		os.Remove(dst)
		return err
	}
	if err := out.Close(); err != nil {
		os.Remove(dst)
		return err
	}
	return nil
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
