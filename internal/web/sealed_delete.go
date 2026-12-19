package web

// Redesign v2 D7: deleting a version folder inside a SEALED type layer
// in one step. Before, the system admin had to unseal the whole layer,
// delete and reseal by hand; the preview said "请先整层解封". Now the
// delete runs the same three steps 清理旧功能版 has used since rc6:
//
//	删除解封 (a delete window targeting only this folder)
//	→ move the folder into the trash (with its pre-delete capture)
//	→ 重封 (the reseal's guard check proves every other folder is
//	  byte-for-byte unchanged)
//
// and shares that action's crash journal and start-up recovery
// (featureCleanupJournal, Kind journalKindDelete). Failure handling is
// the same as 清理旧功能版: a failed move or reseal puts the folder back
// and reseals; when the folder cannot be put back the layer stops in
// "需要处理" instead of being resealed over a half-moved folder, and the
// trash item is marked for manual review so no retention purge removes
// it. Nothing here touches JFrog.

import (
	"errors"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"time"

	"version-relay/internal/diffstore"
	"version-relay/internal/seal"
	"version-relay/internal/upload"
	"version-relay/internal/users"
)

// journalKindDelete marks a featureCleanupJournal written by a
// one-step sealed-layer version delete.
const journalKindDelete = "delete"

func (j *featureCleanupJournal) auditAction() string {
	if j.Kind == journalKindDelete {
		return "删除版本"
	}
	return "清理旧功能版"
}

// afterVersionTrashed books a version folder moved into the trash by
// a delete: seal record, uploader metadata, usage, then (last, since
// recovery reads an index entry as "already booked") the trash index.
func (s *Server) afterVersionTrashed(session, rel string, size int64, op users.Operator) {
	_ = s.seals.Forget(rel)
	// §13.9 item 7 follow rule: the uploader metadata moves into the
	// trash with the file, keyed by this deletion's session (S5).
	_ = s.filemeta.ToTrash(session, rel)
	s.space.AddUsage(rel, -size)
	s.trashIdx.record(session, rel, op)
}

// trashMoveJournaled is trashMove for a version folder with a hook that
// runs once the session exists and before anything moves, so a crash
// at any later point leaves the journal able to find the folder.
func (s *Server) trashMoveJournaled(abs, rel string, beforeMove func(session string) error) (session, dst string, err error) {
	s.trashMu.RLock()
	defer s.trashMu.RUnlock()
	session, err = upload.NewTrashSession(s.trashDir, "del")
	if err != nil {
		return "", "", err
	}
	sessDir := filepath.Join(s.trashDir, session)
	if err := beforeMove(session); err != nil {
		_ = os.RemoveAll(sessDir) // still empty
		return "", "", fmt.Errorf("写删除日志失败：%w", err)
	}
	if rerr := diffstore.RegisterPendingCapture(s.diffDir(), session, rel); rerr != nil {
		// A capture problem never blocks the deletion (§2.2(1)).
		s.auditOp("-", "-", "删除前补拍登记失败", rel, rerr.Error())
	}
	dst, err = moveIntoTrashSession(s.trashDir, session, abs, rel)
	if err != nil {
		if s.diffs != nil {
			s.diffs.DonePending(session)
		}
		// Only an empty session goes: a failed cross-volume rollback
		// may have left files there, and those must never be deleted.
		if !subtreeHasRegularFile(sessDir) {
			_ = os.RemoveAll(sessDir)
		}
		return session, "", err
	}
	// No pendingKick here: the caller kicks the pre-delete capture only
	// once the delete is final (batch 4 review P2-1), so a rollback
	// never races the capture worker for files inside dst.
	return session, dst, nil
}

// kickPendingCapture wakes the pre-delete capture worker.
func (s *Server) kickPendingCapture() {
	select {
	case s.pendingKick <- struct{}{}:
	default:
	}
}

// startSealedVersionDelete takes the layer op lock and runs the one-step
// delete as a background task (the reseal re-checks the whole layer,
// which can take a while); the answer is 202 with the task id, polled
// on /api/seal/status like 清理旧功能版.
func (s *Server) startSealedVersionDelete(w http.ResponseWriter, r *http.Request, ac *authContext, layer, folder, reason, remoteNote string) {
	releaseOp, ok := s.beginLayerOp(w, layer, "删除版本")
	if !ok {
		return
	}
	op := ac.Operator(clientIP(r))
	task, started := s.sealTasks.startOp("version_delete", layer, op)
	if !started {
		releaseOp()
		writeJSONError(w, http.StatusConflict, "该类型层已有封版/校验/清理任务正在执行，请等待其完成")
		return
	}
	s.bgWG.Add(1)
	go func() {
		defer s.bgWG.Done()
		defer releaseOp()
		err := s.deleteVersionInSealedLayer(layer, folder, reason, remoteNote, op)
		s.sealTasks.setProgress(task, 1, 1)
		s.sealTasks.finishWith(task, err, func(t *sealTask) {
			if err == nil {
				t.Cleaned = []string{folder}
			}
		})
	}()
	writeJSON(w, http.StatusAccepted, map[string]any{
		"task_id": task.ID, "state": "running", "resealing": true,
		"deleted": layer + "/" + folder,
	})
}

// deleteVersionInSealedLayer runs the three steps for one folder. It
// re-checks the layer state under the layer op lock: the request was
// judged before the lock was taken.
func (s *Server) deleteVersionInSealedLayer(layer, folder, reason, remoteNote string, op users.Operator) error {
	verRel := layer + "/" + folder
	fail := func(detail string) {
		s.auditOp(op.Login, op.IP, "删除版本", verRel, s.sanitizePublic(detail))
	}
	if !s.sealedOneStep(layer) {
		msg := "类型层状态已变化（" + layerStateText(s.seals.LayerRecordOf(layer)) + "），请刷新后重试"
		fail("失败：" + msg)
		return errors.New(msg)
	}
	abs, _, _, err := s.resolveRel(verRel)
	if err != nil {
		fail("失败：" + err.Error())
		return err
	}
	size, _ := dirSize(abs)
	before := layerStateText(s.seals.LayerRecordOf(layer))
	digest := s.packingDigestOf(layer, folder)
	j := &featureCleanupJournal{Kind: journalKindDelete, Layer: layer, Folder: folder, WasSealed: true, Reason: reason, Op: op, At: time.Now(), Size: size}
	if err := s.saveCleanupJournal(j); err != nil {
		fail("失败（写删除日志失败，未做任何改动）：" + err.Error())
		return fmt.Errorf("写删除日志失败：%w", err)
	}
	if err := s.seals.UnsealLayerMode(layer, op, seal.UnsealDelete, folder); err != nil {
		s.dropCleanupJournal(layer)
		fail("失败（删除解封未成功，未做任何改动）：" + err.Error())
		return err
	}
	session, dst, err := s.trashMoveJournaled(abs, verRel, func(session string) error {
		j.Session = session
		return s.saveCleanupJournal(j)
	})
	if err != nil {
		if errors.Is(err, upload.ErrMoveRollbackFailed) {
			// Files are split between the version folder and the
			// trash: keep the trash item from any automatic purge and
			// stop the layer in 需要处理 instead of resealing.
			if session != "" {
				s.trashIdx.recordReplace(session, verRel, trashNoteMoveRollbackFailed, op)
			}
			detail := "失败（跨盘移入回收区失败且回滚未完成，部分文件留在回收区 " + session + "，类型层已置为需要处理）：" + err.Error()
			if merr := s.seals.MarkAbnormal(layer, "删除版本时跨盘移入失败且回滚未完成，需要人工处理: "+verRel); merr != nil {
				detail += "；标记异常失败：" + merr.Error()
			}
			s.dropCleanupJournal(layer)
			fail(detail)
			return errors.New(s.sanitizePublic(err.Error()))
		}
		rerr := s.resealAfterCleanup(layer, op, true)
		s.dropCleanupJournal(layer)
		fail("失败（移入回收区失败，版本留在原位" + resealText(rerr, true) + "）：" + err.Error())
		return errors.New(s.sanitizePublic(err.Error()))
	}
	s.afterVersionTrashed(session, verRel, size, op)
	if rerr := s.resealAfterCleanup(layer, op, true); rerr != nil {
		// Put the folder back and seal again: the layer ends as it began.
		// The capture registration goes first: the folder is not deleted.
		if s.diffs != nil {
			s.diffs.DonePending(session)
		}
		back := s.restoreFeatureFromTrash(session, dst, abs, verRel, size)
		var r2 error
		if back == nil {
			r2 = s.resealAfterCleanup(layer, op, true)
		} else {
			s.trashIdx.recordReplace(session, verRel, trashNoteResealRollbackFailed, op)
			r2 = s.seals.MarkAbnormal(layer, "删除版本后重新封版失败且版本未能移回原位，需要人工处理: "+verRel)
		}
		s.dropCleanupJournal(layer)
		detail := "失败（重新封版未通过：" + rerr.Error() + "）；版本"
		if back == nil {
			detail += "已移回原位" + resealText(r2, true)
		} else {
			detail += "未能移回原位（" + back.Error() + "），仍在回收区 " + session + "，类型层已置为需要处理"
		}
		fail(detail)
		return errors.New(s.sanitizePublic("重新封版未通过：" + rerr.Error()))
	}
	s.dropCleanupJournal(layer)
	s.kickPendingCapture()
	superseded := s.supersedeV1SessionsFor(verRel)
	lr := s.seals.LayerRecordOf(layer)
	after := layerStateText(lr)
	steps, rest := "重新封版", "其余版本摘要不变（重封校验通过）"
	if lr == nil || lr.State != seal.StateSealed {
		steps, rest = "本层已无版本，回到未封版", "层根文件不变（校验通过）"
	}
	s.auditOp(op.Login, op.IP, "删除版本", verRel, fmt.Sprintf(
		"成功（已封版层一步完成：删除解封 → 移入回收区 %s → %s，保留 %d 天）；原因：%s；删除前层状态：%s；删除后层状态：%s；装箱单摘要：%s；%s；%s；作废入库会话 %d 个",
		session, steps, s.cfg.Storage.TrashRetentionDays, reason, before, after, digest, rest, remoteNote, superseded))
	return nil
}
