package web

// rc6 batch 2 (design "删除旧功能版：只删中转站，JFrog 不动"):
// 清理旧功能版. A version admin or system admin moves 功能版本 folders
// that a newer build of the same sub-version supersedes into the trash
// area (7-day retention, R6-6). In a sealed layer one operation runs
// 删除解封 → move → 重封 per folder; the reseal's guard check proves the
// other folders' digests are unchanged. JFrog is only READ (one
// search for the audit line); nothing is written to or deleted from it.
//
// Crash safety: a journal is written before the unseal and removed
// after the reseal. At start-up a journal left behind is finished: the
// layer is resealed (the folder is then either in place or in the
// trash; the delete window accepts both), so a kill never leaves a
// layer half-unsealed.

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"time"

	"version-relay/internal/atomicfile"
	"version-relay/internal/diffstore"
	"version-relay/internal/seal"
	"version-relay/internal/upload"
	"version-relay/internal/users"
)

// featureCleanupRetentionDays is the trash retention of a cleaned
// 功能版本 (R6-6; ordinary deletions keep the configured value).
const featureCleanupRetentionDays = 7

// featureCleanupTag names the trash sessions of this action; the
// retention pass recognises them by it.
const featureCleanupTag = "fclean"

var (
	errNotFeatureLayer   = errors.New("清理旧功能版只能用于“功能版本”类型层")
	errNotCleanable      = errors.New("只能清理已有更新 build 的旧功能版本；每个子版本最新的一个不能清理")
	errLayerNotCleanable = errors.New("类型层正在封版或处于“需要处理”，请先处理后再清理")
	errCleanupPublising  = errors.New("类型层正在发布，发布结束前不能清理")
)

type featureCleanupReq struct {
	Layer   string   `json:"layer"`
	Folders []string `json:"folders"`
	// AllOlder cleans every cleanable folder of the layer
	// ("只保留最新功能版"); Folders is then ignored.
	AllOlder bool   `json:"all_older"`
	Reason   string `json:"reason"`
	// Confirm: the folder name for one folder, the batch name for
	// several or all_older.
	Confirm string `json:"confirm"`
}

// featureCleanupJournal is the crash-recovery record of one folder's
// cleanup in progress.
type featureCleanupJournal struct {
	// Kind: "" for 清理旧功能版, journalKindDelete for a one-step
	// version delete in a sealed layer (redesign v2 D7). Both share
	// this journal and its start-up recovery.
	Kind string `json:"kind,omitempty"`
	// Window (0.9.1): the folder is a locked version inside an open
	// unseal window. The action only changes the window's baseline
	// (seal.DropLocked / seal.Relock) and its recovery never reseals.
	Window    string         `json:"window,omitempty"`
	WindowAt  time.Time      `json:"window_at,omitzero"` // when that window was opened: tells it from a later one
	Layer     string         `json:"layer"`
	Folder    string         `json:"folder"`
	WasSealed bool           `json:"was_sealed"`
	Session   string         `json:"session,omitempty"` // set once the folder is in the trash
	Reason    string         `json:"reason"`
	Op        users.Operator `json:"op"`
	Size      int64          `json:"size,omitempty"`
	At        time.Time      `json:"at"`
}

func (s *Server) cleanupJournalDir() string {
	return filepath.Join(s.cfg.Storage.DataDir, "feature-cleanup")
}

func (s *Server) cleanupJournalPath(layer string) string {
	sum := sha256.Sum256([]byte(layer))
	return filepath.Join(s.cleanupJournalDir(), hex.EncodeToString(sum[:8])+".json")
}

func (s *Server) saveCleanupJournal(j *featureCleanupJournal) error {
	// One journal per layer: never write over one still to be finished.
	if why := s.seals.Held(j.Layer); why != "" {
		return fmt.Errorf("%w：%s", seal.ErrLayerHeld, why)
	}
	if j.Window != "" && j.WindowAt.IsZero() {
		if lr := s.seals.LayerRecordOf(j.Layer); lr != nil && lr.Guard != nil {
			j.WindowAt = lr.Guard.At
		}
	}
	if err := os.MkdirAll(s.cleanupJournalDir(), 0o755); err != nil {
		return err
	}
	raw, err := json.Marshal(j)
	if err != nil {
		return err
	}
	p := s.cleanupJournalPath(j.Layer)
	tmp := p + ".tmp"
	if err := os.WriteFile(tmp, raw, 0o600); err != nil {
		return err
	}
	return atomicfile.Replace(tmp, p)
}

func (s *Server) dropCleanupJournal(layer string) {
	_ = os.Remove(s.cleanupJournalPath(layer))
	s.seals.Unhold(layer)
}

// featureFoldersOnDisk lists the version folders of a layer.
func (s *Server) featureFoldersOnDisk(layer string) ([]string, error) {
	abs, _, _, err := s.resolveRel(layer)
	if err != nil {
		return nil, err
	}
	des, err := os.ReadDir(abs)
	if err != nil {
		return nil, err
	}
	var out []string
	for _, de := range des {
		if de.IsDir() && !strings.HasPrefix(de.Name(), ".") {
			out = append(out, de.Name())
		}
	}
	return out, nil
}

// cleanableIn maps each cleanable folder of the layer to the newer
// folder that supersedes it.
func (s *Server) cleanableIn(layer string) (map[string]string, error) {
	if err := s.diffs.ConfigUnread(); err != nil {
		return nil, err // which one is older goes by the naming rule
	}
	names, err := s.featureFoldersOnDisk(layer)
	if err != nil {
		return nil, err
	}
	return diffstore.CleanableFeatures(s.versionPattern(), names), nil
}

// handleFeatureCleanupPreview serves POST /api/feature-cleanup/preview
// {layer}: which folders may be cleaned, superseded by what, and their
// sizes — for the card buttons and the confirmation dialog.
func (s *Server) handleFeatureCleanupPreview(w http.ResponseWriter, r *http.Request) {
	if _, ok := s.guardWrite(w, r); !ok {
		return
	}
	var req featureCleanupReq
	if err := json.NewDecoder(io.LimitReader(r.Body, 1<<20)).Decode(&req); err != nil {
		writeJSONError(w, http.StatusBadRequest, "请求体不是合法 JSON")
		return
	}
	layer := strings.Trim(strings.TrimSpace(req.Layer), "/")
	if !s.requireLayerDir(w, layer) {
		return
	}
	if seal.TypeNameOf(layer) != seal.TypeFeature {
		writeCodedError(w, http.StatusConflict, "not_feature", errNotFeatureLayer.Error(), "")
		return
	}
	if s.configUnread(w) {
		return
	}
	m, err := s.cleanableIn(layer)
	if err != nil {
		writeStoreErrJSON(w, err)
		return
	}
	type item struct {
		Name    string `json:"name"`
		NewerBy string `json:"newer_by"`
		Size    int64  `json:"size"`
	}
	items := make([]item, 0, len(m))
	for n, by := range m {
		abs, _, _, rerr := s.resolveRel(layer + "/" + n)
		var size int64
		if rerr == nil {
			size, _ = dirSize(abs)
		}
		items = append(items, item{Name: n, NewerBy: by, Size: size})
	}
	sort.Slice(items, func(i, j int) bool { return items[i].Name < items[j].Name })
	writeJSON(w, http.StatusOK, map[string]any{
		"layer":          layer,
		"cleanable":      items,
		"retention_days": featureCleanupRetentionDays,
	})
}

// handleFeatureCleanup serves POST /api/feature-cleanup: validates
// everything up front, then runs the per-folder steps as a task on
// the layer (polled like a seal task). Version admins may use it.
func (s *Server) handleFeatureCleanup(w http.ResponseWriter, r *http.Request) {
	ac, ok := s.guardWrite(w, r)
	if !ok {
		return
	}
	var req featureCleanupReq
	if err := json.NewDecoder(io.LimitReader(r.Body, 1<<20)).Decode(&req); err != nil {
		writeJSONError(w, http.StatusBadRequest, "请求体不是合法 JSON")
		return
	}
	layer := strings.Trim(strings.TrimSpace(req.Layer), "/")
	if !s.requireLayerDir(w, layer) {
		return
	}
	ip := clientIP(r)
	refuse := func(status int, code, msg string) {
		s.auditOp(ac.User, ip, "清理旧功能版拒绝", layer, msg)
		writeCodedError(w, status, code, msg, "")
	}
	if seal.TypeNameOf(layer) != seal.TypeFeature {
		refuse(http.StatusConflict, "not_feature", errNotFeatureLayer.Error())
		return
	}
	reason := strings.TrimSpace(req.Reason)
	if reason == "" {
		writeCodedError(w, http.StatusBadRequest, "reason_required", "清理旧功能版必须填写原因", "")
		return
	}
	if s.configUnread(w) {
		return
	}
	cleanable, err := s.cleanableIn(layer)
	if err != nil {
		writeStoreErrJSON(w, err)
		return
	}
	folders := req.Folders
	if req.AllOlder {
		folders = folders[:0:0]
		for n := range cleanable {
			folders = append(folders, n)
		}
	}
	sort.Strings(folders)
	if len(folders) == 0 {
		refuse(http.StatusConflict, "not_cleanable", "没有可清理的旧功能版本（每个子版本只剩最新一个）")
		return
	}
	seen := map[string]bool{}
	for _, f := range folders {
		if f == "" || strings.ContainsAny(f, `/\`) || f == "." || f == ".." || seen[f] {
			writeJSONError(w, http.StatusBadRequest, "版本文件夹名不合法："+f)
			return
		}
		seen[f] = true
		if _, ok := cleanable[f]; !ok {
			refuse(http.StatusConflict, "not_cleanable", errNotCleanable.Error()+"（"+f+"）")
			return
		}
	}
	segs := strings.Split(layer, "/")
	want := segs[1] // the batch name for several folders
	if len(folders) == 1 && !req.AllOlder {
		want = folders[0]
	}
	if req.Confirm != want {
		writeCodedError(w, http.StatusBadRequest, "confirm_mismatch", "二次确认失败：请输入「"+want+"」", "")
		return
	}
	lr := s.seals.LayerRecordOf(layer)
	if lr != nil && (lr.State == seal.StateSealing || lr.State == seal.StateAbnormal) {
		refuse(http.StatusConflict, "cleanup_blocked", errLayerNotCleanable.Error())
		return
	}
	releaseOp, ok := s.beginLayerOp(w, layer, "清理旧功能版")
	if !ok {
		return
	}
	op := ac.Operator(ip)
	task, started := s.sealTasks.startOp("feature_cleanup", layer, op)
	if !started {
		releaseOp()
		writeJSONError(w, http.StatusConflict, "该类型层已有封版/校验/清理任务正在执行，请等待其完成")
		return
	}
	s.bgWG.Add(1)
	go func() {
		defer s.bgWG.Done()
		defer releaseOp()
		var done []string
		var firstErr error
		for i, f := range folders {
			s.sealTasks.setProgress(task, i, len(folders))
			if err := s.cleanOneFeature(context.Background(), layer, f, reason, op); err != nil {
				firstErr = fmt.Errorf("%s：%w", f, err)
				break
			}
			done = append(done, f)
		}
		s.sealTasks.setProgress(task, len(done), len(folders))
		s.sealTasks.finishWith(task, firstErr, func(t *sealTask) {
			t.Cleaned = done
		})
	}()
	writeJSON(w, http.StatusAccepted, map[string]any{"task_id": task.ID, "state": "running", "folders": folders})
}

// remoteNoteReadOnly runs the read-only JFrog search for the audit
// line. It never refuses except while the layer is publishing; an
// unreachable JFrog is recorded as "远端未确认".
func (s *Server) remoteNoteReadOnly(ctx context.Context, layer, folder string) (string, error) {
	if s.jfrog == nil {
		return "JFrog 远端：未启用", nil
	}
	ctx, cancel := context.WithTimeout(ctx, 2*time.Minute)
	defer cancel()
	res, err := s.jfrog.DeleteRemoteCheck(ctx, layer, folder)
	switch {
	case err != nil:
		return "JFrog 远端未确认（" + s.sanitizePublic(err.Error()) + "），JFrog 上的文件保留", nil
	case res.Publishing:
		return "", errCleanupPublising
	case !res.Published:
		return "JFrog 远端：本站未发布过该版本", nil
	}
	return "JFrog 远端 " + res.Target + " 下 " + strconv.Itoa(res.RemoteFiles) + " 个文件，全部保留（中转站不删除 JFrog 上的任何内容）", nil
}

// cleanOneFeature runs the steps for one folder. On a failure after
// the unseal it puts the folder back and reseals, so the layer ends
// as it began.
func (s *Server) cleanOneFeature(ctx context.Context, layer, folder, reason string, op users.Operator) error {
	verRel := layer + "/" + folder
	if s.jfrog != nil {
		release, active, err := s.jfrog.BeginVersionOp(verRel)
		if err != nil {
			return err
		}
		if active != nil {
			return fmt.Errorf("该版本存在未结束的 JFrog 上传任务（状态 %s）", active.State)
		}
		defer release()
	}
	if s.diffs != nil && s.diffs.ProductionFor(verRel) {
		return errors.New("版本标了“已上生产”") // unreachable since rc6 B1; kept as a guard
	}
	// Re-check under the layer op lock (taken by the handler) and the
	// version op lock: the request validated a snapshot, and another
	// delete or unseal may have run since. The newest of a sub-version
	// must never go.
	if cur, err := s.cleanableIn(layer); err != nil {
		return err
	} else if _, ok := cur[folder]; !ok {
		return errNotCleanable
	}
	if lr := s.seals.LayerRecordOf(layer); lr != nil && (lr.State == seal.StateSealing || lr.State == seal.StateAbnormal) {
		return errLayerNotCleanable
	}
	remote, err := s.remoteNoteReadOnly(ctx, layer, folder)
	if err != nil {
		return err
	}
	abs, _, _, err := s.resolveRel(verRel)
	if err != nil {
		return err
	}
	size, _ := dirSize(abs)
	lr := s.seals.LayerRecordOf(layer)
	wasSealed := lr != nil && lr.State == seal.StateSealed
	before := layerStateText(lr)
	digest := s.packingDigestOf(layer, folder)
	if s.seals.LockedInWindow(verRel) {
		// 0.9.1: an old version locked by an open unseal window goes
		// without closing the window.
		j := &featureCleanupJournal{Window: windowDrop, Layer: layer, Folder: folder, Reason: reason, Op: op, At: time.Now(), Size: size}
		session, werr := s.dropFromWindow(j, abs, func(before func(string) error) (string, string, error) {
			return s.moveFeatureToTrash(abs, verRel, before)
		}, s.afterFeatureTrashed)
		if werr != nil {
			s.auditOp(op.Login, op.IP, "清理旧功能版", verRel, s.sanitizePublic("失败（"+werr.detail+"）："+werr.Error()))
			return errors.New(s.sanitizePublic(werr.Error()))
		}
		tail := s.windowTailText(layer, op)
		superseded := s.supersedeV1SessionsFor(verRel)
		s.auditOp(op.Login, op.IP, "清理旧功能版", verRel, fmt.Sprintf(
			"成功（只删中转站，移入回收区 %s，保留 %d 天）；大小 %s；原因：%s；清理前层状态：%s；清理后层状态：%s；装箱单摘要：%s；%s；%s；作废入库会话 %d 个",
			session, featureCleanupRetentionDays, itoaBytes(size), reason, before, layerStateText(s.seals.LayerRecordOf(layer)), digest, tail, remote, superseded))
		return nil
	}
	j := &featureCleanupJournal{Layer: layer, Folder: folder, WasSealed: wasSealed, Reason: reason, Op: op, At: time.Now(), Size: size}
	if err := s.saveCleanupJournal(j); err != nil {
		return fmt.Errorf("写清理日志失败：%w", err)
	}
	if wasSealed {
		if err := s.seals.UnsealLayerMode(layer, op, seal.UnsealDelete, folder); err != nil {
			s.dropCleanupJournal(layer)
			return err
		}
	}
	session, dst, err := s.moveFeatureToTrash(abs, verRel, func(session string) error {
		// The session name is on disk before the move, so a kill
		// at any point leaves recovery able to find the folder.
		j.Session = session
		return s.saveCleanupJournal(j)
	})
	if err != nil {
		// rc6 B5 P2-1 & P2-2: if cross-volume move AND its rollback both failed,
		// partial files remain in the trash session. Register them in trashIdx so
		// they are never silently purged after 7 days, and mark the layer abnormal
		// instead of resealing over a half-moved folder.
		if errors.Is(err, upload.ErrMoveRollbackFailed) {
			if session != "" {
				s.trashIdx.recordReplace(session, verRel, trashNoteMoveRollbackFailed, op)
			}
			var abnormalErr error
			if wasSealed {
				abnormalErr = s.seals.MarkAbnormal(layer, "清理旧功能版跨盘移入失败且回滚未完成，需要人工处理")
			}
			s.dropCleanupJournal(layer)
			detail := "失败（跨盘移入回收区失败且回滚未完成，部分文件留在回收区 " + session + "，层已置为需要处理）：" + err.Error()
			if abnormalErr != nil {
				detail += "；标记异常失败：" + abnormalErr.Error()
			}
			s.auditOp(op.Login, op.IP, "清理旧功能版", verRel, s.sanitizePublic(detail))
			return errors.New(s.sanitizePublic(err.Error()))
		}
		rerr := s.resealAfterCleanup(layer, op, wasSealed)
		s.dropCleanupJournal(layer)
		s.auditOp(op.Login, op.IP, "清理旧功能版", verRel, s.sanitizePublic("失败（移入回收区失败，版本留在原位"+resealText(rerr, wasSealed)+"）："+err.Error()))
		return errors.New(s.sanitizePublic(err.Error()))
	}
	s.afterFeatureTrashed(session, verRel, size, op)
	if rerr := s.resealAfterCleanup(layer, op, wasSealed); rerr != nil {
		// Put the folder back and seal again: the layer ends as it began.
		back := s.restoreFeatureFromTrash(session, dst, abs, verRel, size)
		var r2 error
		if back == nil {
			r2 = s.resealAfterCleanup(layer, op, wasSealed)
		} else {
			// rc6 B5 P2-1 & P2-2: restore failed -> keep registered in trashIdx
			// and stop the layer in abnormal ("需要处理") instead of resealing.
			s.trashIdx.recordReplace(session, verRel, trashNoteResealRollbackFailed, op)
			if wasSealed {
				r2 = s.seals.MarkAbnormal(layer, "清理旧功能版重封失败且版本未能移回原位，需要人工处理")
			}
		}
		s.dropCleanupJournal(layer)
		detail := "失败（重封未通过：" + rerr.Error() + "）；版本"
		if back == nil {
			detail += "已移回原位" + resealText(r2, wasSealed)
		} else {
			detail += "未能移回原位（" + back.Error() + "），仍在回收区 " + session + "，类型层已置为需要处理"
		}
		s.auditOp(op.Login, op.IP, "清理旧功能版", verRel, s.sanitizePublic(detail))
		return errors.New(s.sanitizePublic(rerr.Error()))
	}
	s.dropCleanupJournal(layer)
	superseded := s.supersedeV1SessionsFor(verRel)
	after := layerStateText(s.seals.LayerRecordOf(layer))
	others := "其余版本摘要不变（重封校验通过）"
	if !wasSealed {
		others = "类型层未封版，无需重封"
		if s.seals.UnsealModeOf(layer) == seal.UnsealDelete {
			others = s.windowTailText(layer, op)
			after = layerStateText(s.seals.LayerRecordOf(layer))
		}
	}
	s.auditOp(op.Login, op.IP, "清理旧功能版", verRel, fmt.Sprintf(
		"成功（只删中转站，移入回收区 %s，保留 %d 天）；大小 %s；原因：%s；清理前层状态：%s；清理后层状态：%s；装箱单摘要：%s；%s；%s；作废入库会话 %d 个",
		session, featureCleanupRetentionDays, itoaBytes(size), reason, before, after, digest, others, remote, superseded))
	return nil
}

func resealText(err error, wasSealed bool) string {
	switch {
	case !wasSealed:
		return ""
	case err == nil:
		return "，类型层已重封"
	default:
		return "，类型层重封失败：" + err.Error() + "，须系统管理员处理"
	}
}

// resealAfterCleanup reseals a layer that was sealed before the
// cleanup (a no-op otherwise).
func (s *Server) resealAfterCleanup(layer string, op users.Operator, wasSealed bool) error {
	if !wasSealed {
		return nil
	}
	_, _, err := s.seals.SealLayerBy(layer, op, nil)
	if err == nil {
		s.warmSealedLayerPkgIndexes(layer)
	}
	if errors.Is(err, seal.ErrNoVersionFolders) {
		// The last version left (redesign v2 batch 4 review P1-1):
		// nothing to reseal, the layer goes back to plain unsealed.
		return s.seals.ReleaseEmptyAfterDelete(layer, op)
	}
	return err
}

// moveFeatureToTrash moves one version folder into a fresh
// featureCleanupTag session. 功能版本 are not captured before delete
// (rc6 B1), so no pending capture is registered.
func (s *Server) moveFeatureToTrash(abs, rel string, beforeMove func(session string) error) (session, dst string, err error) {
	s.trashMu.RLock()
	defer s.trashMu.RUnlock()
	session, err = upload.NewTrashSession(s.trashDir, featureCleanupTag)
	if err != nil {
		return "", "", err
	}
	if err := beforeMove(session); err != nil {
		_ = os.RemoveAll(filepath.Join(s.trashDir, session))
		return "", "", fmt.Errorf("写清理日志失败：%w", err)
	}
	dst, err = upload.MoveIntoTrashSession(s.trashDir, session, abs, rel)
	if err != nil {
		// Only an empty session goes: a failed cross-volume rollback
		// may have left files there, and those must never be deleted.
		if sessDir := filepath.Join(s.trashDir, session); !subtreeHasRegularFile(sessDir) {
			_ = os.RemoveAll(sessDir)
		}
		return "", "", err
	}
	return session, dst, nil
}

// afterFeatureTrashed books a moved folder exactly like a version
// delete: uploader metadata, trash index, usage, old snapshots.
func (s *Server) afterFeatureTrashed(session, rel string, size int64, op users.Operator) {
	_ = s.seals.Forget(rel)
	_ = s.filemeta.ToTrash(session, rel)
	s.space.AddUsage(rel, -size)
	if s.diffs != nil {
		s.diffs.MarkSourceDeleted(rel, true)
	}
	// Last: recovery reads a trash index entry as "already booked".
	s.trashIdx.record(session, rel, op)
}

// restoreFeatureFromTrash undoes moveFeatureToTrash + afterFeatureTrashed.
func (s *Server) restoreFeatureFromTrash(session, dst, abs, rel string, size int64) error {
	s.trashMu.Lock()
	defer s.trashMu.Unlock()
	if err := os.MkdirAll(filepath.Dir(abs), 0o755); err != nil {
		return err
	}
	if err := upload.MoveOutOfTrash(s.trashDir, s.cfg.Storage.TmpDir, dst, abs); err != nil {
		return err
	}
	sessDir := filepath.Join(s.trashDir, session)
	if !subtreeHasRegularFile(sessDir) {
		_ = os.RemoveAll(sessDir)
	}
	_ = s.filemeta.FromTrash(session, rel)
	s.trashIdx.forget(session)
	s.space.AddUsage(rel, size)
	if s.diffs != nil {
		s.diffs.MarkSourceDeleted(rel, false)
	}
	return nil
}

// recoverFeatureCleanups finishes cleanups a kill interrupted: the
// layer is resealed when it is still inside the delete window this
// action opened, and a folder already in the trash gets its trash
// index entry. Runs once at start-up.
func (s *Server) recoverFeatureCleanups() {
	des, err := os.ReadDir(s.cleanupJournalDir())
	if err != nil {
		return
	}
	for _, de := range des {
		if de.IsDir() || !strings.HasSuffix(de.Name(), ".json") {
			continue
		}
		p := filepath.Join(s.cleanupJournalDir(), de.Name())
		raw, err := os.ReadFile(p)
		var j featureCleanupJournal
		if err != nil || json.Unmarshal(raw, &j) != nil || j.Layer == "" {
			_ = os.Remove(p)
			continue
		}
		verRel := j.Layer + "/" + j.Folder
		if j.Window != "" {
			s.recoverWindowJournal(&j)
			continue
		}
		where := "原位"
		if j.Session != "" {
			sessDir := filepath.Join(s.trashDir, j.Session)
			if _, err := os.Stat(filepath.Join(sessDir, filepath.FromSlash(verRel))); err == nil {
				where = "回收区 " + j.Session
				if _, ok := s.trashIdx.lookup(j.Session); !ok {
					// Killed between the move and the booking: book it now.
					if j.Kind == journalKindDelete {
						s.afterVersionTrashed(j.Session, verRel, j.Size, j.Op)
					} else {
						s.afterFeatureTrashed(j.Session, verRel, j.Size, j.Op)
					}
					where += "（已补记回收区、空间占用）"
				}
			} else if !subtreeHasRegularFile(sessDir) {
				// Killed before the move: drop the empty session.
				_ = os.RemoveAll(sessDir)
			}
		}
		detail := "启动恢复：版本在" + where
		lr := s.seals.LayerRecordOf(j.Layer)
		if j.WasSealed && lr != nil && lr.Guard != nil && lr.Guard.Mode == seal.UnsealDelete && lr.Guard.Target == j.Folder {
			if lr.State == seal.StateAbnormal {
				detail += "；类型层处于“需要处理”，须系统管理员核对后清除"
			} else if serr := s.resealAfterCleanup(j.Layer, users.Operator{Login: "system"}, true); serr != nil {
				detail += "；重封失败：" + s.sanitizePublic(serr.Error()) + "，须系统管理员处理"
			} else if now := s.seals.LayerRecordOf(j.Layer); now != nil && now.State == seal.StateSealed {
				detail += "；类型层已重封"
			} else {
				detail += "；本层已无版本，回到未封版"
			}
		} else {
			detail += "；类型层状态 " + layerStateText(lr) + "，无需重封"
		}
		_ = os.Remove(p)
		s.auditOp("system", "-", j.auditAction(), verRel, detail)
	}
}

// purgeFeatureCleanupTrash removes 清理旧功能版 sessions past their
// 7-day retention (with the same per-session reconciliation as
// purgeTrashRetention).
func (s *Server) purgeFeatureCleanupTrash(now time.Time) int {
	s.trashMu.Lock()
	removed := upload.CleanupTrashSessionsSkip(s.trashDir, featureCleanupRetentionDays, now, func(name string) bool {
		return !isFeatureCleanupSession(name) || s.trashIdx.needsReview(name) ||
			(s.diffs != nil && s.diffs.PendingBusy(name))
	})
	s.trashMu.Unlock()
	for _, name := range removed {
		s.filemeta.DropTrashSession(name)
		s.trashIdx.forget(name)
		s.space.TakeArchive(name)
	}
	return len(removed)
}

// isFeatureCleanupSession: "<ts>-fclean" or "<ts>-fclean-<n>".
func isFeatureCleanupSession(name string) bool {
	if len(name) < 16 {
		return false
	}
	tag := name[16:]
	return tag == featureCleanupTag || strings.HasPrefix(tag, featureCleanupTag+"-")
}

// handleTrashRelease serves POST /api/trash/release {session,
// confirm}: a system admin frees one trash item at once (R6-6).
func (s *Server) handleTrashRelease(w http.ResponseWriter, r *http.Request) {
	ac, ok := s.guardWrite(w, r)
	if !ok {
		return
	}
	if !s.requireAdmin(w, r, ac) {
		return
	}
	var req struct {
		Session string `json:"session"`
		Confirm string `json:"confirm"`
	}
	if err := json.NewDecoder(io.LimitReader(r.Body, 1<<20)).Decode(&req); err != nil {
		writeJSONError(w, http.StatusBadRequest, "请求体不是合法 JSON")
		return
	}
	if req.Session == "" || strings.ContainsAny(req.Session, `/\`) || req.Session == "." || req.Session == ".." {
		writeJSONError(w, http.StatusBadRequest, "回收项不合法")
		return
	}
	// Look up under the lock so two releases (or a release and the
	// retention purge) cannot both succeed and both audit.
	s.trashMu.Lock()
	it, ok := s.findTrashItem(req.Session)
	if !ok {
		s.trashMu.Unlock()
		writeJSONError(w, http.StatusNotFound, "回收项不存在")
		return
	}
	if req.Confirm != baseName(it.Rel) {
		s.trashMu.Unlock()
		writeCodedError(w, http.StatusBadRequest, "confirm_mismatch", "二次确认失败：请输入「"+baseName(it.Rel)+"」", "")
		return
	}
	if s.diffs != nil && s.diffs.PendingBusy(req.Session) {
		s.trashMu.Unlock()
		writeJSONError(w, http.StatusConflict, "该项正在建比对快照，稍后再释放")
		return
	}
	err := os.RemoveAll(filepath.Join(s.trashDir, req.Session))
	s.trashMu.Unlock()
	if err != nil {
		msg := s.sanitizePublic(err.Error())
		s.auditOp(ac.User, clientIP(r), "立即释放空间", it.Rel, "失败: "+msg)
		writeJSONError(w, http.StatusInternalServerError, "释放失败: "+msg)
		return
	}
	_ = s.filemeta.DropTrashSession(req.Session)
	s.trashIdx.forget(req.Session)
	_, _ = s.space.TakeArchive(req.Session)
	s.auditOp(ac.User, clientIP(r), "立即释放空间", it.Rel, "成功，回收项 "+req.Session+" 已物理删除，释放 "+itoaBytes(it.Size))
	writeJSON(w, http.StatusOK, map[string]any{"released": req.Session, "size": it.Size})
}
