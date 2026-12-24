// Space-management endpoints (plan-0.8.0 §14): the storage limit,
// usage/reservation numbers, reservation open/abort, and the
// whole-batch / single-layer deletions with their archive
// semantics. Page visuals are M5; this file is the backend.
//
// Permissions (§13.5.1 as extended by §14): limit configuration and
// recalibration are sysadmin-only; viewing space state, opening
// reservations and deleting batches/layers are open to both roles
// (the registry in routes.go carries the same split).
package web

import (
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"time"

	"version-relay/internal/seal"
	"version-relay/internal/space"
	"version-relay/internal/store"
)

type spaceBatchJSON struct {
	Project string           `json:"project"`
	Batch   string           `json:"batch"`
	Rel     string           `json:"rel"`
	Size    int64            `json:"size"`
	Updated string           `json:"updated"`
	Layers  []spaceLayerJSON `json:"layers"`
}

type spaceLayerJSON struct {
	Rel          string `json:"rel"`
	Name         string `json:"name"`
	SealState    string `json:"seal_state"`
	// UnsealMode: "" | append | delete — the open unseal window (0.9.1).
	UnsealMode   string `json:"unseal_mode"`
	JFrogSummary string `json:"jfrog_summary"`
	// LegacySealCount is the number of format-1 (0.7.0) seals
	// still present below this layer — the browse page's batch
	// cards render 「旧版封版（N 个）」 on the type row from it
	// (0.8.3 batch 3, ui-diff #10). LayerStatus already computes
	// the list; until this field existed the handler dropped it,
	// so the cards had no count to render. The layer page keeps
	// using /api/seal/layer-status's legacy_seals list itself.
	LegacySealCount int `json:"legacy_seal_count"`
}

// handleSpaceStatus serves the §14.2/§14.4/§14.5 data set: totals,
// the alert level, trash size, the per-batch list (oldest-updated
// first) with each type layer's seal state and JFrog summary, and
// the deleted-batch/layer archive records.
func (s *Server) handleSpaceStatus(w http.ResponseWriter, r *http.Request) {
	if _, ok := s.guardWrite(w, r); !ok {
		return
	}
	nums := s.space.Numbers()
	trashSize, _ := dirSize(s.trashDir)
	batches := []spaceBatchJSON{}
	for _, b := range s.space.Batches() {
		segs := strings.Split(b.Rel, "/")
		if len(segs) != 2 {
			continue
		}
		bj := spaceBatchJSON{Project: segs[0], Batch: segs[1], Rel: b.Rel, Size: b.Size}
		if !b.Updated.IsZero() {
			bj.Updated = b.Updated.Format("2006-01-02 15:04") // #15: no seconds
		}
		// Type layers actually present under the batch.
		if abs, _, _, err := s.resolveRel(b.Rel); err == nil {
			if des, derr := os.ReadDir(abs); derr == nil {
				for _, de := range des {
					if !de.IsDir() || strings.HasPrefix(de.Name(), ".") {
						continue
					}
					lrel := b.Rel + "/" + de.Name()
					info := s.seals.LayerStatus(lrel)
					_, summary := s.jfrog.FolderStatuses(lrel)
					bj.Layers = append(bj.Layers, spaceLayerJSON{
						Rel: lrel, Name: de.Name(),
						SealState: string(info.State), UnsealMode: s.seals.UnsealModeOf(lrel), JFrogSummary: summary,
						LegacySealCount: len(info.Legacy),
					})
				}
			}
		}
		batches = append(batches, bj)
	}
	archives := s.space.Archives()
	if archives == nil {
		archives = []space.Archive{}
	}
	// M5 status surface for the space page / top bar: the
	// low-space flag (free < 2× safety margin), the disk-probe
	// failure flag, and the trash retention days from config —
	// the frontend renders 「删除的内容保留 N 天后自动清除」 and
	// the probe-failure hint from these, never from constants.
	diskFree, lowSpace, diskUnknown := s.space.DiskStatus()
	writeJSON(w, http.StatusOK, map[string]any{
		"used":                 nums.Used,
		"reserved":             nums.Reserved,
		"limit":                nums.Limit,
		"limit_set":            nums.LimitSet,
		"free":                 nums.Free,
		"alert":                s.space.Alert(),
		"trash_size":           trashSize,
		"trash_same_volume":    s.trashSameVolume,
		"batches":              batches,
		"archives":             archives,
		"disk_free":            diskFree,
		"disk_unknown":         diskUnknown,
		"low_space":            lowSpace,
		"safety_margin":        s.space.SafetyMargin(),
		"trash_retention_days": s.cfg.Storage.TrashRetentionDays,
	})
}

type spaceLimitReq struct {
	// LimitGB is the new limit in GiB (the UI's "GB"); nil clears
	// the limit (unlimited).
	LimitGB *float64 `json:"limit_gb"`
}

// handleSpaceLimit sets or clears the §14.1 storage limit
// (sysadmin only, registry-enforced). Saving a limit below current
// usage is allowed and reported with the below_usage warning flag.
func (s *Server) handleSpaceLimit(w http.ResponseWriter, r *http.Request) {
	ac, ok := s.guardWrite(w, r)
	if !ok {
		return
	}
	if !s.requireAdmin(w, r, ac) {
		return
	}
	var req spaceLimitReq
	if err := json.NewDecoder(io.LimitReader(r.Body, 1<<20)).Decode(&req); err != nil {
		writeJSONError(w, http.StatusBadRequest, "请求体不是合法 JSON")
		return
	}
	ip := clientIP(r)
	if req.LimitGB == nil {
		used, _, err := s.space.SetLimit(0, false)
		if err != nil {
			writeJSONError(w, http.StatusInternalServerError, err.Error())
			return
		}
		s.auditOp(ac.User, ip, "存储上限", "-", "已清除（不限量），当前用量 "+strconv.FormatInt(used, 10))
		writeJSON(w, http.StatusOK, map[string]any{"limit_set": false, "used": used})
		return
	}
	if *req.LimitGB < 0 {
		writeJSONError(w, http.StatusBadRequest, "存储上限不能为负")
		return
	}
	bytes := int64(*req.LimitGB * float64(int64(1)<<30))
	used, below, err := s.space.SetLimit(bytes, true)
	if err != nil {
		writeJSONError(w, http.StatusInternalServerError, err.Error())
		return
	}
	result := "成功"
	if below {
		result = "成功（警告：上限低于当前用量，新上传将被拒绝直至用量降下）"
	}
	s.auditOp(ac.User, ip, "存储上限", "-", result)
	writeJSON(w, http.StatusOK, map[string]any{
		"limit_set": true, "limit": bytes, "used": used, "below_usage": below,
	})
}

// handleSpaceRecalibrate runs the §14.2 calibration walk on demand
// (sysadmin only).
func (s *Server) handleSpaceRecalibrate(w http.ResponseWriter, r *http.Request) {
	ac, ok := s.guardWrite(w, r)
	if !ok {
		return
	}
	if !s.requireAdmin(w, r, ac) {
		return
	}
	if err := s.calibrateAndPrune(); err != nil {
		writeJSONError(w, http.StatusConflict, "重新统计未完成: "+err.Error())
		return
	}
	s.lastCalibrate = time.Now()
	s.auditOp(ac.User, clientIP(r), "空间重新统计", "-", "成功")
	writeJSON(w, http.StatusOK, map[string]any{"numbers": s.space.Numbers()})
}

type reserveReq struct {
	Files []struct {
		Target string `json:"target"`
		Size   int64  `json:"size"`
	} `json:"files"`
}

// handleSpaceReserve opens a §14.3 reservation for one upload
// session's declared file list. Targets under a frozen type layer
// are refused up front (the plan's freeze race rule); the
// disk/quota/deleting decision runs inside the space manager's
// critical section.
func (s *Server) handleSpaceReserve(w http.ResponseWriter, r *http.Request) {
	ac, ok := s.guardWrite(w, r)
	if !ok {
		return
	}
	var req reserveReq
	if err := json.NewDecoder(io.LimitReader(r.Body, 1<<20)).Decode(&req); err != nil {
		writeJSONError(w, http.StatusBadRequest, "请求体不是合法 JSON")
		return
	}
	if len(req.Files) == 0 {
		writeJSONError(w, http.StatusBadRequest, "文件清单为空")
		return
	}
	decls := make([]space.FileDecl, 0, len(req.Files))
	for _, f := range req.Files {
		segs, err := store.SplitRel(f.Target)
		if err != nil {
			writeJSONError(w, http.StatusBadRequest, "目标路径不合法: "+f.Target)
			return
		}
		if store.IsHidden(segs) {
			writeJSONError(w, http.StatusNotFound, "目标不存在")
			return
		}
		if s.refuseIfLayerFrozen(w, r, ac, f.Target, "上传") {
			return
		}
		decls = append(decls, space.FileDecl{Target: f.Target, Size: f.Size})
	}
	res, nums, err := s.space.ReserveInit(ac.User, decls)
	if err != nil {
		s.writeSpaceRefusal(w, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"session_id": res.ID,
		"numbers":    nums,
	})
}

type reserveDropReq struct {
	SessionID string `json:"session_id"`
	Target    string `json:"target"`
}

// handleSpaceReserveDrop releases ONE declared file of a
// reservation (rc3, rc2 incremental review item 2): the
// reservation model always settled per file (Landed / Dropped),
// but the only release paths for a file that never started were
// whole-session abort (which also kills its in-flight siblings)
// or idle expiry. The queue calls this when an item holding a
// declaration fails before it ever got an upload session, so its
// bytes stop counting against everyone else immediately.
func (s *Server) handleSpaceReserveDrop(w http.ResponseWriter, r *http.Request) {
	ac, ok := s.guardWrite(w, r)
	if !ok {
		return
	}
	var req reserveDropReq
	if err := json.NewDecoder(io.LimitReader(r.Body, 1<<20)).Decode(&req); err != nil {
		writeJSONError(w, http.StatusBadRequest, "请求体不是合法 JSON")
		return
	}
	res, ok := s.space.Get(req.SessionID)
	if !ok {
		writeJSONError(w, http.StatusNotFound, "预留会话不存在或已过期")
		return
	}
	if res.Owner != ac.User && !ac.IsAdmin() {
		writeJSONError(w, http.StatusForbidden, "只能释放自己的预留")
		return
	}
	s.space.Dropped(req.SessionID, req.Target)
	writeJSON(w, http.StatusOK, map[string]any{"dropped": req.Target})
}

type reserveTouchReq struct {
	SessionID string `json:"session_id"`
}

// handleSpaceReserveTouch records progress on a reservation
// without byte transfer (rc3, rc2 incremental review
// item 1): §14.3 expiry is renewed by ANY progress in the
// session — chunk arrivals already Touch via the upload's
// SpaceID, and the queue pings this while it hashes a file
// client-side (the hash is real progress toward the upload but
// produces no server traffic, so without this the reservation
// could idle out from under a long hash).
func (s *Server) handleSpaceReserveTouch(w http.ResponseWriter, r *http.Request) {
	ac, ok := s.guardWrite(w, r)
	if !ok {
		return
	}
	var req reserveTouchReq
	if err := json.NewDecoder(io.LimitReader(r.Body, 1<<20)).Decode(&req); err != nil {
		writeJSONError(w, http.StatusBadRequest, "请求体不是合法 JSON")
		return
	}
	res, ok := s.space.Get(req.SessionID)
	if !ok {
		writeJSONError(w, http.StatusNotFound, "预留会话不存在或已过期")
		return
	}
	if res.Owner != ac.User && !ac.IsAdmin() {
		writeJSONError(w, http.StatusForbidden, "只能续期自己的预留")
		return
	}
	s.space.Touch(req.SessionID)
	writeJSON(w, http.StatusOK, map[string]any{"touched": req.SessionID})
}

type reserveAbortReq struct {
	SessionID string `json:"session_id"`
}

// handleSpaceReserveAbort releases a reservation and aborts the
// upload sessions it still holds (§14.3).
func (s *Server) handleSpaceReserveAbort(w http.ResponseWriter, r *http.Request) {
	ac, ok := s.guardWrite(w, r)
	if !ok {
		return
	}
	var req reserveAbortReq
	if err := json.NewDecoder(io.LimitReader(r.Body, 1<<20)).Decode(&req); err != nil {
		writeJSONError(w, http.StatusBadRequest, "请求体不是合法 JSON")
		return
	}
	res, ok := s.space.Get(req.SessionID)
	if !ok {
		writeJSONError(w, http.StatusNotFound, "预留会话不存在或已过期")
		return
	}
	if res.Owner != ac.User && !ac.IsAdmin() {
		writeJSONError(w, http.StatusForbidden, "只能中止自己的预留会话")
		return
	}
	released := s.space.AbortReservation(req.SessionID)
	s.uploads.AbortBySpaceID(req.SessionID)
	writeJSON(w, http.StatusOK, map[string]any{"released": released})
}

// layersUnderBatch lists the type-layer rels present under a batch.
func (s *Server) layersUnderBatch(batchRel string) []string {
	abs, _, _, err := s.resolveRel(batchRel)
	if err != nil {
		return nil
	}
	des, err := os.ReadDir(abs)
	if err != nil {
		return nil
	}
	var out []string
	for _, de := range des {
		if de.IsDir() && !strings.HasPrefix(de.Name(), ".") {
			out = append(out, batchRel+"/"+de.Name())
		}
	}
	return out
}

// layersUnderScope lists the type-layer rels at or below scope
// (a project, batch or layer rel), by on-disk enumeration.
func (s *Server) layersUnderScope(scope string) []string {
	segs, err := store.SplitRel(scope)
	if err != nil {
		return nil
	}
	switch len(segs) {
	case 3:
		return []string{scope}
	case 2:
		return s.layersUnderBatch(scope)
	case 1:
		var out []string
		for _, b := range s.batchesUnderProject(scope) {
			out = append(out, s.layersUnderBatch(b)...)
		}
		return out
	}
	return nil
}

// batchesUnderProject lists the batch rels directly under a
// project rel, by on-disk enumeration.
func (s *Server) batchesUnderProject(projectRel string) []string {
	abs, _, _, err := s.resolveRel(projectRel)
	if err != nil {
		return nil
	}
	des, err := os.ReadDir(abs)
	if err != nil {
		return nil
	}
	var out []string
	for _, de := range des {
		if de.IsDir() && !strings.HasPrefix(de.Name(), ".") {
			out = append(out, projectRel+"/"+de.Name())
		}
	}
	return out
}

// deleteBlockersList returns EVERY refusal reason for a §14.4
// deletion of scope (project, batch or layer rel) — the S5-2
// preview form (挡删原因列表， empty =
// deletable). The ONLY blocker classes are a non-terminal task,
// a seal in progress, or a live upload session/reservation
// pointing at the scope.
func (s *Server) deleteBlockersList(scope string) []deleteBlocker {
	out := []deleteBlocker{}
	if id, ok := s.ops.ActiveTaskUnder(scope); ok {
		out = append(out, deleteBlocker{Code: blockerDeleteBlock, Text: "存在进行中的任务（" + id + "），请等任务结束后再删除"})
	}
	if task, ok := s.jfrog.HasActiveFor(scope); ok {
		out = append(out, deleteBlocker{Code: blockerDeleteBlock, Text: "存在未结束的 JFrog 上传任务（状态 " + task.State + "），任务结束前不能删除"})
	}
	if s.space.ActiveForPrefix(scope) {
		out = append(out, deleteBlocker{Code: blockerDeleteBlock, Text: "存在指向该范围的进行中上传会话，请先完成或中止上传"})
	}
	for _, lrel := range s.layersUnderScope(scope) {
		if s.seals.LayerStatus(lrel).State == seal.StateSealing {
			out = append(out, deleteBlocker{Code: blockerDeleteBlock, Text: "类型层 " + lrel + " 正在封版中，封版结束前不能删除"})
		}
	}
	return out
}

// deleteBlockers returns the first refusal reason, or "" — the
// single-string form the delete endpoints answer with.
func (s *Server) deleteBlockers(scope string) string {
	if list := s.deleteBlockersList(scope); len(list) > 0 {
		return list[0].Text
	}
	return ""
}

// moveBatchOrLayerToTrash performs the §14.4 deletion of one
// project, batch or type layer inside the lock manager's
// critical section: mark deleting → walk size → rename into
// trash → void seal records → filemeta follows → archive record
// → usage drops. Sealed layers do NOT block (the sealed-layer
// exception, extended to whole projects by item
// 2); their seal records are voided and a restore brings the
// layers back unsealed. Deleting a project deletes every batch
// under it in the same move.
func (s *Server) moveBatchOrLayerToTrash(ac *authContext, ip, scope, kind string) error {
	if !s.trashSameVolume {
		return errString("回收区与存储根不在同一卷，删除功能已禁用（请联系管理员检查部署）")
	}
	release, err := s.ops.BeginOp(scope, "space-delete")
	if err != nil {
		return errString("该范围有其他操作进行中，请稍后再试")
	}
	defer release()
	return s.moveToTrashUnderOp(ac, ip, scope, kind)
}

// moveToTrashUnderOp is the move itself; the caller must already
// hold BeginOp(scope, "space-delete") (the wrapper above, or the
// multi-batch delete holding one op per selected batch). The
// blocker judgment is re-run HERE, inside that critical section
// (confirmation item 5-1②): judgment and directory move
// share one critical section, so a task, upload session or seal
// starting between the handler's pre-flight check and the move
// is seen by this re-judgment (and BeginOp itself refuses while
// a non-terminal task or a covering op exists). The judgment's
// coverage for a project scope is the whole subtree: ops tasks
// and JFrog tasks registered under any batch/layer below it,
// live upload reservations targeting anywhere below it, and the
// sealing state of every type layer under it (layersUnderScope
// enumerates them all from disk).
//
// Audit and quota discipline of the move phase (closing
// confirmation, 0.8.2): every scope actually moved is audited
// once at its own scope (删除批次/类型层/项目）, a project move
// additionally audits one 删除批次 line per batch under it, and
// a move-phase failure (legacy-release abort, trash-move error)
// audits a 失败 line for the scope. The space counters drop
// exactly the scopes that were moved — per batch, with that
// batch's own walked size — and a failed move drops nothing.
func (s *Server) moveToTrashUnderOp(ac *authContext, ip, scope, kind string) error {
	abs, _, _, err := s.resolveRel(scope)
	if err != nil {
		return err
	}
	if blockers := s.deleteBlockersList(scope); len(blockers) > 0 {
		return errString(blockers[0].Text)
	}
	// Deleting-marking is per batch: a layer marks its own batch,
	// a project marks every batch under it.
	marked := []string{}
	switch kind {
	case "layer":
		marked = append(marked, space.BatchOf(scope))
	case "batch":
		marked = append(marked, scope)
	case "project":
		marked = append(marked, s.batchesUnderProject(scope)...)
	}
	for _, b := range marked {
		s.space.MarkDeleting(b)
	}
	defer func() {
		for _, b := range marked {
			s.space.UnmarkDeleting(b)
		}
	}()

	// Sixth item (M3 review — deferral not accepted): v1
	// legacy seals under the scope are voided in the SAME
	// processing, reusing the one-click legacy release (record
	// unsealed, on-disk manifest archived out, history event), so a
	// restored tree comes back clean — unsealed, no legacy markers,
	// directly re-sealable. The releases must run while the folders
	// still resolve (before the move below); a folder that cannot
	// be released aborts the deletion, so "deleted" always implies
	// "no live legacy seals left under it".
	op := ac.Operator(ip)
	scopeLayers := s.layersUnderScope(scope)
	releasedCount := 0
	for _, lrel := range scopeLayers {
		released, failed := s.seals.ReleaseAllLegacyBy(lrel, op)
		if len(failed) > 0 {
			names := make([]string, 0, len(failed))
			for name := range failed {
				names = append(names, name)
			}
			sort.Strings(names)
			msg := "旧版封版解除失败（" + strings.Join(names, "、") + "），删除已中止"
			s.auditOp(ac.User, ip, "删除"+kindName(kind), scope, "失败："+msg)
			return errString(msg)
		}
		if len(released) > 0 {
			releasedCount += len(released)
			s.auditOp(ac.User, ip, "旧版封版随删除作废", lrel,
				fmt.Sprintf("成功（随%s删除一并解除 %d 个旧版封版）", kindName(kind), len(released)))
		}
	}

	// Per-batch sizes for the usage drop (a project delete drops
	// every batch counter with its own walked size).
	batchSizes := map[string]int64{}
	if kind == "project" {
		for _, b := range marked {
			if babs, _, _, berr := s.resolveRel(b); berr == nil {
				batchSizes[b], _ = dirSize(babs)
			}
		}
	}
	size, _ := dirSize(abs)
	dst, err := s.trashMove(abs, scope)
	if err != nil {
		// The legacy releases above are NOT rolled back when the
		// move fails (they are audited, history-kept one-click
		// releases); the error must say so, or the admin is left
		// believing nothing happened (M3 incremental item).
		msg := "移入回收区失败: " + err.Error()
		if releasedCount > 0 {
			msg = fmt.Sprintf("移入回收区失败: %s（其下 %d 个旧版封版已经解除）",
				err.Error(), releasedCount)
		}
		s.auditOp(ac.User, ip, "删除"+kindName(kind), scope, "失败："+msg)
		return errString(msg)
	}
	sess := trashSessionOf(s.trashDir, dst)
	// Void the seal records of every layer in scope (they stop
	// being effective now; history is kept, §14.4).
	layers := []string{}
	if kind == "layer" {
		layers = append(layers, scope)
	} else {
		// The directories are gone; enumerate layers from the trash
		// copy instead (one level for a batch, two for a project).
		if tdes, derr := os.ReadDir(dst); derr == nil {
			for _, de := range tdes {
				if !de.IsDir() {
					continue
				}
				if kind == "batch" {
					layers = append(layers, scope+"/"+de.Name())
					continue
				}
				sub, serr := os.ReadDir(filepath.Join(dst, de.Name()))
				if serr != nil {
					continue
				}
				for _, sde := range sub {
					if sde.IsDir() {
						layers = append(layers, scope+"/"+de.Name()+"/"+sde.Name())
					}
				}
			}
		}
	}
	for _, lrel := range layers {
		_ = s.seals.VoidLayer(lrel, ac.Operator(ip), "随"+kindName(kind)+"删除而失效")
	}
	_ = s.filemeta.ToTrash(sess, scope)
	s.trashIdx.record(sess, scope, op)
	switch kind {
	case "batch":
		s.space.DropBatch(scope, size)
	case "project":
		for _, b := range marked {
			s.space.DropBatch(b, batchSizes[b])
		}
	default:
		s.space.AddUsage(scope, -size)
	}
	_ = s.space.AddArchive(space.Archive{
		Kind: kind, Rel: scope, TrashSession: sess, Size: size,
		DeletedAt: time.Now(), DeletedBy: ac.Operator(ip),
	})
	// A project move is one directory move, but every batch
	// under it has its own move result: audit each batch
	// individually as well as the project scope itself
	// (closing confirmation, 0.8.2).
	if kind == "project" {
		for _, b := range marked {
			s.auditOp(ac.User, ip, "删除批次", b, "成功（随项目删除，已移入回收区）")
		}
	}
	s.auditOp(ac.User, ip, "删除"+kindName(kind), scope, "成功（已移入回收区）")
	return nil
}

func kindName(kind string) string {
	switch kind {
	case "layer":
		return "类型层"
	case "project":
		return "项目"
	}
	return "批次"
}

type errString string

func (e errString) Error() string { return string(e) }

// trashSessionOf extracts the trash session folder name from a
// path produced by upload.MoveToTrash.
func trashSessionOf(trashDir, dst string) string {
	rel, err := filepath.Rel(trashDir, dst)
	if err != nil {
		return ""
	}
	return strings.Split(filepath.ToSlash(rel), "/")[0]
}

type deleteBatchesReq struct {
	Batches []string `json:"batches"`
	Confirm string   `json:"confirm"`
}

// batchBlockedItem is one refused row of a batch_blocked
// response: the selected batch, its first refusal reason
// (reason, kept for the original consumers), the stable code
// of that first reason and the FULL blocker list — the same
// {code, text} shape the delete preview rows carry (S5-6:
// refusals are named by specific codes; 0.8.2 UI p3
// integration, report item N1).
type batchBlockedItem struct {
	Path     string          `json:"path"`
	Reason   string          `json:"reason"`
	Code     string          `json:"code"`
	Blockers []deleteBlocker `json:"blockers"`
}

// blockedItemFromList builds one batchBlockedItem from a full
// blocker list (first entry supplies reason + code).
func blockedItemFromList(path string, list []deleteBlocker) batchBlockedItem {
	return batchBlockedItem{
		Path:     path,
		Reason:   list[0].Text,
		Code:     list[0].Code,
		Blockers: list,
	}
}

// writeBatchBlocked answers a whole-batch refusal:
// 409 with the batch_blocked code and the blocked
// list; nothing was deleted.
func writeBatchBlocked(w http.ResponseWriter, blocked []batchBlockedItem) {
	writeJSON(w, http.StatusConflict, map[string]any{
		"code":    "batch_blocked",
		"error":   fmt.Sprintf("所选批次中有 %d 个当前不可删除，整批未删除（请去掉受阻项后重新确认）", len(blocked)),
		"blocked": blocked,
	})
}

// handleSpaceDeleteBatches is the §14.4 multi-select batch
// delete: heavy confirmation (one batch → type the batch name;
// several → type 「删除」), then WHOLE-BATCH semantics
// (overturning the S5-3 per-item semantics): the
// handler takes the lock manager's op for EVERY selected batch,
// re-judges every selection inside that one critical section,
// and if ANY item is blocked the whole batch is refused —
// nothing is deleted (409 batch_blocked with the blocked list).
// Only when every item passes does the move phase run, each
// move still re-judging inside its own critical section
// (moveToTrashUnderOp). A hard failure mid-move (I/O, legacy
// release) is reported per item in results; the all-or-nothing
// guarantee covers blocker state, which is fully judged before
// the first move.
func (s *Server) handleSpaceDeleteBatches(w http.ResponseWriter, r *http.Request) {
	ac, ok := s.guardWrite(w, r)
	if !ok {
		return
	}
	// Overall design v1.5: entries that make version content
	// change or disappear are system-admin only.
	if !s.requireAdmin(w, r, ac) {
		return
	}
	var req deleteBatchesReq
	if err := json.NewDecoder(io.LimitReader(r.Body, 1<<20)).Decode(&req); err != nil {
		writeJSONError(w, http.StatusBadRequest, "请求体不是合法 JSON")
		return
	}
	if len(req.Batches) == 0 {
		writeJSONError(w, http.StatusBadRequest, "未选择批次")
		return
	}
	// Heavy confirmation (§14.4).
	if len(req.Batches) == 1 {
		if req.Confirm != baseName(req.Batches[0]) {
			writeCodedError(w, http.StatusBadRequest, "confirm_mismatch", "重确认不符：删除单个批次需输入批次名", "")
			return
		}
	} else if req.Confirm != "删除" {
		writeCodedError(w, http.StatusBadRequest, "confirm_mismatch", "重确认不符：删除多个批次需输入「删除」", "")
		return
	}
	if !s.trashSameVolume {
		writeJSONError(w, http.StatusInternalServerError, "回收区与存储根不在同一卷，删除功能已禁用（请联系管理员检查部署）")
		return
	}
	// Validate + dedupe the selection (request order kept).
	seen := map[string]bool{}
	batches := make([]string, 0, len(req.Batches))
	var blocked []batchBlockedItem
	for _, b := range req.Batches {
		if seen[b] {
			continue
		}
		seen[b] = true
		segs, err := store.SplitRel(b)
		if err != nil || len(segs) != 2 || store.IsHidden(segs) {
			blocked = append(blocked, batchBlockedItem{
				Path:     b,
				Reason:   "批次路径不合法",
				Code:     blockerBadRequest,
				Blockers: []deleteBlocker{{Code: blockerBadRequest, Text: "批次路径不合法"}},
			})
			continue
		}
		batches = append(batches, b)
	}
	// Take one op per selected batch and hold them all: the
	// re-judgment below and every move run inside this single
	// critical section (no task or covering op can start under
	// any selected batch in between).
	releases := make([]func(), 0, len(batches))
	releaseAll := func() {
		for _, rel := range releases {
			rel()
		}
	}
	for _, b := range batches {
		release, err := s.ops.BeginOp(b, "space-delete")
		if err != nil {
			if list := s.deleteBlockersList(b); len(list) > 0 {
				blocked = append(blocked, blockedItemFromList(b, list))
			} else {
				// The op lock itself is held by another
				// operation but no §14.4 blocker class
				// currently names it: report it under the
				// delete_blocked code with the busy text.
				text := "该批次有其他操作进行中，请稍后再试"
				blocked = append(blocked, batchBlockedItem{
					Path:     b,
					Reason:   text,
					Code:     blockerDeleteBlock,
					Blockers: []deleteBlocker{{Code: blockerDeleteBlock, Text: text}},
				})
			}
			continue
		}
		releases = append(releases, release)
	}
	if len(blocked) > 0 {
		releaseAll()
		writeBatchBlocked(w, blocked)
		return
	}
	defer releaseAll()
	// Re-judge EVERY selected batch inside the critical section:
	// any blocked item refuses the whole batch, deleting nothing.
	for _, b := range batches {
		if list := s.deleteBlockersList(b); len(list) > 0 {
			blocked = append(blocked, blockedItemFromList(b, list))
		}
	}
	if len(blocked) > 0 {
		writeBatchBlocked(w, blocked)
		return
	}
	ip := clientIP(r)
	results := map[string]string{}
	for _, b := range batches {
		if err := s.moveToTrashUnderOp(ac, ip, b, "batch"); err != nil {
			results[b] = err.Error()
			continue
		}
		results[b] = "ok"
	}
	writeJSON(w, http.StatusOK, map[string]any{"results": results})
}

type deleteLayerReq struct {
	Path    string `json:"path"`
	Confirm string `json:"confirm"`
}

// handleSpaceDeleteLayer deletes ONE type layer (the sealed-layer
// exception applies to sealed layers too; heavy confirmation =
// type the layer/type name).
func (s *Server) handleSpaceDeleteLayer(w http.ResponseWriter, r *http.Request) {
	ac, ok := s.guardWrite(w, r)
	if !ok {
		return
	}
	// Overall design v1.5: entries that make version content
	// change or disappear are system-admin only.
	if !s.requireAdmin(w, r, ac) {
		return
	}
	var req deleteLayerReq
	if err := json.NewDecoder(io.LimitReader(r.Body, 1<<20)).Decode(&req); err != nil {
		writeJSONError(w, http.StatusBadRequest, "请求体不是合法 JSON")
		return
	}
	segs, err := store.SplitRel(req.Path)
	if err != nil || len(segs) != 3 || store.IsHidden(segs) {
		writeJSONError(w, http.StatusBadRequest, "类型层路径不合法")
		return
	}
	if req.Confirm != segs[2] {
		writeCodedError(w, http.StatusBadRequest, "confirm_mismatch", "重确认不符：需输入类型层名", "")
		return
	}
	if reason := s.deleteBlockers(req.Path); reason != "" {
		writeCodedError(w, http.StatusConflict, "delete_blocked", reason, "")
		return
	}
	if err := s.moveBatchOrLayerToTrash(ac, clientIP(r), req.Path, "layer"); err != nil {
		writeCodedError(w, http.StatusConflict, "delete_blocked", err.Error(), "")
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"deleted": req.Path, "trashed": true})
}

// handleSpaceDeleteProject deletes ONE whole project (0.8.2):
// the §14.4 whole-scope exception
// applies to projects exactly like batches and layers — sealed
// layers inside do not block, their records are archived — and
// every batch under the project goes with it. Heavy
// confirmation = type the project name.
func (s *Server) handleSpaceDeleteProject(w http.ResponseWriter, r *http.Request) {
	ac, ok := s.guardWrite(w, r)
	if !ok {
		return
	}
	// Overall design v1.5: entries that make version content
	// change or disappear are system-admin only.
	if !s.requireAdmin(w, r, ac) {
		return
	}
	var req deleteLayerReq
	if err := json.NewDecoder(io.LimitReader(r.Body, 1<<20)).Decode(&req); err != nil {
		writeJSONError(w, http.StatusBadRequest, "请求体不是合法 JSON")
		return
	}
	segs, err := store.SplitRel(req.Path)
	if err != nil || len(segs) != 1 || store.IsHidden(segs) {
		writeJSONError(w, http.StatusBadRequest, "项目路径不合法")
		return
	}
	if req.Confirm != segs[0] {
		writeCodedError(w, http.StatusBadRequest, "confirm_mismatch", "重确认不符：需输入项目名", "")
		return
	}
	if reason := s.deleteBlockers(req.Path); reason != "" {
		writeCodedError(w, http.StatusConflict, "delete_blocked", reason, "")
		return
	}
	if err := s.moveBatchOrLayerToTrash(ac, clientIP(r), req.Path, "project"); err != nil {
		writeCodedError(w, http.StatusConflict, "delete_blocked", err.Error(), "")
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"deleted": req.Path, "trashed": true})
}

// deletePreviewBatch is one selected batch's F4 preview row: the
// on-disk size (live GB readout), the type layers it contains,
// and the §14.4 blocker if deletion is currently refused. The
// S5-2 unified fields ride along: confirm
// name/type, sealed-layer count, the full blocker list,
// retention window and restore note — the dialog computes
// nothing itself.
type deletePreviewBatch struct {
	Rel       string   `json:"rel"`
	SizeBytes int64    `json:"size_bytes"`
	Layers    []string `json:"layers"`
	Blocker   string   `json:"blocker,omitempty"`

	Name               string          `json:"name"`
	Type               string          `json:"type"`
	SealedLayers       int             `json:"sealed_layers"`
	Blockers           []deleteBlocker `json:"blockers"`
	TrashRetentionDays int             `json:"trash_retention_days"`
	RestoreNote        string          `json:"restore_note"`
	RemoteNote         string          `json:"remote_note"`
}

// handleSpaceDeletePreview is the F4 (0.8.2) pre-flight
// for the §14.4 multi-select batch cleanup: per-batch size,
// layers and blockers plus the total and the quota, so the UI can
// show the live GB readout and the C6 copy ("删除后可释放上限额度
// X GB；磁盘空间要清空回收区后才释放" + "JFrog 上已上传的内容不
// 受影响") BEFORE the heavy confirmation. Read-only: it deletes
// nothing and reuses the same deleteBlockers as the delete
// endpoint, so a preview and the delete agree on refusals.
// Entries may also be type-layer (3-segment) or project
// (1-segment) rels — the row type follows the path shape and the
// same fields are served — so the layer delete previews before
// its confirmation on the same terms as the batch flow (0.8.2
// UI p3 integration, report item N5).
func (s *Server) handleSpaceDeletePreview(w http.ResponseWriter, r *http.Request) {
	ac, ok := s.guardWrite(w, r)
	if !ok {
		return
	}
	if !s.requireAdmin(w, r, ac) {
		return
	}
	var req deleteBatchesReq
	if err := json.NewDecoder(io.LimitReader(r.Body, 1<<20)).Decode(&req); err != nil {
		writeJSONError(w, http.StatusBadRequest, "请求体不是合法 JSON")
		return
	}
	if len(req.Batches) == 0 {
		writeJSONError(w, http.StatusBadRequest, "未选择批次")
		return
	}
	nums := s.space.Numbers()
	out := make([]deletePreviewBatch, 0, len(req.Batches))
	var deletable int64
	for _, b := range req.Batches {
		pb := deletePreviewBatch{Rel: b, Layers: []string{}}
		segs, err := store.SplitRel(b)
		// The row's type follows the path shape (0.8.2 UI p3
		// integration: the preview covers every §14.4 scope,
		// not only batches — a layer or project row is built
		// with the same fields so the space page's layer
		// delete can preview before its confirmation, exactly
		// like the batch flow).
		var typ string
		if err == nil && !store.IsHidden(segs) {
			switch len(segs) {
			case 1:
				typ = "项目"
			case 2:
				typ = "批次"
			case 3:
				typ = "类型层"
			}
		}
		if typ == "" {
			pb.Blocker = "路径不合法"
			pb.Blockers = []deleteBlocker{{Code: blockerBadRequest, Text: pb.Blocker}}
			out = append(out, pb)
			continue
		}
		if abs, _, _, rerr := s.resolveRel(b); rerr == nil {
			if size, serr := dirSize(abs); serr == nil {
				pb.SizeBytes = size
			}
		}
		pb.Layers = s.layersUnderScope(b)
		if pb.Layers == nil {
			pb.Layers = []string{}
		}
		pb.Blockers = s.deleteBlockersList(b)
		pb.Blocker = s.deleteBlockers(b)
		pb.Name = baseName(b)
		pb.Type = typ
		pb.SealedLayers = s.sealedLayersIn(b)
		pb.TrashRetentionDays = s.cfg.Storage.TrashRetentionDays
		pb.RestoreNote = restoreNoteFor(typ, pb.SealedLayers)
		pb.RemoteNote = "本地删除不影响 JFrog 上已上传的内容"
		if len(pb.Blockers) == 0 {
			deletable += pb.SizeBytes
		}
		out = append(out, pb)
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"batches": out,
		// the headline total counts ONLY deletable
		// items — with whole-batch refusal the releasable figure
		// the dialog promises must equal what a successful
		// delete actually frees (blocked rows keep their own
		// size_bytes for display but stay out of the total).
		"total_bytes": deletable,
		"quota_bytes": nums.Limit,
		"quota_set":   nums.LimitSet,
		// S5-2: current usage and the usage after deleting the
		// unblocked selection (blocked rows excluded).
		"used_bytes": nums.Used, "used_after_bytes": nums.Used - deletable,
	})
}
