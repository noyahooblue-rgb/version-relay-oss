package web

// Redesign v2 D2/D3: the file sharing area gets its own trash.
//
// Before: a share delete was os.RemoveAll (no trash, no undo) and a
// same-name upload silently replaced the old file. Now:
//
//   - a delete MOVES the file or folder into <share root>/.vr-trash/
//     <session>/<rel>. The trash lives inside the share root, so the
//     move is one rename on the same volume: it either happens whole
//     or not at all;
//   - a same-name upload is refused unless the uploader chose
//     「替换」(overwrite=1); the replaced file goes to the same trash
//     first, so it can be restored;
//   - every trash item is recorded in an index (data_dir/
//     share-trash.json). Retention removes ONLY indexed, expired items;
//     a session directory that is not in the index is never removed
//     automatically (nothing can disappear because bookkeeping failed);
//   - names starting with ".vr-" are reserved (cleanShareRel), so no
//     request can reach the trash through the ordinary share routes.
//
// All mutations run under shareWriteMu, like every other share write.

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"time"

	"version-relay/internal/atomicfile"
	"version-relay/internal/upload"
	"version-relay/internal/users"
)

// shareReservedPrefix marks names the service owns inside the share
// root (staging files, the trash). cleanShareRel refuses them.
const shareReservedPrefix = ".vr-"

const shareTrashDirName = ".vr-trash"

// Kinds of share trash items.
const (
	shareTrashDeleted  = "delete"
	shareTrashReplaced = "replace"
)

type shareTrashItem struct {
	Session string         `json:"session"`
	Rel     string         `json:"rel"`
	Kind    string         `json:"kind"`
	IsDir   bool           `json:"is_dir"`
	Size    int64          `json:"size"`
	Op      users.Operator `json:"op"`
	At      time.Time      `json:"at"`
}

type shareTrashIndex struct {
	Items []shareTrashItem `json:"items"`
}

func (s *Server) shareTrashDir() string { return filepath.Join(s.shareRoot, shareTrashDirName) }

func (s *Server) shareTrashIndexPath() string {
	return filepath.Join(s.cfg.Storage.DataDir, "share-trash.json")
}

// loadShareTrash reads the index; a missing file is an empty index.
func (s *Server) loadShareTrash() (shareTrashIndex, error) {
	var idx shareTrashIndex
	raw, err := os.ReadFile(s.shareTrashIndexPath())
	if errors.Is(err, os.ErrNotExist) {
		return idx, nil
	}
	if err != nil {
		return idx, err
	}
	if err := json.Unmarshal(raw, &idx); err != nil {
		return idx, fmt.Errorf("共享区回收记录损坏: %w", err)
	}
	return idx, nil
}

// saveShareTrash writes the index atomically (tmp + replace).
func (s *Server) saveShareTrash(idx shareTrashIndex) error {
	if err := os.MkdirAll(filepath.Dir(s.shareTrashIndexPath()), 0o755); err != nil {
		return err
	}
	raw, err := json.MarshalIndent(idx, "", " ")
	if err != nil {
		return err
	}
	tmp := s.shareTrashIndexPath() + ".tmp"
	if err := os.WriteFile(tmp, raw, 0o600); err != nil {
		return err
	}
	return atomicfile.Replace(tmp, s.shareTrashIndexPath())
}

// shareMoveToTrash moves abs (the share item at rel) into a fresh trash
// session and records it. The caller holds shareWriteMu. If the index
// cannot be written the item is moved back, so it never ends up in the
// trash without a record (and never removed by retention).
func (s *Server) shareMoveToTrash(abs, rel, kind string, op users.Operator) (shareTrashItem, error) {
	fi, err := os.Lstat(abs)
	if err != nil {
		return shareTrashItem{}, err
	}
	size := fi.Size()
	if fi.IsDir() {
		size, _ = dirSize(abs)
	}
	idx, err := s.loadShareTrash()
	if err != nil {
		return shareTrashItem{}, err
	}
	sess, err := upload.NewTrashSession(s.shareTrashDir(), kind)
	if err != nil {
		return shareTrashItem{}, err
	}
	dst, err := upload.MoveIntoTrashSession(s.shareTrashDir(), sess, abs, rel)
	if err != nil {
		// Review P2-2: MoveIntoTrashSession created the nested parent
		// folders first; remove them, but only while they are empty.
		removeEmptyDirs(filepath.Join(s.shareTrashDir(), sess))
		return shareTrashItem{}, err
	}
	item := shareTrashItem{Session: sess, Rel: rel, Kind: kind, IsDir: fi.IsDir(), Size: size, Op: op, At: time.Now()}
	idx.Items = append(idx.Items, item)
	if err := s.saveShareTrash(idx); err != nil {
		if rerr := os.Rename(dst, abs); rerr != nil {
			return shareTrashItem{}, fmt.Errorf("写回收记录失败（%v），且未能移回原位（%v）；文件在共享区回收区 %s 中，不会被自动清除", err, rerr, sess)
		}
		removeEmptyDirs(filepath.Join(s.shareTrashDir(), sess))
		return shareTrashItem{}, fmt.Errorf("写回收记录失败，已移回原位，未做任何删除: %w", err)
	}
	return item, nil
}

// shareUndoTrash puts a just-trashed item back at abs and drops its
// record (review P1-1: a replacement whose final rename failed must
// not leave the old file only in the trash). The caller holds
// shareWriteMu.
func (s *Server) shareUndoTrash(item shareTrashItem, abs string) error {
	src := filepath.Join(s.shareTrashDir(), item.Session, filepath.FromSlash(item.Rel))
	if err := os.Rename(src, abs); err != nil {
		return err
	}
	removeEmptyDirs(filepath.Join(s.shareTrashDir(), item.Session))
	idx, err := s.loadShareTrash()
	if err != nil {
		return nil // file is back; a stale record only lists a missing item
	}
	keep := idx.Items[:0]
	for _, it := range idx.Items {
		if it.Session != item.Session {
			keep = append(keep, it)
		}
	}
	idx.Items = keep
	_ = s.saveShareTrash(idx)
	return nil
}

// removeEmptyDirs removes dir and its sub-folders bottom-up, but only
// folders that are empty: a file anywhere keeps its whole chain.
func removeEmptyDirs(dir string) {
	entries, err := os.ReadDir(dir)
	if err != nil {
		return
	}
	for _, e := range entries {
		if e.IsDir() && e.Type()&os.ModeSymlink == 0 {
			removeEmptyDirs(filepath.Join(dir, e.Name()))
		}
	}
	_ = os.Remove(dir) // fails (and keeps it) while anything is left
}

// removeAllWritable is os.RemoveAll that first clears the read-only
// bit (review P2-1: on Windows a read-only file inside the tree makes
// RemoveAll fail with "Access is denied").
func removeAllWritable(path string) error {
	_ = filepath.WalkDir(path, func(p string, d os.DirEntry, err error) error {
		if err != nil || d.Type()&os.ModeSymlink != 0 {
			return nil
		}
		if fi, ierr := d.Info(); ierr == nil && fi.Mode().Perm()&0o200 == 0 {
			_ = os.Chmod(p, fi.Mode().Perm()|0o200)
		}
		return nil
	})
	return os.RemoveAll(path)
}

// purgeShareTrash removes indexed items older than the retention
// window. Unindexed session folders are never touched.
func (s *Server) purgeShareTrash(now time.Time) int {
	days := s.cfg.Storage.TrashRetentionDays
	if days < 0 {
		return 0
	}
	cutoff := now.Add(-time.Duration(days) * 24 * time.Hour)
	s.shareWriteMu.Lock()
	defer s.shareWriteMu.Unlock()
	idx, err := s.loadShareTrash()
	if err != nil {
		return 0
	}
	keep := idx.Items[:0]
	n := 0
	for _, it := range idx.Items {
		if it.At.Before(cutoff) && isSafeTrashSession(it.Session) {
			if removeAllWritable(filepath.Join(s.shareTrashDir(), it.Session)) == nil {
				n++
				continue
			}
		}
		keep = append(keep, it)
	}
	if n == 0 {
		return 0
	}
	idx.Items = keep
	if err := s.saveShareTrash(idx); err != nil {
		return 0
	}
	return n
}

// isSafeTrashSession accepts only a plain session folder name.
func isSafeTrashSession(name string) bool {
	// Trailing space / dot are refused explicitly so Linux and Windows
	// judge a name the same way (review P2-4).
	return name != "" && name != "." && name != ".." && !strings.ContainsAny(name, `/\:`) &&
		!strings.HasSuffix(name, " ") && !strings.HasSuffix(name, ".") && filepath.IsLocal(name)
}

// handleShareTrashList serves POST /api/share/trash/list: the share
// trash, newest first.
func (s *Server) handleShareTrashList(w http.ResponseWriter, r *http.Request) {
	if _, ok := s.guardWrite(w, r); !ok {
		return
	}
	s.shareWriteMu.Lock()
	idx, err := s.loadShareTrash()
	s.shareWriteMu.Unlock()
	if err != nil {
		writeJSONError(w, http.StatusInternalServerError, s.sanitizePublic(err.Error()))
		return
	}
	items := append([]shareTrashItem(nil), idx.Items...)
	sort.Slice(items, func(i, j int) bool { return items[i].At.After(items[j].At) })
	type row struct {
		shareTrashItem
		Operator  string `json:"operator"`
		ExpiresAt string `json:"expires_at"`
	}
	out := make([]row, 0, len(items))
	for _, it := range items {
		out = append(out, row{
			shareTrashItem: it,
			Operator:       it.Op.Display(),
			ExpiresAt:      it.At.Add(time.Duration(s.cfg.Storage.TrashRetentionDays) * 24 * time.Hour).Format("2006-01-02 15:04"),
		})
	}
	writeJSON(w, http.StatusOK, map[string]any{"items": out, "retention_days": s.cfg.Storage.TrashRetentionDays})
}

// handleShareTrashRestore serves POST /api/share/trash/restore
// {session}: the item goes back to its original path. Refused when
// something now occupies that path or the quota would be exceeded.
func (s *Server) handleShareTrashRestore(w http.ResponseWriter, r *http.Request) {
	ac, ok := s.guardWrite(w, r)
	if !ok {
		return
	}
	var req struct {
		Session string `json:"session"`
	}
	if err := json.NewDecoder(io.LimitReader(r.Body, 64<<10)).Decode(&req); err != nil || !isSafeTrashSession(req.Session) {
		writeJSONError(w, http.StatusBadRequest, "请求不合法")
		return
	}
	s.shareWriteMu.Lock()
	defer s.shareWriteMu.Unlock()
	idx, err := s.loadShareTrash()
	if err != nil {
		writeJSONError(w, http.StatusInternalServerError, s.sanitizePublic(err.Error()))
		return
	}
	pos := -1
	for i, it := range idx.Items {
		if it.Session == req.Session {
			pos = i
		}
	}
	if pos < 0 {
		writeJSONError(w, http.StatusNotFound, "回收项不存在或已过期清除")
		return
	}
	it := idx.Items[pos]
	abs, ok := s.resolveSharePath(it.Rel)
	if !ok {
		writeJSONError(w, http.StatusBadRequest, "原位置不合法")
		return
	}
	if _, err := os.Lstat(abs); err == nil {
		writeCodedError(w, http.StatusConflict, "exists", "原位置已有同名的「"+filepath.Base(abs)+"」，请先处理后再恢复", "")
		return
	}
	if avail := s.shareQuota() - s.shareUsedBytes(); it.Size > avail {
		writeJSONError(w, http.StatusRequestEntityTooLarge, fmt.Sprintf("恢复后会超出共享区配额（剩余 %s）", humanSize(max(avail, 0))))
		return
	}
	src := filepath.Join(s.shareTrashDir(), it.Session, filepath.FromSlash(it.Rel))
	if err := os.MkdirAll(filepath.Dir(abs), 0o755); err != nil {
		writeJSONError(w, http.StatusInternalServerError, s.sanitizePublic(err.Error()))
		return
	}
	if err := os.Rename(src, abs); err != nil {
		writeJSONError(w, http.StatusInternalServerError, "恢复失败，回收项保持不变: "+s.sanitizePublic(err.Error()))
		return
	}
	idx.Items = append(idx.Items[:pos], idx.Items[pos+1:]...)
	if err := s.saveShareTrash(idx); err != nil {
		// The file is back; a stale record only lists an item that
		// restore then reports as missing. Never move it again.
		s.auditOp(ac.User, clientIP(r), "共享区恢复", it.Rel, "已恢复，但回收记录更新失败: "+err.Error())
	}
	removeEmptyDirs(filepath.Join(s.shareTrashDir(), it.Session))
	newUsed := s.refreshShareUsed()
	s.auditOp(ac.User, clientIP(r), "共享区恢复", it.Rel, "操作人 "+ac.Operator(clientIP(r)).Display())
	writeJSON(w, http.StatusOK, map[string]any{"ok": true, "rel": it.Rel, "used_bytes": newUsed, "quota_bytes": s.shareQuota()})
}
