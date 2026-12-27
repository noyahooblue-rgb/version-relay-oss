package web

// Deleting — and restoring — a locked version inside an open unseal
// window (0.9.1).
//
// During an append window the versions that existed at unseal time stay
// locked. The page called the layer 未封版, yet deleting one of them was
// refused. A system admin now deletes it with the same dialog as in the
// other two states. The window stays open and no other folder is
// touched:
//
//	journal → lift read-only on this folder → move it into the trash
//	→ take it out of the window's baseline (seal.DropLocked)
//
// Restoring it from the same trash session before the reseal hashes its
// content again, puts it back into the baseline with its original
// digest (seal.Relock) and only then moves it: a stop in between leaves
// "locked but missing", never "in place but unlocked". Both share
// featureCleanupJournal (field Window) and are finished at start-up by
// recoverWindowJournal, which never reseals. When a step can be neither
// finished nor undone the journal stays and the layer is held
// (seal.Hold): no seal, upload, delete or restore until it is settled.
// Nothing here touches JFrog.

import (
	"errors"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"time"

	"version-relay/internal/seal"
	"version-relay/internal/upload"
	"version-relay/internal/users"
)

// Values of featureCleanupJournal.Window.
const (
	windowDrop    = "drop"
	windowRestore = "restore"
)

// windowDeleteError carries the audit detail next to the message shown
// to the user.
type windowDeleteError struct {
	err    error
	detail string
}

func (e *windowDeleteError) Error() string { return e.err.Error() }

// Seams for fault-injection tests.
var (
	dropLockedFn = (*seal.Store).DropLocked
	relockFn     = (*seal.Store).Relock
	moveOutFn    = (*Server).moveOutOfTrash
)

// dropFromWindow runs the steps above for the folder j names. The
// caller holds the layer op and has checked that the window locks the
// folder. move and book are the caller's kind of trash session and
// bookkeeping. On an error the folder is back in place and locked; when
// that is impossible the layer stops in 需要处理.
func (s *Server) dropFromWindow(j *featureCleanupJournal, abs string,
	move func(before func(session string) error) (session, dst string, err error),
	book func(session, rel string, size int64, op users.Operator),
) (string, *windowDeleteError) {
	verRel := j.Layer + "/" + j.Folder
	if err := s.saveCleanupJournal(j); err != nil {
		return "", &windowDeleteError{fmt.Errorf("写删除日志失败：%w", err), "未做任何改动"}
	}
	s.seals.SetFolderReadOnly(abs, verRel, false)
	session, dst, err := move(func(session string) error {
		j.Session = session
		return s.saveCleanupJournal(j)
	})
	if err != nil {
		if errors.Is(err, upload.ErrMoveRollbackFailed) {
			return "", s.windowStuck(j, trashNoteMoveRollbackFailed, "跨盘移入回收区失败且未能全部移回", err)
		}
		s.seals.SetFolderReadOnly(abs, verRel, true)
		s.dropCleanupJournal(j.Layer)
		return "", &windowDeleteError{err, "移入回收区失败，版本留在原位并保持锁定"}
	}
	book(session, verRel, j.Size, j.Op)
	if derr := dropLockedFn(s.seals, j.Layer, j.Folder, session, j.Op); derr != nil {
		if s.diffs != nil {
			s.diffs.DonePending(session) // the folder is not deleted after all
		}
		if back := s.restoreFeatureFromTrash(session, dst, abs, verRel, j.Size); back != nil {
			return "", s.windowStuck(j, trashNoteResealRollbackFailed, "更新封版记录失败，版本未能移回原位（"+back.Error()+"）", derr)
		}
		s.seals.SetFolderReadOnly(abs, verRel, true)
		s.dropCleanupJournal(j.Layer)
		return "", &windowDeleteError{derr, "更新封版记录失败，版本已移回原位并保持锁定"}
	}
	s.dropCleanupJournal(j.Layer)
	return session, nil
}

// windowStuck stops the layer in 需要处理 when a folder is neither fully
// in place nor fully in the trash, and keeps the trash item from any
// automatic purge.
func (s *Server) windowStuck(j *featureCleanupJournal, note, what string, err error) *windowDeleteError {
	verRel := j.Layer + "/" + j.Folder
	if j.Session != "" {
		s.trashIdx.recordReplace(j.Session, verRel, note, j.Op)
	}
	detail := what + "，请核对回收区 " + j.Session + "，类型层已置为需要处理"
	if merr := s.seals.MarkAbnormal(j.Layer, what+"，需要人工处理: "+verRel); merr != nil {
		s.holdUnfinished(j)
		return &windowDeleteError{err, what + "，请核对回收区 " + j.Session + "；标记需要处理也失败（" + merr.Error() + "），该层已停用，请重启服务"}
	}
	s.dropCleanupJournal(j.Layer)
	return &windowDeleteError{err, detail}
}

// holdUnfinished keeps the journal and stops the layer until the next
// start has finished the step.
func (s *Server) holdUnfinished(j *featureCleanupJournal) {
	s.seals.Hold(j.Layer, "版本 "+j.Folder+" 的删除或恢复没有收尾，这一层暂不能封版、上传、删除或恢复，请重启服务后再试")
}

// windowTailText closes a delete window that has no version left (it
// could neither be resealed nor take new versions) and describes the
// layer for the audit line. An append window stays open.
func (s *Server) windowTailText(layer string, op users.Operator) string {
	const kept = "其他旧版本继续锁定，解封窗口保持不变"
	if s.seals.UnsealModeOf(layer) != seal.UnsealDelete {
		return kept
	}
	switch err := s.seals.ReleaseEmptyAfterDelete(layer, op); {
	case err == nil:
		return "本层已无版本，删除解封已结束，回到未封版"
	case errors.Is(err, seal.ErrLayerHasVersions):
		return kept
	default:
		return "本层已无版本，但删除解封未能结束：" + s.sanitizePublic(err.Error())
	}
}

// deleteLockedInWindow answers POST /api/delete for a version the open
// window keeps locked. The caller holds the layer op; everything is
// judged again under it.
func (s *Server) deleteLockedInWindow(w http.ResponseWriter, r *http.Request, ac *authContext, layer, folder, reason string) {
	rel := layer + "/" + folder
	op := ac.Operator(clientIP(r))
	guard, remoteNote := s.deleteGuardBlockers(rel)
	if blockers := append(s.versionBaseBlockers(rel), guard...); len(blockers) > 0 {
		b := blockers[0]
		s.auditOp(op.Login, op.IP, "删除拒绝", rel, b.Text+"；原因："+reason)
		writeCodedError(w, blockerStatus(b.Code), b.Code, b.Text, "")
		return
	}
	lr := s.seals.LayerRecordOf(layer)
	if !s.seals.LockedInWindow(rel) {
		msg := "类型层状态已变化（" + layerStateText(lr) + "），请刷新后重试"
		s.auditOp(op.Login, op.IP, "删除拒绝", rel, msg)
		writeCodedError(w, http.StatusConflict, blockerDeleteBlock, msg, "")
		return
	}
	abs, _, _, err := s.resolveRel(rel)
	if err != nil {
		writeStoreErrJSON(w, err)
		return
	}
	size, _ := dirSize(abs)
	before, digest := layerStateText(lr), s.packingDigestOf(layer, folder)
	j := &featureCleanupJournal{Kind: journalKindDelete, Window: windowDrop, Layer: layer, Folder: folder, Reason: reason, Op: op, At: time.Now(), Size: size}
	session, werr := s.dropFromWindow(j, abs, func(beforeMove func(string) error) (string, string, error) {
		return s.trashMoveJournaled(abs, rel, beforeMove)
	}, s.afterVersionTrashed)
	if werr != nil {
		s.auditOp(op.Login, op.IP, "删除版本", rel, s.sanitizePublic("失败（"+werr.detail+"）："+werr.Error()))
		writeJSONError(w, http.StatusInternalServerError, s.sanitizePublic("删除失败："+werr.detail+"。"+werr.Error()))
		return
	}
	s.kickPendingCapture()
	tail := s.windowTailText(layer, op)
	superseded := s.supersedeV1SessionsFor(rel)
	s.auditOp(op.Login, op.IP, "删除版本", rel, fmt.Sprintf(
		"成功（解封窗口内删除旧版本，已移入回收区 %s，保留 %d 天）；原因：%s；删除前层状态：%s；删除后层状态：%s；装箱单摘要：%s；%s；%s；作废入库会话 %d 个",
		session, s.cfg.Storage.TrashRetentionDays, reason, before, layerStateText(s.seals.LayerRecordOf(layer)), digest, tail, remoteNote, superseded))
	writeJSON(w, http.StatusOK, map[string]any{"deleted": rel, "trashed": true})
}

// droppedInWindow returns the dropped-folder record a trash item
// belongs to while the window it was deleted in is still open.
func (s *Server) droppedInWindow(session, rel string) (layer string, d seal.DroppedFolder, ok bool) {
	if s.seals == nil || relDepth(rel) != 4 {
		return "", d, false
	}
	layer, ok = seal.GoverningLayer(rel)
	if !ok {
		return "", d, false
	}
	lr := s.seals.LayerRecordOf(layer)
	if lr == nil || lr.State != seal.StateUnsealed {
		return layer, d, false
	}
	d, ok = lr.Guard.DroppedBySession(session)
	return layer, d, ok && d.Name == baseName(rel)
}

// restoreIntoWindow answers POST /api/trash/restore for a version
// deleted inside the still open window: its content must be what the
// window recorded, and it is locked again. The caller holds the layer
// op and has run the general checks.
func (s *Server) restoreIntoWindow(w http.ResponseWriter, op users.Operator, it trashItem, layer string, d seal.DroppedFolder, dstAbs string) {
	refuse := func(status int, code, msg string) {
		msg = s.sanitizePublic(msg)
		s.auditOp(op.Login, op.IP, "回收区恢复", it.Rel, "失败："+msg)
		writeCodedError(w, status, code, msg, "")
	}
	switch same, err := s.seals.FolderMatches(it.abs, it.Rel, d); {
	case err != nil:
		refuse(http.StatusInternalServerError, "", "读取回收区里的版本失败，没有恢复："+err.Error())
		return
	case !same:
		refuse(http.StatusConflict, blockerDeleteBlock, "回收区里的内容和删除时不一致，不能恢复为已锁定的旧版本；版本仍在回收区，请人工核对")
		return
	}
	j := &featureCleanupJournal{Window: windowRestore, Layer: layer, Folder: d.Name, Session: it.Session, Op: op, Size: it.Size, At: time.Now()}
	if err := s.saveCleanupJournal(j); err != nil {
		refuse(http.StatusInternalServerError, "", "写恢复日志失败，没有恢复："+err.Error())
		return
	}
	if err := relockFn(s.seals, layer, d.Name, it.Session, op); err != nil {
		s.dropCleanupJournal(layer)
		refuse(http.StatusInternalServerError, "", "更新封版记录失败，没有恢复，版本仍在回收区："+err.Error())
		return
	}
	if err := moveOutFn(s, it, dstAbs); err != nil {
		if derr := dropLockedFn(s.seals, layer, d.Name, it.Session, op); derr != nil {
			s.holdUnfinished(j)
			refuse(http.StatusInternalServerError, "", "恢复失败，版本仍在回收区（"+err.Error()+"）；封版记录也没能改回（"+derr.Error()+"），该层已停用，请重启服务后再试")
			return
		}
		s.dropCleanupJournal(layer)
		refuse(http.StatusInternalServerError, "", "恢复失败，版本仍在回收区："+err.Error())
		return
	}
	// Only now: the copy from another volume and the cleaning up of the
	// trash work on ordinary files. A stop before this line is made good
	// at start-up.
	s.seals.SetFolderReadOnly(dstAbs, it.Rel, true)
	s.afterTrashRestored(it.Session, it.Rel, dstAbs, it.Size)
	s.dropCleanupJournal(layer)
	s.auditOp(op.Login, op.IP, "回收区恢复", it.Rel, "成功（解封窗口内删除的旧版本，内容核对一致，已重新锁定）")
	writeJSON(w, http.StatusOK, map[string]any{"restored": it.Rel, "kind": it.Kind, "relocked": true})
}

// recoverWindowJournal finishes a window delete or restore that a kill
// interrupted. Only the window's baseline and the read-only attributes
// are brought in line with where the folder is; nothing is resealed.
func (s *Server) recoverWindowJournal(j *featureCleanupJournal) {
	verRel := j.Layer + "/" + j.Folder
	action := j.auditAction()
	if j.Window == windowRestore {
		action = "回收区恢复"
	}
	system := users.Operator{Login: "system"}
	audit := func(detail string) {
		s.auditOp("system", "-", action, verRel, s.sanitizePublic("启动恢复："+detail))
	}
	abs, _, _, err := s.resolveRel(verRel)
	inPlace := err == nil
	inTrash := false
	trashAbs := ""
	if j.Session != "" {
		sessDir := filepath.Join(s.trashDir, j.Session)
		trashAbs = filepath.Join(sessDir, filepath.FromSlash(verRel))
		if _, serr := os.Stat(trashAbs); serr == nil {
			inTrash = true
		} else if !subtreeHasRegularFile(sessDir) {
			_ = os.RemoveAll(sessDir)
		}
	}
	// The window this journal belongs to, or nil once it has ended.
	var window *seal.UnsealGuard
	if lr := s.seals.LayerRecordOf(j.Layer); lr != nil && lr.State == seal.StateUnsealed && lr.Guard != nil && lr.Guard.At.Equal(j.WindowAt) {
		window = lr.Guard
	}
	_, booked := s.trashIdx.lookup(j.Session)
	_, dropped := window.DroppedBySession(j.Session)
	if inPlace && inTrash && j.Window == windowRestore && s.isWindowContent(window, abs, verRel, j) {
		// The version came back whole from another volume; what the trash
		// still has is a copy.
		if err := os.RemoveAll(trashAbs); err == nil {
			inTrash = false
		}
	}
	switch {
	case window == nil:
		// Settled since: the layer's own state holds. Only the trash
		// bookkeeping may still be missing.
		switch {
		case inTrash && inPlace && !booked:
			s.trashIdx.recordReplace(j.Session, verRel, trashNoteMoveRollbackFailed, j.Op)
		case inTrash && !booked && j.Kind == journalKindDelete:
			s.afterVersionTrashed(j.Session, verRel, j.Size, j.Op)
		case inTrash && !booked:
			s.afterFeatureTrashed(j.Session, verRel, j.Size, j.Op)
		case inPlace && booked && !inTrash:
			s.afterTrashRestored(j.Session, verRel, abs, j.Size)
		}
		if inTrash {
			s.seals.SetFolderReadOnly(trashAbs, verRel, false)
		}
		audit("那次解封窗口已经结束，类型层保持现在的状态")
	case inTrash && j.Window == windowDrop && dropped:
		// Only removing the journal was left. A folder in place is a
		// new upload under the same name.
		audit("版本已在回收区 " + j.Session + "，删除已完成")
	case inPlace && inTrash:
		// A cross-volume move stopped half way: files are on both sides.
		werr := s.windowStuck(j, trashNoteMoveRollbackFailed, "移动中途断电，原位和回收区各有一部分文件", errors.New("需要人工核对"))
		audit(werr.detail)
		return
	case inTrash && j.Window == windowDrop:
		detail := "版本在回收区 " + j.Session
		if !booked {
			if j.Kind == journalKindDelete {
				s.afterVersionTrashed(j.Session, verRel, j.Size, j.Op)
			} else {
				s.afterFeatureTrashed(j.Session, verRel, j.Size, j.Op)
			}
			detail += "（已补记回收区、空间占用）"
		}
		if err := dropLockedFn(s.seals, j.Layer, j.Folder, j.Session, j.Op); err != nil {
			s.recoverFailed(j, err)
			audit(detail + "；更新封版记录失败，该层已停用：" + err.Error())
			return
		}
		audit(detail + "；" + s.windowTailText(j.Layer, system))
	case inTrash: // restore, not moved yet: take it out of the baseline again
		if err := dropLockedFn(s.seals, j.Layer, j.Folder, j.Session, j.Op); err != nil {
			s.recoverFailed(j, err)
			audit("恢复没有完成，版本仍在回收区 " + j.Session + "；改回封版记录失败，该层已停用：" + err.Error())
			return
		}
		s.seals.SetFolderReadOnly(trashAbs, verRel, false)
		audit("恢复没有开始，版本仍在回收区 " + j.Session)
	case inPlace && j.Window == windowRestore:
		if booked {
			s.afterTrashRestored(j.Session, verRel, abs, j.Size)
		}
		s.seals.SetFolderReadOnly(abs, verRel, true)
		if err := relockFn(s.seals, j.Layer, j.Folder, j.Session, j.Op); err != nil {
			s.recoverFailed(j, err)
			audit("版本已在原位；重新锁定失败，该层已停用：" + err.Error())
			return
		}
		audit("版本已回到原位并重新锁定")
	case inPlace: // delete, not moved
		s.seals.SetFolderReadOnly(abs, verRel, true)
		audit("版本在原位，保持锁定")
	default:
		audit("原位和回收区都没有找到该版本，请核对")
	}
	s.dropCleanupJournal(j.Layer)
}

// isWindowContent reports whether the folder at abs is, file by file, the
// version the window recorded under the journal's name.
func (s *Server) isWindowContent(window *seal.UnsealGuard, abs, verRel string, j *featureCleanupJournal) bool {
	if window == nil {
		return false
	}
	want, ok := window.DroppedBySession(j.Session)
	if !ok {
		want.WasEmpty = slices.Contains(window.LockedEmpty, j.Folder)
		ok = want.WasEmpty
		for _, f := range window.Locked {
			if f.Name == j.Folder {
				want.FolderDigest, ok = f, true
			}
		}
	}
	if !ok {
		return false
	}
	same, err := s.seals.FolderMatches(abs, verRel, want)
	return err == nil && same
}

// recoverFailed stops a layer the start could not settle. A record that
// cannot be written is tried again at the next start; one that does not
// fit the journal never will, so an admin has to look at it.
func (s *Server) recoverFailed(j *featureCleanupJournal, err error) {
	if errors.Is(err, seal.ErrNotLockedFolder) {
		s.windowStuck(j, trashNoteMoveRollbackFailed, "封版记录和没收尾的删除或恢复对不上", err)
		return
	}
	s.holdUnfinished(j)
}
