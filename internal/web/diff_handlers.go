package web

// N9-05 (comparison snapshots & file-level diff), N9-06 (SQL change list),
// and N9-07 (version card diff summaries) HTTP handlers and post-seal async hook.

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strings"

	"version-relay/internal/access"
	"version-relay/internal/diffstore"
	"version-relay/internal/ioprio"
	"version-relay/internal/seal"
)

func (s *Server) canReadFeature(r *http.Request, feature string) bool {
	if s.accessPolicy == nil {
		return false
	}
	_, loggedIn := s.currentSession(r)
	dec := s.accessPolicy.EvaluateRead(feature, loggedIn, clientIP(r))
	return dec.Allowed
}

// triggerSealedLayerDiffs captures a snapshot of every version folder inside
// a newly sealed type layer. Since 0.9.4 nothing is compared until a person
// asks for it (compare_handlers.go).
// Runs in a background goroutine so sealing latency is not extended (N9-05 ③).
func (s *Server) triggerSealedLayerDiffs(layerRel string) { s.queueLayerDiffs(layerRel, false) }

// resumePendingDiffs takes up the versions whose snapshot was still to be
// taken from before a restart: the queue behind them ended with the process.
// A layer unsealed meanwhile is captured when it is sealed again.
func (s *Server) resumePendingDiffs() {
	if s.diffs == nil || s.seals == nil {
		return
	}
	done := map[string]bool{}
	for _, rel := range s.diffs.UncapturedPendingCards() {
		layer, ok := seal.GoverningLayer(rel)
		if !ok || done[layer] {
			continue
		}
		done[layer] = true
		if lr := s.seals.LayerRecordOf(layer); lr != nil && lr.State == seal.StateSealed {
			s.queueLayerDiffs(layer, true)
		}
	}
}

// queueLayerDiffs captures the versions of a sealed layer in
// the background; onlyPending leaves alone those whose card is settled.
func (s *Server) queueLayerDiffs(layerRel string, onlyPending bool) {
	if s.diffs == nil || !s.accessPolicy.FeatureEnabled(access.FeatureDiff) {
		return
	}
	// rc6 B1: only 正式版本 are compared; a 功能版本 layer is not
	// captured at all (no snapshot, no card).
	if diffstore.IsFeatureLayerRel(layerRel) {
		return
	}
	// rc5 §12.3: while the diff data cannot be written (failed
	// migration), remember the layer; it is captured after a retry.
	// Sealing itself never waits on or fails because of this.
	if paused, _ := s.diffs.Degraded(); paused {
		s.diffs.NotePausedLayer(strings.Trim(strings.ReplaceAll(layerRel, "\\", "/"), "/"))
		return
	}
	abs, fi, _, err := s.resolveRel(layerRel)
	if err != nil || !fi.IsDir() {
		return
	}
	entries, err := os.ReadDir(abs)
	if err != nil {
		return
	}
	layerRel = strings.Trim(strings.ReplaceAll(layerRel, "\\", "/"), "/")
	// rc5 §3.2: a version whose current snapshot already matches the
	// seal record's folder digest (same rules) is neither captured
	// again nor has its card recomputed, unless the card still waits.
	digests := map[string]string{}
	if s.seals != nil {
		if rec := s.seals.LayerStatus(layerRel).Record; rec != nil {
			for _, fd := range rec.Folders {
				digests[fd.Name] = fd.Digest
			}
		}
	}
	var folders []string
	for _, e := range entries {
		if e.IsDir() && !strings.HasPrefix(e.Name(), ".") {
			verRel := layerRel + "/" + e.Name()
			cs, ok := s.diffs.GetCardSummary(verRel)
			pending := ok && cs.WantsCapture()
			if !pending && (onlyPending || s.diffs.Reusable(verRel, digests[e.Name()])) {
				continue
			}
			folders = append(folders, e.Name())
		}
	}
	if len(folders) == 0 {
		return
	}

	for _, name := range folders {
		_ = s.diffs.BeginCapture(layerRel + "/" + name)
	}

	// Close waits for the version being captured, not for the rest: a
	// write after the stores are closed would hit files the next
	// instance may already own.
	s.goBackground(func() {
		ioprio.Background("snapshot", func() {
			for _, name := range folders {
				select {
				case <-s.stopCleanup:
					return
				default:
				}
				s.captureVersionFolder(layerRel+"/"+name, filepath.Join(abs, name), digests[name])
			}
		})
	})
}

// captureVersionFolder takes the snapshot of one version folder. digest is
// the seal record's, or empty to work it out while capturing.
func (s *Server) captureVersionFolder(verRel, verAbs, digest string) {
	snap, _, err := s.diffs.CaptureFolderDigest(verRel, verAbs, "seal", digest)
	if err != nil {
		cause := s.captureCause(err)
		_ = s.diffs.FailCapture(verRel, cause)
		if s.captureFailed(verRel) {
			s.auditOp("-", "-", "准备比对数据失败", verRel, cause)
		}
		return
	}
	s.captureDone(verRel)
	_ = s.diffs.Captured(snap.Meta)
	// rc5 §6.1: re-index this version now (the seal task runs off the
	// request path) so its classes come from the new snapshot at once.
	s.scanSearch(snap.Meta.VersionRel, true, false)
}

// handleDiffPage serves GET /diff and GET /diff/{id} (HTML diff report & snapshot console).
func (s *Server) handleDiffPage(w http.ResponseWriter, r *http.Request) {
	reportID := strings.TrimSpace(r.PathValue("id"))
	if _, ok := s.guardFeatureRead(w, r, access.FeatureDiff, "diff/"+reportID, true); !ok {
		return
	}
	ch := s.chrome(r)
	data := struct {
		pageChrome
		ReportID      string
		CanViewSQL    bool
		CanManageDiff bool
		DiffPaused    string
		ConfigUnread  bool
	}{
		pageChrome:    ch,
		ReportID:      reportID,
		DiffPaused:    s.diffPausedText(),
		ConfigUnread:  s.diffs.ConfigUnread() != nil,
		CanViewSQL:    s.canReadFeature(r, access.FeatureSQLList),
		CanManageDiff: ch.LoggedIn,
	}
	var buf bytes.Buffer
	if err := s.tmpl.ExecuteTemplate(&buf, "diff.html", data); err != nil {
		writePlainError(w, http.StatusInternalServerError, "渲染比对页面失败: "+s.sanitizePublic(err.Error()))
		return
	}
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	_, _ = w.Write(buf.Bytes())
}

// filterDiffReportForCaller enforces FeatureSQLList on any Report returned to
// a caller. When the caller lacks SQL permission, all SQL-change-list fields
// are cleared on a shallow copy so the persisted Report is never mutated.
// Note: FeatureSQLList scopes the structured SQL change list only; file-level
// line_diff content for callers with FeatureDiff remains unchanged.
func (s *Server) filterDiffReportForCaller(r *http.Request, rep *diffstore.Report) (*diffstore.Report, bool) {
	canSQL := s.canReadFeature(r, access.FeatureSQLList)
	if rep == nil {
		return rep, canSQL
	}
	if !canSQL {
		rep = rep.WithoutSQL()
	}
	if _, in := s.currentSession(r); !in && rep.By != "" {
		cp := *rep
		cp.By = ""
		rep = &cp
	}
	return rep, canSQL
}

// cardForCaller is the card as the caller may see it: the SQL list has its
// own permission, and visitors do not see who compared.
func (s *Server) cardForCaller(r *http.Request, c *diffstore.CardSummary) *diffstore.CardSummary {
	if !s.canReadFeature(r, access.FeatureSQLList) {
		c = c.WithoutSQL()
	}
	if _, in := s.currentSession(r); !in {
		cp := *c
		cp.ComparedBy, cp.JobBy = "", ""
		cp.History = slices.Clone(cp.History)
		for i := range cp.History {
			cp.History[i].By = ""
		}
		c = &cp
	}
	return c
}

// handleDiffReportAPI serves GET /api/diff/report?id=<reportID>.
func (s *Server) handleDiffReportAPI(w http.ResponseWriter, r *http.Request) {
	id := strings.TrimSpace(r.URL.Query().Get("id"))
	if _, ok := s.guardFeatureRead(w, r, access.FeatureDiff, "diff-report/"+id, false); !ok {
		return
	}
	rep, err := s.diffs.LoadReport(id)
	if err != nil {
		if errors.Is(err, diffstore.ErrReportNotFound) {
			writeJSONError(w, http.StatusNotFound, "未找到对应的比对报告")
			return
		}
		writeJSONError(w, http.StatusInternalServerError, s.sanitizePublic(err.Error()))
		return
	}
	rep, canSQL := s.filterDiffReportForCaller(r, rep)
	writeJSON(w, http.StatusOK, map[string]any{
		"report":  rep,
		"can_sql": canSQL,
		// rc5 §2.2(4): the report stays readable after its snapshots
		// are recycled, but no new comparison can start from them.
		"snapshot_recycled": s.diffs.ReportSnapshotsRecycled(rep),
		"lines":             s.reportLinesFor(r, rep),
		"sql_count":         len(rep.SQLChanges),
		"space":             s.diffs.SpaceSummary(),
	})
}

// handleDiffSQLAPI serves GET /api/diff/sql?id=<reportID> (guarded specifically by FeatureSQLList).
func (s *Server) handleDiffSQLAPI(w http.ResponseWriter, r *http.Request) {
	id := strings.TrimSpace(r.URL.Query().Get("id"))
	if _, ok := s.guardFeatureRead(w, r, access.FeatureSQLList, "diff-sql/"+id, false); !ok {
		return
	}
	rep, err := s.diffs.LoadReport(id)
	if err != nil {
		if errors.Is(err, diffstore.ErrReportNotFound) {
			writeJSONError(w, http.StatusNotFound, "未找到对应的比对报告")
			return
		}
		writeJSONError(w, http.StatusInternalServerError, s.sanitizePublic(err.Error()))
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"report_id":   rep.ID,
		"old_version": rep.OldSnapshot.VersionName,
		"new_version": rep.NewSnapshot.VersionName,
		"total":       len(rep.SQLChanges),
		"sql_changes": rep.SQLChanges,
		"sql_groups":  rep.SQLGroups,
		// rc5 §4.3(2)(5)(7)
		"ddl_changes": rep.SQLDDLChanges,
		"modules":     rep.SQLModules,
		"unparsable":  rep.SQLUnparsable,
		"unscanned":   rep.SQLUnscanned,
		"partial":     rep.SQLPartial,
		"legacy":      rep.SQLLegacy,
	})
}

// handleDiffCardsAPI serves GET /api/diff/cards?layer=<layerRel> (N9-07 version card summaries).
func (s *Server) handleDiffCardsAPI(w http.ResponseWriter, r *http.Request) {
	layer := strings.TrimSpace(r.URL.Query().Get("layer"))
	if _, ok := s.guardFeatureRead(w, r, access.FeatureDiff, "diff-cards/"+layer, false); !ok {
		return
	}
	cards := s.diffs.ListCardsInLayer(layer)
	if diffstore.IsFeatureLayerRel(layer) {
		cards = map[string]*diffstore.CardSummary{} // rc6 B1: no 功能版本 cards
	}
	canSQL := s.canReadFeature(r, access.FeatureSQLList)
	s.diffs.CardNotes(cards)
	for k, cs := range cards {
		cards[k] = s.cardForCaller(r, cs)
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"layer":   layer,
		"can_sql": canSQL,
		"cards":   cards,
	})
}

// handleDiffSnapshotsAPI serves GET /api/diff/snapshots[?chain=...].
func (s *Server) handleDiffSnapshotsAPI(w http.ResponseWriter, r *http.Request) {
	chain := strings.TrimSpace(r.URL.Query().Get("chain"))
	if _, ok := s.guardFeatureRead(w, r, access.FeatureDiff, "diff-snapshots", false); !ok {
		return
	}
	// rc5 §3.2: current snapshots only (one per version); system
	// administrators may add include_superseded=1 to investigate.
	all := r.URL.Query().Get("include_superseded") == "1" && s.chrome(r).IsAdmin
	out := []diffstore.SnapshotMeta{}
	for _, m := range s.diffs.ListSnapshotsAll(chain, all) {
		if m.LayerType != diffstore.LayerFeature { // rc6 B1: old ones are no longer shown
			out = append(out, m.Slim())
		}
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"snapshots": out,
		"space":     s.diffs.SpaceSummary(),
	})
}

// handleDiffProduction serves POST /api/diff/production (mark/unmark "已上生产" + audit).
func (s *Server) handleDiffProduction(w http.ResponseWriter, r *http.Request) {
	ac, ok := s.guardWrite(w, r)
	if !ok {
		return
	}
	var req struct {
		SnapshotID string `json:"snapshot_id"`
		Production bool   `json:"production"`
	}
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 16<<10)).Decode(&req); err != nil {
		writeJSONError(w, http.StatusBadRequest, "请求体不是合法 JSON")
		return
	}
	// v1.5: setting 已上生产 stays with version admins; cancelling it
	// (which re-opens the version to the delete guard) is admin-only.
	if !req.Production && !s.requireAdmin(w, r, ac) {
		return
	}
	meta, err := s.diffs.SetProduction(strings.TrimSpace(req.SnapshotID), req.Production, ac.User)
	if err != nil {
		if errors.Is(err, diffstore.ErrFeatureProduction) {
			writeCodedError(w, http.StatusConflict, "production_feature", "功能版本不能标已上生产", "")
			return
		}
		if errors.Is(err, diffstore.ErrSnapshotNotFound) {
			writeJSONError(w, http.StatusNotFound, "所选快照不存在")
			return
		}
		writeJSONError(w, http.StatusInternalServerError, s.sanitizePublic(err.Error()))
		return
	}
	action := "撤销已上生产"
	if req.Production {
		action = "标记已上生产"
	}
	s.auditOp(ac.User, clientIP(r), action, meta.VersionRel, "snapshot="+meta.ID)
	writeJSON(w, http.StatusOK, map[string]any{
		"snapshot": meta.Slim(),
		"space":    s.diffs.SpaceSummary(),
	})
}

// handleDiffBaselineUpload serves POST /api/diff/baseline-upload (upload an old zip package
// solely to create a baseline snapshot without modifying live version storage).
func (s *Server) handleDiffBaselineUpload(w http.ResponseWriter, r *http.Request) {
	ac, ok := s.guardWrite(w, r)
	if !ok {
		return
	}
	if !s.accessPolicy.FeatureEnabled(access.FeatureDiff) {
		writeJSONError(w, http.StatusForbidden, "版本比对功能已由系统管理员关闭")
		return
	}
	if err := r.ParseMultipartForm(64 << 20); err != nil {
		writeJSONError(w, http.StatusBadRequest, "上传表单解析失败")
		return
	}
	versionRel := strings.TrimSpace(r.FormValue("version_rel"))
	if versionRel == "" || strings.Contains(versionRel, "..") {
		writeJSONError(w, http.StatusBadRequest, "请填写合法的基线版本路径")
		return
	}
	if diffstore.IsFeatureVersionRel(versionRel) {
		writeCodedError(w, http.StatusConflict, "diff_formal_only", diffstore.ErrFeatureNoDiff.Error(), "")
		return
	}
	f, _, err := r.FormFile("file")
	if err != nil {
		writeJSONError(w, http.StatusBadRequest, "请选择要上传的旧包 ZIP 文件")
		return
	}
	defer f.Close()
	raw, err := io.ReadAll(io.LimitReader(f, (128<<20)+1))
	if err != nil {
		writeJSONError(w, http.StatusBadRequest, "读取上传文件失败")
		return
	}
	if len(raw) > 128<<20 {
		writeJSONError(w, http.StatusRequestEntityTooLarge, "基线包超过单次上传上限（128 MB）")
		return
	}
	snap, err := s.diffs.CaptureBaselineZip(versionRel, raw)
	if err != nil {
		writeJSONError(w, http.StatusBadRequest, s.sanitizePublic(err.Error()))
		return
	}
	s.auditOp(ac.User, clientIP(r), "上传基线快照", snap.Meta.VersionRel, "snapshot="+snap.Meta.ID)
	writeJSON(w, http.StatusOK, map[string]any{
		"snapshot": snap.Meta.Slim(),
		"space":    s.diffs.SpaceSummary(),
	})
}

// configUnread refuses to show or change settings that could not be read:
// the form would show the defaults and save them over the real ones.
func (s *Server) configUnread(w http.ResponseWriter) bool {
	err := s.diffs.ConfigUnread()
	if err != nil {
		writeJSONError(w, http.StatusServiceUnavailable, s.sanitizePublic(err.Error()))
	}
	return err != nil
}

// handleAdminDiffConfigGet serves POST /api/admin/diff/config/get (sysadmin only).
func (s *Server) handleAdminDiffConfigGet(w http.ResponseWriter, r *http.Request) {
	if _, ok := s.guardAdmin(w, r); !ok || s.configUnread(w) {
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"config": s.diffs.Config(),
		"space":  s.diffs.SpaceSummary(),
	})
}

// handleAdminDiffConfigSet serves POST /api/admin/diff/config/set (sysadmin only).
func (s *Server) handleAdminDiffConfigSet(w http.ResponseWriter, r *http.Request) {
	ac, ok := s.guardAdmin(w, r)
	if !ok || s.configUnread(w) {
		return
	}
	cfg := s.diffs.Config() // fields the form does not send keep their value
	oldCfg := s.diffs.Config()
	oldRule := strings.TrimSpace(cfg.VersionPattern)
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 256<<10)).Decode(&cfg); err != nil {
		writeJSONError(w, http.StatusBadRequest, "请求体不是合法 JSON")
		return
	}
	cfg.VersionPattern = strings.TrimSpace(cfg.VersionPattern)
	ruleChanged := cfg.VersionPattern != oldRule
	if ruleChanged {
		if err := diffstore.CheckVersionRule(cfg.VersionPattern); err != nil {
			writeJSONError(w, http.StatusBadRequest, err.Error())
			return
		}
	}
	if err := s.diffs.SaveConfig(cfg); err != nil {
		writeJSONError(w, http.StatusBadRequest, s.sanitizePublic(err.Error()))
		return
	}
	if ruleChanged {
		s.applyNewVersionRule(ac.User, clientIP(r), oldRule, cfg.VersionPattern)
	}
	if now := s.diffs.Config(); !slices.Equal(now.OwnModules, oldCfg.OwnModules) ||
		(now.OwnModules == nil) != (oldCfg.OwnModules == nil) ||
		now.OwnModules == nil && !slices.Equal(now.OwnJarPrefixes, oldCfg.OwnJarPrefixes) {
		s.ownJarsChanged()
	}
	s.diffs.RunRetention()
	cfg = s.diffs.Config()
	s.auditOp(ac.User, clientIP(r), "比对规则设置", "diff-config",
		fmt.Sprintf("own_modules=%s prefixes=%s max_bytes=%d grace_days=%d sql_exclude=%s", strings.Join(cfg.OwnModules, ","), strings.Join(cfg.OwnJarPrefixes, ","), cfg.MaxSpaceBytes, cfg.GraceDays, strings.Join(cfg.SQLExcludePackages, ",")))
	writeJSON(w, http.StatusOK, map[string]any{
		"config": s.diffs.Config(),
		"space":  s.diffs.SpaceSummary(),
	})
}

// diffPausedText is the degraded-mode banner text ("" when normal).
func (s *Server) diffPausedText() string {
	if s.diffs == nil {
		return ""
	}
	if paused, why := s.diffs.Degraded(); paused {
		return s.sanitizePublic(why)
	}
	return ""
}

// auditDroppedBaselines records manual baselines that fit no chain any more.
func (s *Server) auditDroppedBaselines() {
	for _, db := range s.diffs.TakeDroppedBaselines() {
		s.auditOp("system", "-", "比对基线迁移清理", db.OldKey,
			"丢弃孤儿手动基线 baseline="+db.BaselineID+"（"+db.Reason+"）")
	}
}

// auditDiffMigration records the last migration attempt and, once
// the store is writable, captures the layers sealed while paused.
func (s *Server) auditDiffMigration() {
	if ev := s.diffs.TakeMigrationEvent(); ev != nil {
		backup := filepath.Base(ev.BackupDir)
		if ev.Failed {
			s.auditOp("system", "-", "比对数据迁移失败", "diff/state.json",
				"新比对已暂停，旧快照与报告照常可看；state.json 未改动；原因："+s.sanitizePublic(ev.Err))
		} else {
			s.auditOp("system", "-", "比对数据迁移完成", "vr.db",
				fmt.Sprintf("快照 %d、报告 %d、卡片 %d；升级前备份 %s", ev.Snapshots, ev.Reports, ev.Cards, backup))
		}
	}
	// Orphan chain baselines dropped by ReconcileLegacyChains, which runs
	// at start or, after a degraded start, on a successful retry.
	s.auditDroppedBaselines()
	// rc6 B1: 功能版本 lost their 已上生产 marks and cards.
	fm := s.diffs.TakeFeatureMigration()
	for _, m := range fm.ProductionCleared {
		s.auditOp("system", "-", "取消已上生产", m.VersionRel,
			"rc6 迁移：功能版本不应有已上生产标记（原标记人 "+m.ProductionBy+"）snapshot="+m.ID)
	}
	if fm.CardsHidden > 0 {
		s.auditOp("system", "-", "功能版本比对停用", "diff",
			fmt.Sprintf("rc6 迁移：%d 个功能版本的比对结论不再显示（快照与报告按保留规则自然回收）", fm.CardsHidden))
	}
	// rc5 §3.2 one-time merge of duplicate snapshots per version.
	if n := s.diffs.TakeSupersededByMerge(); n > 0 {
		s.auditOp("system", "-", "比对快照归并", "diff",
			fmt.Sprintf("同一版本的重复快照 %d 份已标为“已被替代”（文件未删除，按保留规则回收）", n))
	}
	for _, layer := range s.diffs.TakePausedLayers() {
		s.auditOp("system", "-", "比对数据补拍", layer, "迁移暂停期间封版的类型层，补拍快照")
		s.triggerSealedLayerDiffs(layer)
	}
}

// handleDiffMigrateRetry serves POST /api/diff/migrate-retry (sysadmin).
func (s *Server) handleDiffMigrateRetry(w http.ResponseWriter, r *http.Request) {
	ac, ok := s.guardAdmin(w, r)
	if !ok {
		return
	}
	err := s.diffs.RetryMigration()
	s.auditOp(ac.User, clientIP(r), "比对数据迁移重试", "vr.db", map[bool]string{true: "成功", false: "失败"}[err == nil])
	s.auditDiffMigration()
	if err != nil {
		writeJSONError(w, http.StatusInternalServerError, "重试失败："+s.sanitizePublic(err.Error()))
		return
	}
	s.comparisonResumed()
	writeJSON(w, http.StatusOK, map[string]any{"ok": true})
}
