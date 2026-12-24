package web

// Unified delete preview (0.8.2, / S5-2):
// every delete confirmation dialog is fed by ONE server-side
// preview carrying everything the dialog shows — the frontend
// displays, it never computes:
//
//	name               the exact string the user must type
//	type               文件 | 文件夹 | 版本文件夹 | 类型层 | 批次 | 项目
//	file_count         regular files under the target
//	total_size         their logical total size in bytes
//	sealed_layers      sealed type layers inside the scope
//	blockers           every refusal reason; empty = deletable
//	trash_retention_days  the trash retention window
//	restore_note       the state a restore would bring back
//	remote_note        local deletion never touches JFrog
//
// The three prepare/preview endpoints (version delete prepare,
// fs delete prepare, space delete preview) all build on
// buildDeletePreview; the delete endpoints re-judge everything
// at execution time, so a stale preview can never authorize a
// delete the live state would refuse.

import (
	"context"
	"net/http"
	"strings"

	"version-relay/internal/seal"
	"version-relay/internal/store"
)

// deleteBlocker is one refusal reason in a delete preview
// (0.8.2 confirmation batch, walkthrough item 4-1): the
// frontend branches on Code — a stable code from the §0.2
// registry (errcodes.go), the same code the real delete answers
// for that refusal class — and displays Text verbatim.
type deleteBlocker struct {
	Code string `json:"code"`
	Text string `json:"text"`
}

// Blocker codes by refusal class (registry-consistent):
//   - frozen governing layer / own seal → "sealed" (403), the
//     code handleDelete and refuseIfLayerFrozen answer;
//   - non-terminal task, seal in progress, live upload
//     session/reservation → "delete_blocked" (409), the code
//     the §14.4 delete endpoints answer;
//   - malformed path → "bad_request" (400).
const (
	blockerSealed       = "sealed"
	blockerDeleteBlock  = "delete_blocked"
	blockerBadRequest   = "bad_request"
	blockerTextFrozenV  = "所在类型层已封版（或封版中/封版异常），层内内容不能单独删除；请先整层解封"
	blockerTextFrozenFS = "所在类型层已封版（或封版中/封版异常），禁止删除；请先整层解封"
)

// deletePreview is the shared confirmation payload. The JSON
// field set is contract §5 / §2.3 / §3.2's field table.
type deletePreview struct {
	Name               string          `json:"name"`
	Type               string          `json:"type"`
	FileCount          int             `json:"file_count"`
	TotalSize          int64           `json:"total_size"`
	SealedLayers       int             `json:"sealed_layers"`
	Blockers           []deleteBlocker `json:"blockers"`
	TrashRetentionDays int             `json:"trash_retention_days"`
	RestoreNote        string          `json:"restore_note"`
	RemoteNote         string          `json:"remote_note"`
	// ResealNote (redesign v2 D7): set for a version folder in a
	// sealed layer — the delete runs 删除解封 → 移入回收区 → 重新封版
	// itself, and the dialog says so. Since 0.9.1 it also explains a
	// delete inside an open unseal window.
	ResealNote string `json:"reseal_note,omitempty"`
}

// deleteTypeOf classifies a delete target for the dialog.
func deleteTypeOf(rel string, isDir bool) string {
	if !isDir {
		return "文件"
	}
	switch len(strings.Split(rel, "/")) {
	case 1:
		return "项目"
	case 2:
		return "批次"
	case 3:
		return "类型层"
	case 4:
		return "版本文件夹"
	}
	return "文件夹"
}

// deleteBlockersFor assembles the blocker list for one target by
// its class: §14.4 scopes (project/batch/layer) use the shared
// three-class list; a version folder adds its own seal and its
// governing layer's freeze; files/folders add the freeze, task
// and routing rules the fs delete enforces.
//
// Redesign v2 (D1): a version folder's list ALSO carries the 删除守卫
// class (正在发布; since 12-20 nothing about JFrog or 已上生产) — the
// very checks handleDelete runs — so the confirmation dialog shows
// every refusal up front and the delete never refuses something the
// preview called deletable. handleDelete re-judges with this same
// function (deleteGuardBlockers), not a second rule set.
func (s *Server) deleteBlockersFor(ctx context.Context, rel string, isDir bool) []deleteBlocker {
	out := []deleteBlocker{}
	segs, err := store.SplitRel(rel)
	if err != nil {
		return []deleteBlocker{{Code: blockerBadRequest, Text: "路径不合法"}}
	}
	depth := len(segs)
	switch {
	case isDir && depth <= 3:
		// §14.4 whole-scope deletion.
		return s.deleteBlockersList(rel)
	case isDir && depth == 4:
		guard, _ := s.deleteGuardBlockers(rel)
		return append(s.versionBaseBlockers(rel), guard...)
	default:
		// Plain file or deeper folder (fs delete routing).
		if why := s.seals.WindowRefusal(rel); why != "" {
			out = append(out, deleteBlocker{Code: blockerSealed, Text: why + "，禁止删除"})
		} else if layer, ok := seal.GoverningLayer(rel); ok && s.seals.LayerFrozen(layer) {
			out = append(out, deleteBlocker{Code: blockerSealed, Text: blockerTextFrozenFS})
		}
		if task, ok := s.jfrog.HasActiveFor(rel); ok {
			out = append(out, deleteBlocker{Code: blockerDeleteBlock, Text: "存在未结束的 JFrog 上传任务（状态 " + task.State + "），任务结束前不能删除"})
		}
		if id, busy := s.ops.ActiveTaskUnder(rel); busy {
			out = append(out, deleteBlocker{Code: blockerDeleteBlock, Text: "该路径有进行中的任务（" + id + "），请等任务结束后再删除"})
		}
		return out
	}
}

// sealedLayersIn counts sealed type layers at or below rel
// (layersUnderScope includes the layer itself for a layer rel).
func (s *Server) sealedLayersIn(rel string) int {
	n := 0
	for _, lrel := range s.layersUnderScope(rel) {
		if s.seals.LayerStatus(lrel).State == seal.StateSealed {
			n++
		}
	}
	return n
}

// restoreNoteFor phrases the post-restore state for the dialog.
func restoreNoteFor(typ string, sealedLayers int) string {
	switch typ {
	case "类型层":
		return "恢复后回到原位置，类型层为未封版（封版记录保留在历史中）"
	case "批次", "项目":
		if sealedLayers > 0 {
			return "恢复后回到原位置，其下类型层为未封版（封版记录保留在历史中）"
		}
		return "恢复后回到原位置"
	}
	return "恢复后回到原位置"
}

// buildDeletePreview computes the unified preview for rel. The
// caller has already validated the path shape; a resolution
// failure is returned as err.
func (s *Server) buildDeletePreview(ctx context.Context, rel string) (deletePreview, error) {
	_, fi, _, err := s.resolveRel(rel)
	if err != nil {
		return deletePreview{}, err
	}
	isDir := fi.IsDir()
	count, size := 1, fi.Size()
	if isDir {
		_, c, sz, ierr := s.fsDeleteInfo(rel)
		if ierr != nil {
			return deletePreview{}, ierr
		}
		count, size = c, sz
	}
	typ := deleteTypeOf(rel, isDir)
	sealed := s.sealedLayersIn(rel)
	resealNote := ""
	if layer, ok := seal.GoverningLayer(rel); ok && isDir && typ == "版本文件夹" && s.sealedOneStep(layer) {
		resealNote = resealNoteText
		if lr := s.seals.LayerRecordOf(layer); lr != nil && len(lr.Folders) == 1 && lr.Folders[0].Name == baseName(rel) {
			resealNote = resealLastNoteText
		}
	}
	restoreNote := restoreNoteFor(typ, sealed)
	if isDir && s.seals.LockedInWindow(rel) {
		layer, _ := seal.GoverningLayer(rel)
		resealNote = windowDeleteNoteText
		if s.seals.UnsealModeOf(layer) == seal.UnsealDelete {
			resealNote = deleteWindowNoteText
		}
		restoreNote = "重新封版前恢复，会回到原位置并重新锁定"
	}
	return deletePreview{
		ResealNote:         resealNote,
		Name:               baseName(rel),
		Type:               typ,
		FileCount:          count,
		TotalSize:          size,
		SealedLayers:       sealed,
		Blockers:           s.deleteBlockersFor(ctx, rel, isDir),
		TrashRetentionDays: s.cfg.Storage.TrashRetentionDays,
		RestoreNote:        restoreNote,
		RemoteNote:         "本地删除不影响 JFrog 上已上传的内容",
	}, nil
}

// deleteGuardBlockers runs the 删除守卫 (deleteguard.go) for one version
// folder and returns its refusal as a blocker (none when it passes),
// plus the guard's audit note. The blocker code is the guard's own
// code (publishing), the same code the delete answers.
func (s *Server) deleteGuardBlockers(verRel string) ([]deleteBlocker, string) {
	layerRel, ok := seal.GoverningLayer(verRel)
	if !ok || layerRel == "" {
		return nil, ""
	}
	st, code, msg, note := s.deleteGuard(layerRel)
	if st == http.StatusOK {
		return nil, note
	}
	return []deleteBlocker{{Code: code, Text: msg}}, note
}

// blockerStatus is the HTTP status a delete answers for a blocker
// class, so the delete and its preview speak the same codes.
func blockerStatus(code string) int {
	switch code {
	case blockerSealed:
		return http.StatusForbidden
	case blockerBadRequest:
		return http.StatusBadRequest
	}
	return http.StatusConflict
}

// versionBaseBlockers is a version folder's local refusal set — legacy
// seal, open-unseal-window lock, governing-layer freeze, live tasks
// (the §2.3 classes). It must stay a superset of refuseIfLayerFrozen. The
// frozen-layer single-item class (4-1) is here and in the fs branch of
// deleteBlockersFor: an item inside a sealed / sealing / abnormal layer
// can never be deleted alone (only via the delete unseal window or the
// whole-layer §14.4 exception), with the "sealed" code the delete
// answers (403).
func (s *Server) versionBaseBlockers(rel string) []deleteBlocker {
	out := []deleteBlocker{}
	if s.seals.Status(rel).Sealed {
		out = append(out, deleteBlocker{Code: blockerSealed, Text: "该版本已封版，禁止删除；如确需删除请先解封"})
	}
	layer, _ := seal.GoverningLayer(rel)
	if why := s.seals.Held(layer); why != "" {
		out = append(out, deleteBlocker{Code: blockerDeleteBlock, Text: why})
	} else if s.seals.LockedInWindow(rel) {
		// 0.9.1: a version an open unseal window keeps locked is no
		// blocker either — the delete takes just this folder out of
		// the window's baseline (window_delete.go).
	} else if why := s.seals.WindowRefusal(rel); why != "" {
		out = append(out, deleteBlocker{Code: blockerSealed, Text: why + "，禁止删除"})
	} else if layer, ok := seal.GoverningLayer(rel); ok && s.seals.LayerFrozen(layer) && !s.sealedOneStep(layer) {
		// Redesign v2 D7: a plainly SEALED layer is no blocker — the
		// delete runs 删除解封 → 移入回收区 → 重新封版 itself. Sealing,
		// abnormal ("需要处理") layers still refuse.
		out = append(out, deleteBlocker{Code: blockerSealed, Text: blockerTextFrozenV})
	}
	if task, ok := s.jfrog.HasActiveFor(rel); ok {
		out = append(out, deleteBlocker{Code: blockerDeleteBlock, Text: "存在未结束的 JFrog 上传任务（状态 " + task.State + "），任务结束前不能删除"})
	}
	if id, busy := s.ops.ActiveTaskUnder(rel); busy {
		out = append(out, deleteBlocker{Code: blockerDeleteBlock, Text: "该路径有进行中的任务（" + id + "），请等任务结束后再删除"})
	}
	return out
}

// sealedOneStep reports whether a version folder of layer is deleted
// through the one-step 删除解封 → 移入回收区 → 重新封版 path (redesign v2
// D7): the layer is sealed, with no open unseal window.
func (s *Server) sealedOneStep(layer string) bool {
	lr := s.seals.LayerRecordOf(layer)
	return lr != nil && lr.State == seal.StateSealed && lr.Guard == nil
}

// resealNoteText is the dialog line for a one-step sealed delete.
// resealLastNoteText replaces it when the folder is the layer's last
// version: there is nothing left to reseal.
const resealLastNoteText = "所在类型层已封版，这是本层最后一个版本：删除会自动完成「解封 → 移入回收区」，之后本层没有版本，回到未封版状态（不再重新封版）；任何一步失败都会把版本放回原位。"

const resealNoteText = "所在类型层已封版：删除会自动完成「解封 → 移入回收区 → 重新封版」，重新封版时会再校验其余版本没有变化；任何一步失败都会把版本放回原位。"

// The dialog lines for deleting a version an open unseal window keeps
// locked (0.9.1): nothing is unsealed or resealed.
const (
	windowDeleteNoteText = "所在类型层正在追加解封：只删这一个版本，其他旧版本继续锁定，追加解封保持不变。"
	deleteWindowNoteText = "所在类型层正在删除解封：只删这一个版本，其他旧版本继续锁定，删除解封保持不变。"
)
