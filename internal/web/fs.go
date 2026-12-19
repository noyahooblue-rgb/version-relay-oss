// Everyday file management (plan-0.8.0 §3): create directories at
// any level, delete single files and ordinary folders into the
// trash, and the multi-file upload queue's pre-flight conflict
// check. Whole batches / projects / type layers do NOT go through
// here — they use the §14.4 space endpoints with their blocker
// checks and archive semantics.
package web

import (
	"encoding/json"
	"errors"
	"io"
	"io/fs"
	"net/http"
	"os"
	"path/filepath"
	"strings"

	"golang.org/x/text/unicode/norm"

	"version-relay/internal/seal"
	"version-relay/internal/store"
	"version-relay/internal/upload"
)

// dirSize sums the logical sizes of regular files under abs
// without following symlinks/junctions (the §14.2 counting rule).
// A missing directory counts as 0.
func dirSize(abs string) (int64, error) {
	var total int64
	err := filepath.WalkDir(abs, func(p string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if d.Type()&fs.ModeSymlink != 0 {
			if d.IsDir() {
				return filepath.SkipDir
			}
			return nil
		}
		if d.Type().IsRegular() {
			if info, ierr := d.Info(); ierr == nil {
				total += info.Size()
			}
		}
		return nil
	})
	if os.IsNotExist(err) {
		return 0, nil
	}
	return total, err
}

// foldName is the Windows-rules comparison key for one path
// segment (NFC + case fold), shared by the sibling-collision and
// queue pre-flight checks.
func foldName(name string) string {
	return strings.ToUpper(norm.NFC.String(name))
}

// siblingConflict reports whether dir already holds an entry whose
// name collides with name under Windows rules (case / NFC), other
// than an entry with the exact same name.
func siblingConflict(dir, name string) (string, bool) {
	des, err := os.ReadDir(dir)
	if err != nil {
		return "", false
	}
	for _, de := range des {
		if de.Name() != name && foldName(de.Name()) == foldName(name) {
			return de.Name(), true
		}
	}
	return "", false
}

type mkdirReq struct {
	Path string `json:"path"`
}

// handleMkdir creates a directory at any level (§3: 任意层级新建
// 文件夹）, including a new project directly under the storage
// root. Level-3 creation obeys the §1.1 type-name whitelist (the
// create-side constraint only); a directory inside a frozen type
// layer is refused by the freeze guard.
func (s *Server) handleMkdir(w http.ResponseWriter, r *http.Request) {
	ac, ok := s.guardWrite(w, r)
	if !ok {
		return
	}
	var req mkdirReq
	if err := json.NewDecoder(io.LimitReader(r.Body, 1<<20)).Decode(&req); err != nil {
		writeJSONError(w, http.StatusBadRequest, "请求体不是合法 JSON")
		return
	}
	segs, err := store.SplitRel(req.Path)
	if err != nil {
		writeJSONError(w, http.StatusBadRequest, "目录名不合法: "+err.Error())
		return
	}
	if store.IsHidden(segs) {
		writeJSONError(w, http.StatusNotFound, "目标不存在")
		return
	}
	rel := strings.Join(segs, "/")
	// Creating a type layer (level 3): whitelist applies to
	// creation (§1.1).
	if len(segs) == 3 && !seal.IsTypeName(segs[2]) {
		writeJSONError(w, http.StatusBadRequest, "类型层名称只能是「正式版本」或「功能版本」")
		return
	}
	// Freeze: creating inside a frozen layer is a write under it.
	if len(segs) > 3 {
		if s.refuseIfLayerFrozen(w, r, ac, rel, "新建目录") {
			return
		}
	}
	parentRel := strings.Join(segs[:len(segs)-1], "/")
	parentAbs, _, _, err := s.resolveRel(parentRel)
	if err != nil {
		writeStoreErrJSON(w, err)
		return
	}
	if st, serr := os.Stat(parentAbs); serr != nil || !st.IsDir() {
		writeJSONError(w, http.StatusBadRequest, "上级目录不存在")
		return
	}
	if other, clash := siblingConflict(parentAbs, segs[len(segs)-1]); clash {
		writeJSONError(w, http.StatusConflict, "已存在仅大小写/编码形式不同的目录「"+other+"」，Windows 下视为同名")
		return
	}
	abs := filepath.Join(parentAbs, segs[len(segs)-1])
	if err := os.Mkdir(abs, 0o755); err != nil {
		if os.IsExist(err) {
			writeJSONError(w, http.StatusConflict, "目录已存在")
			return
		}
		writeJSONError(w, http.StatusInternalServerError, "新建目录失败: "+err.Error())
		return
	}
	s.auditOp(ac.User, clientIP(r), "新建目录", rel, "成功")
	writeJSON(w, http.StatusOK, map[string]any{"created": rel})
}

type fsPathReq struct {
	Path        string `json:"path"`
	ConfirmName string `json:"confirm_name"`
}

// fsDeleteInfo describes a delete target for the confirm dialog.
func (s *Server) fsDeleteInfo(rel string) (isDir bool, count int, size int64, err error) {
	abs, fi, _, rerr := s.resolveRel(rel)
	if rerr != nil {
		return false, 0, 0, rerr
	}
	if !fi.IsDir() {
		return false, 1, fi.Size(), nil
	}
	n := 0
	err = filepath.WalkDir(abs, func(p string, d fs.DirEntry, err error) error {
		if err == nil && d.Type().IsRegular() {
			n++
		}
		return err
	})
	if err != nil {
		return true, 0, 0, err
	}
	sz, _ := dirSize(abs)
	return true, n, sz, nil
}

// handleFSDeletePrepare reports file count / total size / name for
// the delete confirmation (§3: 确认框显示文件数）.
func (s *Server) handleFSDeletePrepare(w http.ResponseWriter, r *http.Request) {
	ac, ok := s.guardWrite(w, r)
	if !ok {
		return
	}
	// Overall design v1.5: entries that make version content
	// change or disappear are system-admin only.
	if !s.requireAdmin(w, r, ac) {
		return
	}
	_ = ac
	var req fsPathReq
	if err := json.NewDecoder(io.LimitReader(r.Body, 1<<20)).Decode(&req); err != nil {
		writeJSONError(w, http.StatusBadRequest, "请求体不是合法 JSON")
		return
	}
	segs, err := store.SplitRel(req.Path)
	if err != nil || len(segs) == 0 || store.IsHidden(segs) {
		writeJSONError(w, http.StatusBadRequest, "路径不合法")
		return
	}
	rel := strings.Join(segs, "/")
	isDir, count, size, err := s.fsDeleteInfo(rel)
	if err != nil {
		writeStoreErrJSON(w, err)
		return
	}
	// S5-2: the unified delete preview rides
	// alongside the legacy fields — blockers included.
	preview, perr := s.buildDeletePreview(r.Context(), rel)
	if perr != nil {
		writeStoreErrJSON(w, perr)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"name": segs[len(segs)-1], "is_dir": isDir,
		"file_count": count, "total_size": size,
		"preview": preview,
	})
}

// handleFSDelete deletes ONE file (light confirmation) or ONE
// ordinary folder (mid-level confirmation: file count shown, no
// typed name) into the trash (§3). Routing rules: projects /
// batches / type layers go
// to the §14.4 space endpoints; version folders keep the §3.5
// two-step /api/delete flow; anything inside a frozen type layer
// is refused — the §3 exception covers only whole-batch and
// whole-layer deletion, never individual items inside a sealed
// layer.
func (s *Server) handleFSDelete(w http.ResponseWriter, r *http.Request) {
	ac, ok := s.guardWrite(w, r)
	if !ok {
		return
	}
	// Overall design v1.5: entries that make version content
	// change or disappear are system-admin only.
	if !s.requireAdmin(w, r, ac) {
		return
	}
	var req fsPathReq
	if err := json.NewDecoder(io.LimitReader(r.Body, 1<<20)).Decode(&req); err != nil {
		writeJSONError(w, http.StatusBadRequest, "请求体不是合法 JSON")
		return
	}
	segs, err := store.SplitRel(req.Path)
	if err != nil {
		writeJSONError(w, http.StatusBadRequest, "路径不合法: "+err.Error())
		return
	}
	if store.IsHidden(segs) {
		writeJSONError(w, http.StatusNotFound, "目标不存在")
		return
	}
	rel := strings.Join(segs, "/")
	abs, fi, _, err := s.resolveRel(rel)
	if err != nil {
		writeStoreErrJSON(w, err)
		return
	}
	if fi.IsDir() && len(segs) <= 3 {
		writeJSONError(w, http.StatusBadRequest, "项目/批次/类型层请在空间管理中删除（需阻断检查与归档）")
		return
	}
	if fi.IsDir() && len(segs) == 4 {
		writeJSONError(w, http.StatusBadRequest, "版本文件夹请使用版本删除流程（两步确认）")
		return
	}
	// Redesign v2 batch 4 review P1-2: hold an op over the item for
	// the whole delete, so no seal / unseal / one-step delete over its
	// layer can run in between (and none can start while it moves).
	releaseOp, ok := s.beginLayerOp(w, rel, "删除")
	if !ok {
		return
	}
	defer releaseOp()
	if s.refuseIfLayerFrozen(w, r, ac, rel, "删除") {
		return
	}
	if s.refuseIfJFrogActive(w, r, ac, rel, "删除") {
		return
	}
	if id, busy := s.ops.ActiveTaskUnder(rel); busy {
		writeCodedError(w, http.StatusConflict, "delete_blocked", "该路径有进行中的任务（"+id+"），请等任务结束后再删除", "")
		return
	}
	// Ordinary folders use the mid-level confirmation (component
	// spec alignment, M3 review): the dialog shows the file
	// count from /prepare and no typed name is required — the
	// typed-name (heavy) confirmation remains only for version
	// folders (§3.5 two-step flow) and whole-batch / whole-layer
	// deletion (§14.4). req.ConfirmName is still accepted in the
	// body for compatibility and ignored here.
	size := fi.Size()
	if fi.IsDir() {
		size, _ = dirSize(abs)
	}
	dst, err := s.trashMove(abs, rel)
	if err != nil {
		if errors.Is(err, upload.ErrMoveRollbackFailed) {
			if layerRel, ok := seal.GoverningLayer(rel); ok && layerRel != "" {
				if merr := s.seals.MarkAbnormal(layerRel, "删除时跨盘移动及回滚均失败: "+rel); merr != nil {
					s.auditOp(ac.User, clientIP(r), "标记异常", layerRel, "失败: "+merr.Error())
				}
			}
		}
		s.auditOp(ac.User, clientIP(r), "删除", rel, "失败: "+err.Error())
		writeJSONError(w, http.StatusInternalServerError, "移入回收区失败: "+err.Error())
		return
	}
	sess := trashSessionOf(s.trashDir, dst)
	_ = s.filemeta.ToTrash(sess, rel)
	s.trashIdx.record(sess, rel, ac.Operator(clientIP(r)))
	s.space.AddUsage(rel, -size)
	action := "删除文件"
	if fi.IsDir() {
		action = "删除文件夹"
	}
	s.auditOp(ac.User, clientIP(r), action, rel, "成功（已移入回收区）")
	// trash_session lets the caller offer an immediate 撤销
	// (M5 delete-undo toast → /api/trash/restore).
	writeJSON(w, http.StatusOK, map[string]any{"deleted": rel, "trashed": true, "trash_session": sess})
}

type precheckReq struct {
	Targets []string `json:"targets"`
}

type precheckItem struct {
	Target   string `json:"target"`
	OK       bool   `json:"ok"`
	Exists   bool   `json:"exists,omitempty"`
	Conflict string `json:"conflict,omitempty"`
	// State (M5, R4): "ok" — upload as-is;
	// "replaceable" — a same-named FILE exists: the item joins the
	// queue's batch replace-confirmation (default: not replaced,
	// skipped as 「已存在，未替换」); "blocked" — folder collision,
	// file-vs-folder, invalid name or in-queue duplicate: shown
	// 「已拦截」, never uploaded, never merged.
	State string `json:"state"`
}

// handleUploadPrecheck is the §3/§9 queue pre-flight: before any
// bytes move, every queued target is checked for the conflicts the
// server would intercept at commit time — an existing same-named
// file (uploads never merge into it), a Windows-rules case/NFC
// collision with a sibling or with another queued target, an
// illegal name, or the reserved manifest name. The check is
// read-only; the commit-time checks in the upload manager remain
// the enforcement of last resort.
func (s *Server) handleUploadPrecheck(w http.ResponseWriter, r *http.Request) {
	ac, ok := s.guardWrite(w, r)
	if !ok {
		return
	}
	_ = ac
	var req precheckReq
	if err := json.NewDecoder(io.LimitReader(r.Body, 1<<20)).Decode(&req); err != nil {
		writeJSONError(w, http.StatusBadRequest, "请求体不是合法 JSON")
		return
	}
	seen := map[string]string{} // folded full path → first target
	items := make([]precheckItem, 0, len(req.Targets))
	for _, target := range req.Targets {
		it := precheckItem{Target: target, OK: true, State: "ok"}
		segs, err := store.SplitRel(target)
		if err != nil {
			it.OK = false
			it.Conflict = "文件名不合法: " + err.Error()
			items = append(items, it)
			continue
		}
		if store.IsHidden(segs) {
			it.OK = false
			it.Conflict = "目标不存在"
			items = append(items, it)
			continue
		}
		rel := strings.Join(segs, "/")
		if segs[len(segs)-1] == s.cfg.Seal.ManifestFileName {
			it.OK = false
			it.Conflict = "该文件名是封版清单保留名，不能上传"
			items = append(items, it)
			continue
		}
		folded := foldName(rel)
		if first, dup := seen[folded]; dup && first != rel {
			it.OK = false
			it.Conflict = "与队列中的「" + first + "」在 Windows 规则下同名（大小写/编码形式不同）"
			items = append(items, it)
			continue
		}
		seen[folded] = rel
		// On-disk state of the target and its parent directory.
		// The sibling collision scan runs FIRST, before the
		// existence probe: on Windows os.Stat resolves names
		// case-insensitively, so a target differing from an
		// on-disk file only by case/encoding stats as "the file
		// itself" and would be misclassified replaceable — while
		// the commit path (upload.checkCaseCollisions, comparing
		// directory ENTRY names) refuses exactly that case as a
		// conflict on every platform. The scan fires only on a
		// folded-equal but name-different entry (it skips the
		// exact-name entry), so exact-name targets fall through
		// to the existence classification unchanged. (0.8.2
		// CI fix: the scan previously ran only when the
		// stat missed — on Windows, never.)
		parentRel := strings.Join(segs[:len(segs)-1], "/")
		if pabs, _, _, rerr := s.resolveRel(parentRel); rerr == nil {
			if other, clash := siblingConflict(pabs, segs[len(segs)-1]); clash {
				it.OK = false
				it.Conflict = "目录中已存在仅大小写/编码形式不同的「" + other + "」，Windows 下视为同名"
			} else if st, serr := os.Stat(filepath.Join(pabs, segs[len(segs)-1])); serr == nil {
				if st.IsDir() {
					it.OK = false
					it.Conflict = "目标位置已存在同名文件夹"
				} else {
					it.Exists = true
					it.Conflict = "已存在同名文件：将列入整批替换确认，未确认替换的会跳过（不会合并）"
				}
			}
		}
		items = append(items, it)
	}
	// Derive the M5 display state once, centrally: anything not OK
	// is blocked; an existing same-named file is replaceable.
	for i := range items {
		switch {
		case !items[i].OK:
			items[i].State = "blocked"
		case items[i].Exists:
			items[i].State = "replaceable"
		}
	}
	writeJSON(w, http.StatusOK, map[string]any{"items": items})
}
