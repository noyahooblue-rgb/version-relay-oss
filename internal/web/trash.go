// Trash-area endpoints (plan-0.8.0 §14.2/§14.4): list, restore and
// empty. Restore is open to both roles (§13.5.1); emptying is
// sysadmin-only. Restores pass the storage-quota check (§14.2: a
// restore counts toward usage again) and refuse when a same-named
// batch/layer/folder already exists at the destination (§14.4).
// Restored batches and layers come back with all their type layers
// UNSEALED — their seal records were voided at deletion time and
// only the read-only history survives.
package web

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"net/http"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"time"

	"version-relay/internal/atomicfile"
	"version-relay/internal/ioprio"
	"version-relay/internal/jfrog"
	"version-relay/internal/seal"
	"version-relay/internal/space"
	"version-relay/internal/store"
	"version-relay/internal/upload"
	"version-relay/internal/users"
)

// trashItem is one deletion session's content: the session folder
// holds exactly one original path tree.
type trashItem struct {
	Session   string `json:"session"`
	Rel       string `json:"rel"`
	Kind      string `json:"kind"` // batch | layer | version | folder | file
	Size      int64  `json:"size"`
	IsDir     bool   `json:"is_dir"`
	DeletedAt string `json:"deleted_at"`
	DeletedBy string `json:"deleted_by,omitempty"`
	// Note carries the replacement marker for files that entered
	// the trash by being overwritten (M5, R4):
	// 「由 <姓名> 替换」. Plain deletions leave it empty.
	Note string `json:"note,omitempty"`
	abs  string // filesystem path of the item root (not served)
}

// findTrashItem locates one session's item root. The trash index
// (written at deletion time) is authoritative; the structural
// single-child descent is only a fallback for items trashed
// before the index existed.
//
// Residue guard (M5 post-review C6): a session whose index
// record is gone, which no archive entry claims, and whose tree
// holds no regular file at all is not a deleted item — it is the
// empty path scaffolding an older restore left behind when it
// moved the item out but never cleaned the session folder. Such
// a session is neither listed nor restorable (restoring it would
// recreate an empty directory at the original path); the
// retention cleanup and 清空回收区 still remove it physically,
// since both work on session folders directly. An indexed item
// is never affected by the guard: a legitimately deleted EMPTY
// folder has an index record and stays listed and restorable.
func (s *Server) findTrashItem(session string) (trashItem, bool) {
	base := filepath.Join(s.trashDir, session)
	st, err := os.Stat(base)
	if err != nil || !st.IsDir() {
		return trashItem{}, false
	}
	cur := base
	var rel string
	indexed := false
	if irel, ok := s.trashIdx.lookup(session); ok {
		indexed = true
		rel = irel
		cur = filepath.Join(base, filepath.FromSlash(irel))
		if _, serr := os.Stat(cur); serr != nil {
			return trashItem{}, false
		}
	} else {
		for {
			des, derr := os.ReadDir(cur)
			if derr != nil || len(des) != 1 {
				break
			}
			cur = filepath.Join(cur, des[0].Name())
			if !des[0].IsDir() {
				break
			}
		}
		r, rerr := filepath.Rel(base, cur)
		if rerr != nil || r == "." {
			return trashItem{}, false
		}
		rel = filepath.ToSlash(r)
	}
	it := trashItem{Session: session, Rel: rel, abs: cur}
	if note, ok := s.trashIdx.note(session); ok {
		it.Note = note
	}
	if st, err := os.Stat(cur); err == nil {
		it.IsDir = st.IsDir()
		if st.IsDir() {
			it.Size, _ = dirSize(cur)
		} else {
			it.Size = st.Size()
		}
	}
	// Deleted-at from the session folder's timestamp prefix
	// (upload.MoveToTrash: "20060102-150405-<tag>").
	if len(session) >= 15 {
		if t, perr := time.ParseInLocation("20060102-150405", session[:15], time.Local); perr == nil {
			it.DeletedAt = t.Format("2006-01-02 15:04") // #15: no seconds (rendered raw in the trash list)
		}
	}
	// Kind: the archive registry knows batches/layers exactly;
	// everything else is classified by depth.
	it.Kind = "folder"
	if !it.IsDir {
		it.Kind = "file"
	}
	archived := false
	for _, a := range s.space.Archives() {
		if a.TrashSession == session {
			it.Kind = a.Kind
			it.DeletedBy = a.DeletedBy.Display()
			archived = true
			break
		}
	}
	if it.DeletedBy == "" {
		// Deletion paths that write no space archive (browse-page
		// fs/delete, version-folder delete, upload replacement)
		// record the deleter in the trash index instead — the
		// same frozen users.Operator, rendered the same way
		// (§13.9 position 8; 0.8.2 defect fix).
		if op, ok := s.trashIdx.deleter(session); ok {
			it.DeletedBy = op.Display()
		}
	}
	if !indexed && !archived && it.IsDir && !subtreeHasRegularFile(cur) {
		// Restore scaffolding residue — see the header note.
		return trashItem{}, false
	}
	if it.Kind == "folder" {
		switch len(strings.Split(rel, "/")) {
		case 2:
			it.Kind = "batch"
		case 3:
			it.Kind = "layer"
		case 4:
			it.Kind = "version"
		}
	}
	return it, true
}

// handleTrashList lists the trash sessions (newest first).
func (s *Server) handleTrashList(w http.ResponseWriter, r *http.Request) {
	if _, ok := s.guardWrite(w, r); !ok {
		return
	}
	des, _ := os.ReadDir(s.trashDir)
	items := []trashItem{}
	for _, de := range des {
		if !de.IsDir() {
			continue
		}
		if it, ok := s.findTrashItem(de.Name()); ok {
			items = append(items, it)
		}
	}
	// Session names start with a timestamp: descending = newest first.
	for i, j := 0, len(items)-1; i < j; i, j = i+1, j-1 {
		items[i], items[j] = items[j], items[i]
	}
	writeJSON(w, http.StatusOK, map[string]any{"items": items})
}

type trashSessionReq struct {
	Session string `json:"session"`
}

// handleTrashRestore moves one trash item back to its original
// path, quota-checked (§14.2) and disk-watermark-checked (§14.3,
// R5), refusing a same-named destination (§14.4).
func (s *Server) handleTrashRestore(w http.ResponseWriter, r *http.Request) {
	ac, ok := s.guardWrite(w, r)
	if !ok {
		return
	}
	// Overall design v1.5: entries that make version content
	// change or disappear are system-admin only.
	if !s.requireAdmin(w, r, ac) {
		return
	}
	var req trashSessionReq
	if err := json.NewDecoder(io.LimitReader(r.Body, 1<<20)).Decode(&req); err != nil {
		writeJSONError(w, http.StatusBadRequest, "请求体不是合法 JSON")
		return
	}
	// The session name comes from the server's own trash listing;
	// refuse anything path-like.
	if req.Session == "" || strings.ContainsAny(req.Session, "/\\") {
		writeJSONError(w, http.StatusBadRequest, "回收项不合法")
		return
	}
	it, ok := s.findTrashItem(req.Session)
	if !ok {
		writeJSONError(w, http.StatusNotFound, "回收项不存在")
		return
	}
	ip := clientIP(r)
	if _, err := store.SplitRel(it.Rel); err != nil {
		writeJSONError(w, http.StatusBadRequest, "原路径不合法")
		return
	}
	// 0.9.1: a restore writes into its type layer, so it takes the same
	// op lock as seal, unseal and delete; everything below is judged
	// under it.
	scope := it.Rel
	if layer, ok := seal.GoverningLayer(it.Rel); ok {
		scope = layer
	}
	releaseOp, ok := s.beginLayerOp(w, scope, "回收区恢复")
	if !ok {
		return
	}
	defer releaseOp()
	if it, ok = s.findTrashItem(req.Session); !ok {
		writeJSONError(w, http.StatusNotFound, "回收项不存在")
		return
	}
	dstAbs, _, _, err := s.resolveRel(it.Rel)
	if err != nil {
		// The parent chain may be gone (e.g. the project was
		// deleted too): resolve against the root manually.
		dstAbs = filepath.Join(s.cfg.Storage.Root, filepath.FromSlash(it.Rel))
	}
	if _, serr := os.Stat(dstAbs); serr == nil {
		writeJSONError(w, http.StatusConflict, "原位置已存在同名内容「"+it.Rel+"」，恢复被拒绝（请先处理同名内容）")
		return
	}
	// v1.5: restoring into an existing type layer is refused while
	// the layer is frozen (sealed / sealing / 需要处理), publishing,
	// or inside an unseal window that locks the target.
	if msg := s.restoreLayerRefusal(req.Session, it.Rel); msg != "" {
		s.auditOp(ac.User, clientIP(r), "回收区恢复拒绝", it.Rel, msg)
		writeCodedError(w, http.StatusConflict, "sealed", msg, "")
		return
	}
	// Refusals carry the registry's specific codes (S5-6; the
	// restore path was missed by the error-code batch and is
	// aligned here, 0.8.2 UI p3 integration, report item
	// N2): the §14.2 limit check is quota_exceeded, a failed
	// disk probe is disk_unknown, a confirmed disk shortage is
	// disk_insufficient.
	if short, fits := s.space.CheckRestore(it.Size); !fits {
		writeCodedError(w, http.StatusConflict, "quota_exceeded",
			"存储空间不足：恢复该项还差 "+itoaBytes(short)+"，请先清理或提高上限", "")
		return
	}
	// R5 (M3 review): restore also passes the §14.3 disk
	// watermark — free bytes minus outstanding reservations minus
	// the safety margin must cover the item, exactly as a new
	// reservation is admitted. A failed free-space probe refuses
	// with ErrDiskUnknown instead of silently passing.
	if short, derr := s.space.CheckRestoreDisk(it.Size); derr != nil {
		if errors.Is(derr, space.ErrDiskUnknown) {
			writeCodedError(w, http.StatusServiceUnavailable, "disk_unknown",
				"暂时无法确认磁盘空间，恢复被拒绝，请稍后重试", "")
			return
		}
		writeCodedError(w, http.StatusInsufficientStorage, "disk_insufficient",
			"磁盘空间不足：恢复该项还差 "+itoaBytes(short)+"（已扣除未落定预留与安全余量），请先清空回收区或清理磁盘", "")
		return
	}
	if layer, dropped, ok := s.droppedInWindow(req.Session, it.Rel); ok {
		s.restoreIntoWindow(w, ac.Operator(ip), it, layer, dropped, dstAbs)
		return
	}
	if err := s.moveOutOfTrash(it, dstAbs); err != nil {
		writeJSONError(w, http.StatusInternalServerError, "恢复失败: "+s.sanitizePublic(err.Error()))
		return
	}
	note := "成功"
	if s.afterTrashRestored(req.Session, it.Rel, dstAbs, it.Size) {
		note = "成功（所在批次/类型层已按归档恢复，类型层回到未封版）"
	}
	s.auditOp(ac.User, ip, "回收区恢复", it.Rel, note)
	writeJSON(w, http.StatusOK, map[string]any{"restored": it.Rel, "kind": it.Kind})
}

// moveOutOfTrash moves an item to its original place. The lock keeps
// a purge or "立即释放" from removing the session at the same time.
func (s *Server) moveOutOfTrash(it trashItem, dstAbs string) error {
	s.trashMu.Lock()
	defer s.trashMu.Unlock()
	if err := os.MkdirAll(filepath.Dir(dstAbs), 0o755); err != nil {
		return err
	}
	return upload.MoveOutOfTrash(s.trashDir, s.cfg.Storage.TmpDir, it.abs, dstAbs)
}

// sweepRestores settles cross-volume restores that a stop interrupted.
func (s *Server) sweepRestores() {
	removed, placed, kept := upload.SweepRestores(s.trashDir, s.cfg.Storage.TmpDir)
	rel := func(abs string) string {
		if r, err := filepath.Rel(s.cfg.Storage.Root, abs); err == nil {
			return filepath.ToSlash(r)
		}
		return "-"
	}
	for _, p := range placed {
		if in, err := filepath.Rel(s.trashDir, p.Src); err == nil {
			session, _, _ := strings.Cut(filepath.ToSlash(in), "/")
			if _, booked := s.trashIdx.lookup(session); booked {
				size, _ := dirSize(p.Dst)
				s.afterTrashRestored(session, rel(p.Dst), p.Dst, size)
			}
		}
		s.auditOp("system", "-", "回收区恢复", rel(p.Dst), "启动恢复：上次恢复做到一半停了，内容完整，已放回原位")
	}
	for _, p := range kept {
		s.auditOp("system", "-", "回收区恢复", rel(p.Dst), "启动恢复：上次恢复做到一半停了，内容还在上传临时区，没能放回原位，请检查磁盘后重启服务再试")
	}
	if removed > 0 {
		s.auditOp("system", "-", "启动清理恢复中转", "-", fmt.Sprintf("清理 %d 份上次没做完的跨盘恢复留下的中转内容", removed))
	}
}

// afterTrashRestored books an item moved back out of the trash and
// reports whether it had a space archive (a batch or layer delete).
func (s *Server) afterTrashRestored(session, rel, dstAbs string, size int64) bool {
	// Remove the whole session folder: a session holds exactly
	// one item tree, so everything left inside after the rename
	// is the empty path scaffolding MoveToTrash created on the
	// way in. (M5 post-review C6: pruning only upward from
	// the session folder left that scaffolding behind, and the
	// trash list then resurfaced it as a phantom 0-byte folder
	// item that could even be "restored" into an empty directory
	// at the original path.)
	//
	// The removal is conditional (M5 incremental
	// confirmation, C6 follow-up): if the session folder still
	// holds regular files, they are NOT this item's scaffolding —
	// they can only be a second tree parked in the same folder
	// by the pre-uniqueness session naming (same-second deletes
	// shared one "<ts>-del" folder). Deleting them here would
	// destroy an item that was never restored, so the folder is
	// left in place instead; once the index entry below is
	// forgotten, findTrashItem's structural descent surfaces the
	// leftover tree and it stays restorable.
	sessDir := filepath.Join(s.trashDir, session)
	if !subtreeHasRegularFile(sessDir) {
		_ = os.RemoveAll(sessDir)
	}
	_ = s.filemeta.FromTrash(session, rel)
	s.trashIdx.forget(session)
	// rc5 §2.2(4): versions back in the root lose the source-deleted
	// mark; one whose snapshot was recycled is captured again.
	if relDepth(rel) <= 4 {
		s.bgWG.Add(1)
		go func() {
			defer s.bgWG.Done()
			ioprio.Background("recapture", func() { s.captureRestored(rel, dstAbs) })
		}()
	}
	_, wasArchived := s.space.TakeArchive(session)
	s.space.AddUsage(rel, size)
	return wasArchived
}

// handleTrashEmpty physically removes every trash item
// (sysadmin-only, §13.5.1). The retention-based cleanup keeps
// running separately; this is the manual "empty now".
func (s *Server) handleTrashEmpty(w http.ResponseWriter, r *http.Request) {
	ac, ok := s.guardWrite(w, r)
	if !ok {
		return
	}
	if !s.requireAdmin(w, r, ac) {
		return
	}
	// Heavy confirmation is validated SERVER-side, like every
	// other §14.4 heavy-confirm flow (batch/layer/project
	// deletes check their typed name here, the version-folder
	// flow checks its token): the contract's 「输『删除』
	// 重确认」 for emptying the trash (§5.2) was previously
	// enforced by the frontend only (0.8.2 UI p3 integration,
	// report item N3).
	var req struct {
		Confirm string `json:"confirm"`
	}
	if err := json.NewDecoder(io.LimitReader(r.Body, 1<<20)).Decode(&req); err != nil || req.Confirm != "删除" {
		writeCodedError(w, http.StatusBadRequest, "confirm_mismatch", "重确认不符：清空回收区需输入「删除」", "")
		return
	}
	s.trashMu.Lock()
	defer s.trashMu.Unlock()
	des, _ := os.ReadDir(s.trashDir)
	n, busy := 0, 0
	for _, de := range des {
		if !de.IsDir() {
			continue
		}
		// rc5 §2.2(1): a session whose pre-delete capture is pending
		// stays until the capture is done (or has failed 3 times).
		if s.diffs.PendingBusy(de.Name()) {
			busy++
			continue
		}
		if err := os.RemoveAll(filepath.Join(s.trashDir, de.Name())); err == nil {
			_ = s.filemeta.DropTrashSession(de.Name())
			s.trashIdx.forget(de.Name())
			_, _ = s.space.TakeArchive(de.Name())
			n++
		}
	}
	note := "成功，物理删除 " + strconv.Itoa(n) + " 项"
	resp := map[string]any{"emptied": n, "busy": busy}
	if busy > 0 {
		msg := strconv.Itoa(busy) + " 项正在建比对快照，稍后再清"
		note += "；" + msg
		resp["message"] = msg
	}
	s.auditOp(ac.User, clientIP(r), "清空回收区", "-", note)
	writeJSON(w, http.StatusOK, resp)
}

// subtreeHasRegularFile reports whether the tree rooted at dir
// contains at least one regular file (symlinks do not count,
// matching the §14.2 counting rule in dirSize).
func subtreeHasRegularFile(dir string) bool {
	found := false
	_ = filepath.WalkDir(dir, func(p string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if d.Type().IsRegular() {
			found = true
			return filepath.SkipAll
		}
		return nil
	})
	return found
}

// itoaBytes renders a byte count compactly for refusal messages.
func itoaBytes(n int64) string {
	const gib = float64(int64(1) << 30)
	const mib = float64(int64(1) << 20)
	switch {
	case float64(n) >= gib:
		return fmt.Sprintf("%.2f GB", float64(n)/gib)
	case float64(n) >= mib:
		return fmt.Sprintf("%.2f MB", float64(n)/mib)
	default:
		return fmt.Sprintf("%d 字节", n)
	}
}

// trashIndex persists session → original relative path for every
// deletion, so list/restore know the item root exactly instead of
// guessing it from the folder shape (a batch holding a single
// layer, or a folder holding a single file, would otherwise be
// mislocated). It also persists each deletion's display note and
// frozen deleter. Items trashed before the index existed fall
// back to the structural descent in findTrashItem.
type trashIndex struct {
	mu    sync.Mutex
	path  string
	Items map[string]string `json:"items"`
	// Notes: session → display note (M5: replacement entries carry
	// 「由 <姓名> 替换」). Absent in index files written before M5.
	Notes map[string]string `json:"notes,omitempty"`
	// DeletedBy: session → the frozen operator who deleted the
	// item (§13.9 position 8), in the same users.Operator caliber
	// as space.Archive.DeletedBy. The space-page scope deletes
	// write BOTH an archive and this record (the archive wins in
	// findTrashItem); the other deletion paths (fs/delete,
	// version-folder delete, upload replacement) write only this
	// one. Absent in index files written before the 0.8.2 fix.
	DeletedBy map[string]users.Operator `json:"deleted_by,omitempty"`
}

func openTrashIndex(path string) *trashIndex {
	ix := &trashIndex{path: path, Items: map[string]string{}, Notes: map[string]string{}, DeletedBy: map[string]users.Operator{}}
	if data, err := os.ReadFile(path); err == nil && len(data) > 0 {
		_ = json.Unmarshal(data, ix)
		if ix.Items == nil {
			ix.Items = map[string]string{}
		}
		if ix.Notes == nil {
			ix.Notes = map[string]string{}
		}
		if ix.DeletedBy == nil {
			ix.DeletedBy = map[string]users.Operator{}
		}
	}
	return ix
}

func (ix *trashIndex) saveLocked() {
	data, err := json.MarshalIndent(ix, "", "  ")
	if err != nil {
		return
	}
	tmp := ix.path + ".tmp"
	if os.WriteFile(tmp, data, 0o600) == nil {
		_ = atomicfile.Replace(tmp, ix.path)
	}
}

// record registers one deletion: its original path and the
// frozen operator who deleted it (an empty-login operator is not
// recorded — a deletion without an identified operator leaves
// deleted_by empty rather than fabricating one).
func (ix *trashIndex) record(session, rel string, op users.Operator) {
	ix.mu.Lock()
	defer ix.mu.Unlock()
	ix.Items[session] = rel
	if op.Login != "" {
		ix.DeletedBy[session] = op
	}
	ix.saveLocked()
}

func (ix *trashIndex) lookup(session string) (string, bool) {
	ix.mu.Lock()
	defer ix.mu.Unlock()
	rel, ok := ix.Items[session]
	return rel, ok
}

// recordReplace registers an overwrite-replacement entry: the
// session holds the replaced old file at its original path, and
// the note records who replaced it (R4). The
// replacer is also the item's deleter for deleted_by purposes.
func (ix *trashIndex) recordReplace(session, rel, note string, op users.Operator) {
	ix.mu.Lock()
	defer ix.mu.Unlock()
	ix.Items[session] = rel
	if note != "" {
		ix.Notes[session] = note
	}
	if op.Login != "" {
		ix.DeletedBy[session] = op
	}
	ix.saveLocked()
}

// deleter returns the frozen operator recorded for one session.
func (ix *trashIndex) deleter(session string) (users.Operator, bool) {
	ix.mu.Lock()
	defer ix.mu.Unlock()
	op, ok := ix.DeletedBy[session]
	return op, ok
}

func (ix *trashIndex) note(session string) (string, bool) {
	ix.mu.Lock()
	defer ix.mu.Unlock()
	n, ok := ix.Notes[session]
	return n, ok
}

// needsReview reports whether the session is flagged for manual
// review (see trashReviewMarker): automatic purges skip it.
func (ix *trashIndex) needsReview(session string) bool {
	n, _ := ix.note(session)
	return strings.HasSuffix(n, trashReviewMarker)
}

func (ix *trashIndex) forget(session string) {
	ix.mu.Lock()
	defer ix.mu.Unlock()
	_, hadItem := ix.Items[session]
	_, hadNote := ix.Notes[session]
	_, hadDeleter := ix.DeletedBy[session]
	if hadItem || hadNote || hadDeleter {
		delete(ix.Items, session)
		delete(ix.Notes, session)
		delete(ix.DeletedBy, session)
		ix.saveLocked()
	}
}

// restoreLayerRefusal is the v1.5 restore guard for items inside a
// type layer ("" when the restore may go on). Restoring a whole layer
// or anything above it is not affected (the layer comes back
// unsealed, §14.4).
func (s *Server) restoreLayerRefusal(session, rel string) string {
	if s.seals == nil || relDepth(rel) < 4 {
		return ""
	}
	layer, ok := seal.GoverningLayer(rel)
	if !ok {
		return ""
	}
	if s.seals.LayerFrozen(layer) {
		return "目标类型层 " + layer + " 已封版、正在封版或处于“需要处理”，禁止恢复"
	}
	if s.jfrog != nil {
		if p, found := s.jfrog.LatestPipelineForLayer(layer); found && p.State == jfrog.PublishStatePublishing {
			return "目标类型层 " + layer + " 正在发布，禁止恢复"
		}
	}
	if why := s.seals.Held(layer); why != "" {
		return why
	}
	if _, _, ok := s.droppedInWindow(session, rel); ok {
		return "" // 0.9.1: deleted in this very window; it is locked again
	}
	if why := s.seals.WindowRefusal(rel); why != "" {
		return why + "，禁止恢复"
	}
	return ""
}

// Notes that flag a trash session for manual review: the session may
// hold the only copy of partially moved data, so no automatic purge
// may remove it (redesign D6).
const (
	trashReviewMarker             = "请人工核对"
	trashNoteMoveRollbackFailed   = "跨盘移入失败且未能全部移回，" + trashReviewMarker
	trashNoteResealRollbackFailed = "重封失败且未能移回原位，" + trashReviewMarker
)
