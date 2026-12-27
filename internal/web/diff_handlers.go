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

// triggerSealedLayerDiffs launches asynchronous snapshot capture + chain/feature
// comparison for every version folder inside a newly sealed type layer (N9-05/06/07).
// Runs in a background goroutine so sealing latency is not extended (N9-05 ③).
func (s *Server) triggerSealedLayerDiffs(layerRel string) { s.queueLayerDiffs(layerRel, false) }

// resumePendingDiffs takes up the versions whose card still says 比对中
// from before a restart: the queue behind them ended with the process.
// A layer unsealed meanwhile is compared when it is sealed again.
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

// queueLayerDiffs captures and compares the versions of a sealed layer in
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
			pending := ok && cs.State == "pending"
			if !pending && (onlyPending || s.diffs.Reusable(verRel, digests[e.Name()])) {
				continue
			}
			folders = append(folders, e.Name())
		}
	}
	if len(folders) == 0 {
		return
	}

	// Immediately mark each folder's card as "pending" ("比对中") before spawning async work.
	for _, name := range folders {
		verRel := layerRel + "/" + name
		_ = s.diffs.SetCardSummary(&diffstore.CardSummary{
			VersionRel:  verRel,
			VersionName: name,
			State:       "pending",
			SummaryText: "比对中",
		})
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
				s.captureAndDiffVersionFolderDigest(layerRel+"/"+name, filepath.Join(abs, name), digests[name])
			}
		})
	})
}

// captureAndDiffVersionFolder captures a snapshot for one version folder and
// runs automatic chain comparison (plus formal-vs-last-feature comparison when
// applicable), updating its N9-07 card summary.
func (s *Server) captureAndDiffVersionFolder(verRel, verAbs string) {
	s.captureAndDiffVersionFolderDigest(verRel, verAbs, "")
}

// captureAndDiffVersionFolderDigest is captureAndDiffVersionFolder with
// the seal record's folder digest (empty: computed while capturing).
func (s *Server) captureAndDiffVersionFolderDigest(verRel, verAbs, digest string) {
	_, _, _, verName := diffstore.ParseLayerFromVersionRel(verRel)
	// Reuse was ruled out above; capture, keeping the seal digest.
	snap, _, err := s.diffs.CaptureFolderDigest(verRel, verAbs, "seal", digest)
	if err != nil {
		_ = s.diffs.SetCardSummary(&diffstore.CardSummary{
			VersionRel:  verRel,
			VersionName: verName,
			State:       "failed",
			Error:       s.sanitizePublic(err.Error()),
		})
		return
	}

	// rc6 B1: a 正式版本 gets two conclusions (same batch, earlier
	// batch); BuildCard returns nil for anything else.
	if cs := s.diffs.BuildCard(snap.Meta); cs != nil {
		cs.Error = s.sanitizePublic(cs.Error)
		cs.SameBatchError = s.sanitizePublic(cs.SameBatchError)
		_ = s.diffs.SetCardSummary(cs)
	}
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
	}{
		pageChrome:    ch,
		ReportID:      reportID,
		DiffPaused:    s.diffPausedText(),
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
	if rep == nil || canSQL {
		return rep, canSQL
	}
	cp := *rep
	cp.SQLChanges = nil
	cp.SQLGroups = nil
	cp.SQLDDLChanges = nil
	cp.SQLModules = nil
	cp.SQLUnparsable = nil
	cp.SQLUnscanned = nil
	cp.SQLPartial = false
	cp.SQLLegacy = false
	cp.SummaryText = diffstore.FormatCardSummaryWithoutSQL(len(cp.Added), len(cp.Modified), len(cp.Deleted))
	if cp.DecompileTimedOut > 0 {
		cp.SummaryText += fmt.Sprintf("（%d 个类反编译超时，已退回摘要比对）", cp.DecompileTimedOut)
	}
	return &cp, false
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
		"lines":             s.cardLinesFor(rep),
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
	if !canSQL {
		for k, cs := range cards {
			cp := *cs
			if cp.State == "ready" && cp.ReportID != "" {
				cp.SummaryText = diffstore.CardLine(cp.BaselineLabel, cp.AddedCount, cp.ModifiedCount, cp.DeletedCount, 0, false)
			}
			if cp.SameBatchReportID != "" {
				cp.SameBatchSummary = diffstore.CardLine(cp.SameBatchLabel, cp.SameBatchAdded, cp.SameBatchModified, cp.SameBatchDeleted, 0, false)
			}
			cp.SQLChangeCount = 0
			cp.SameBatchSQL = 0
			cards[k] = &cp
		}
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
	// administrators may add include_superseded=1 to investigate. Each
	// entry names its default baseline (v1.6 rules) for "与…比对".
	all := r.URL.Query().Get("include_superseded") == "1" && s.chrome(r).IsAdmin
	type item struct {
		diffstore.SnapshotMeta
		DefaultBaselineID string `json:"default_baseline_id,omitempty"`
	}
	list := s.diffs.ListSnapshotsAll(chain, all)
	out := make([]item, 0, len(list))
	for _, m := range list {
		if m.LayerType == diffstore.LayerFeature {
			continue // rc6 B1: old 功能版本 snapshots are no longer shown
		}
		it := item{SnapshotMeta: m}
		if !m.Superseded {
			// rc6 B1: "与…比对" starts from this batch's previous 正式版本,
			// else the latest 正式版本 of an earlier batch.
			if prev, ok := s.diffs.FindPrevFormalInBatch(m); ok {
				it.DefaultBaselineID = prev.ID
			} else if prev, ok := s.diffs.FindPreviousInChain(m); ok {
				it.DefaultBaselineID = prev.ID
			}
		}
		out = append(out, it)
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"snapshots": out,
		"space":     s.diffs.SpaceSummary(),
	})
}

// handleDiffCompare serves POST /api/diff/compare (manual comparison of any two snapshots).
func (s *Server) handleDiffCompare(w http.ResponseWriter, r *http.Request) {
	ac, ok := s.guardWrite(w, r)
	if !ok {
		return
	}
	if !s.accessPolicy.FeatureEnabled(access.FeatureDiff) {
		writeJSONError(w, http.StatusForbidden, "版本比对功能已由系统管理员关闭")
		return
	}
	var req struct {
		OldID string `json:"old_id"`
		NewID string `json:"new_id"`
	}
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 16<<10)).Decode(&req); err != nil {
		writeJSONError(w, http.StatusBadRequest, "请求体不是合法 JSON")
		return
	}
	req.OldID = strings.TrimSpace(req.OldID)
	req.NewID = strings.TrimSpace(req.NewID)
	if req.OldID == "" || req.NewID == "" || req.OldID == req.NewID {
		writeJSONError(w, http.StatusBadRequest, "请选择两份不同的快照进行比对")
		return
	}
	if err := s.diffs.CheckManualPair(req.OldID, req.NewID); err != nil {
		if errors.Is(err, diffstore.ErrSnapshotNotFound) {
			writeJSONError(w, http.StatusNotFound, "所选快照不存在")
			return
		}
		writeCodedError(w, http.StatusConflict, "diff_formal_only", err.Error(), "")
		return
	}
	rep, err := s.diffs.Compare(req.OldID, req.NewID, "manual")
	if err != nil {
		if errors.Is(err, diffstore.ErrSnapshotNotFound) {
			writeJSONError(w, http.StatusNotFound, "所选快照不存在")
			return
		}
		writeJSONError(w, http.StatusInternalServerError, s.sanitizePublic(err.Error()))
		return
	}
	s.auditOp(ac.User, clientIP(r), "手动比对", rep.NewSnapshot.VersionName,
		fmt.Sprintf("基准=%s 报告=%s", rep.OldSnapshot.VersionName, rep.ID))
	rep, canSQL := s.filterDiffReportForCaller(r, rep)
	writeJSON(w, http.StatusOK, map[string]any{
		"report_id": rep.ID,
		"can_sql":   canSQL,
		"report":    rep,
	})
}

// handleDiffBaseline serves POST /api/diff/baseline (select/update chain baseline & re-compare).
func (s *Server) handleDiffBaseline(w http.ResponseWriter, r *http.Request) {
	ac, ok := s.guardWrite(w, r)
	if !ok {
		return
	}
	if !s.accessPolicy.FeatureEnabled(access.FeatureDiff) {
		writeJSONError(w, http.StatusForbidden, "版本比对功能已由系统管理员关闭")
		return
	}
	var req struct {
		ChainKey   string `json:"chain_key"`
		BaselineID string `json:"baseline_id"`
		TargetID   string `json:"target_id"`
	}
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 16<<10)).Decode(&req); err != nil {
		writeJSONError(w, http.StatusBadRequest, "请求体不是合法 JSON")
		return
	}
	// rc6 B1 (Gemini review P1-1): check the pair BEFORE the baseline
	// is persisted, so a refused request changes nothing.
	pair := req.BaselineID != "" && req.TargetID != "" && req.BaselineID != req.TargetID
	if pair {
		if err := s.diffs.CheckManualPair(req.BaselineID, req.TargetID); err != nil {
			if errors.Is(err, diffstore.ErrSnapshotNotFound) {
				writeJSONError(w, http.StatusNotFound, "所选快照不存在")
				return
			}
			writeCodedError(w, http.StatusConflict, "diff_formal_only", err.Error(), "")
			return
		}
	}
	if req.ChainKey != "" {
		if err := s.diffs.SetChainBaseline(req.ChainKey, req.BaselineID); err != nil {
			if errors.Is(err, diffstore.ErrFeatureNoDiff) {
				writeCodedError(w, http.StatusConflict, "diff_formal_only", err.Error(), "")
				return
			}
			writeJSONError(w, http.StatusBadRequest, s.sanitizePublic(err.Error()))
			return
		}
	}
	var rep *diffstore.Report
	if pair {
		r2, err := s.diffs.Compare(req.BaselineID, req.TargetID, "chain")
		if err != nil {
			writeJSONError(w, http.StatusBadRequest, s.sanitizePublic(err.Error()))
			return
		}
		rep = r2
		// The cross-batch line now names the chosen baseline; the
		// same-batch line of the card is kept as it was.
		cs, ok := s.diffs.GetCardSummary(rep.NewSnapshot.VersionRel)
		if !ok {
			cs = &diffstore.CardSummary{VersionRel: rep.NewSnapshot.VersionRel}
		}
		cs.VersionName = rep.NewSnapshot.VersionName
		cs.State = "ready"
		cs.Error = ""
		cs.SnapshotID = rep.NewSnapshot.ID
		cs.Unrecognized = rep.NewSnapshot.Unrecognized
		cs.ReportID = rep.ID
		cs.BaselineID = rep.OldSnapshot.ID
		cs.BaselineName = rep.OldSnapshot.VersionName
		cs.BaselineLabel = "比手动基线 " + rep.OldSnapshot.VersionName
		cs.AddedCount = len(rep.Added)
		cs.ModifiedCount = len(rep.Modified)
		cs.DeletedCount = len(rep.Deleted)
		cs.SQLChangeCount = len(rep.SQLChanges)
		cs.SummaryText = diffstore.CardLine(cs.BaselineLabel, cs.AddedCount, cs.ModifiedCount, cs.DeletedCount, cs.SQLChangeCount, true)
		_ = s.diffs.SetCardSummary(cs)
	}
	s.auditOp(ac.User, clientIP(r), "设置比对基线", req.ChainKey, "baseline="+req.BaselineID)
	rep, canSQL := s.filterDiffReportForCaller(r, rep)
	writeJSON(w, http.StatusOK, map[string]any{
		"ok":      true,
		"can_sql": canSQL,
		"report":  rep,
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
		"snapshot": meta,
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
		"snapshot": snap.Meta,
		"space":    s.diffs.SpaceSummary(),
	})
}

// handleAdminDiffConfigGet serves POST /api/admin/diff/config/get (sysadmin only).
func (s *Server) handleAdminDiffConfigGet(w http.ResponseWriter, r *http.Request) {
	if _, ok := s.guardAdmin(w, r); !ok {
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
	if !ok {
		return
	}
	cfg := s.diffs.Config() // fields the form does not send keep their value
	oldRule := strings.TrimSpace(cfg.VersionPattern)
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 32<<10)).Decode(&cfg); err != nil {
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
	s.diffs.RunRetention()
	s.auditOp(ac.User, clientIP(r), "比对规则设置", "diff-config",
		fmt.Sprintf("prefixes=%s max_bytes=%d grace_days=%d sql_exclude=%s", strings.Join(cfg.OwnJarPrefixes, ","), cfg.MaxSpaceBytes, cfg.GraceDays, strings.Join(cfg.SQLExcludePackages, ",")))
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
		s.auditOp("system", "-", "比对数据补拍", layer, "迁移暂停期间封版的类型层，补拍快照并比对")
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
		writeJSONError(w, http.StatusInternalServerError, "重试迁移失败："+s.sanitizePublic(err.Error()))
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"ok": true})
}

// cardLine is one conclusion of a 正式版本 card offered on its report
// page (rc6 B1: switch between the same-batch and cross-batch lines).
type cardLine struct {
	Kind     string `json:"kind"` // same_batch | cross_batch
	Label    string `json:"label"`
	ReportID string `json:"report_id"`
}

// cardLinesFor lists the card lines of the report's new version when
// the report is one of them; otherwise (a manual report) none.
func (s *Server) cardLinesFor(rep *diffstore.Report) []cardLine {
	cs, ok := s.diffs.GetCardSummary(rep.NewSnapshot.VersionRel)
	if !ok || (cs.ReportID != rep.ID && cs.SameBatchReportID != rep.ID) {
		return []cardLine{}
	}
	out := []cardLine{}
	if cs.SameBatchReportID != "" {
		out = append(out, cardLine{Kind: "same_batch", Label: cs.SameBatchLabel, ReportID: cs.SameBatchReportID})
	}
	if cs.ReportID != "" {
		label := cs.BaselineLabel
		if label == "" {
			label = "比上批次"
		}
		out = append(out, cardLine{Kind: "cross_batch", Label: label, ReportID: cs.ReportID})
	}
	return out
}
