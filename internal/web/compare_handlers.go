package web

// 0.9.4: a person decides which versions are compared. The page asks for a
// plan (what each module would be compared with), the person changes it or
// not, and the comparison runs in the background.

import (
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"slices"
	"strings"
	"sync"
	"time"

	"version-relay/internal/access"
	"version-relay/internal/diffstore"
	"version-relay/internal/ioprio"
	"version-relay/internal/seal"
)

// compareJobs holds the comparisons of this run of the service, by the
// snapshot that is being compared.
type compareJobs struct {
	mu   sync.Mutex
	byID map[string]*compareJob
	run  sync.Mutex // one after the other: a comparison takes much memory
}

type compareJob struct {
	State    string    `json:"state"` // running | done | failed
	Version  string    `json:"version"`
	ReportID string    `json:"report_id,omitempty"`
	Error    string    `json:"error,omitempty"`
	Started  time.Time `json:"started"`
}

// start registers a job; false means that one is running for the snapshot.
func (c *compareJobs) start(id, version string) bool {
	c.mu.Lock()
	defer c.mu.Unlock()
	if j := c.byID[id]; j != nil && j.State == "running" {
		return false
	}
	if c.byID == nil {
		c.byID = map[string]*compareJob{}
	}
	c.byID[id] = &compareJob{State: "running", Version: version, Started: time.Now()}
	return true
}

func (c *compareJobs) end(id, report, cause string) {
	c.mu.Lock()
	defer c.mu.Unlock()
	j := c.byID[id]
	if j == nil {
		return
	}
	j.State, j.ReportID, j.Error = "done", report, cause
	if cause != "" {
		j.State = "failed"
	}
}

// compareRefusal answers a request that cannot be compared.
func (s *Server) compareRefusal(w http.ResponseWriter, err error) {
	switch {
	case errors.Is(err, diffstore.ErrSnapshotNotFound):
		writeJSONError(w, http.StatusNotFound, "所选版本的比对数据不存在或已清理")
	case errors.Is(err, diffstore.ErrFeatureNoDiff), errors.Is(err, diffstore.ErrCrossSubVersion):
		writeCodedError(w, http.StatusConflict, "diff_formal_only", err.Error(), "")
	case errors.Is(err, diffstore.ErrPreparing), errors.Is(err, diffstore.ErrNotPrepared):
		writeCodedError(w, http.StatusConflict, "diff_not_ready", err.Error(), "")
	case errors.Is(err, diffstore.ErrDiffPaused):
		writeJSONError(w, http.StatusInternalServerError, s.sanitizePublic(err.Error()))
	default:
		writeJSONError(w, http.StatusBadRequest, s.sanitizePublic(err.Error()))
	}
}

// handleDiffCompare serves POST /api/diff/compare. {"items": [...]} runs in
// the background and is followed with /api/diff/jobs; {"old_id", "new_id"}
// answers with the report.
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
		OldID string                     `json:"old_id"`
		NewID string                     `json:"new_id"`
		Items []diffstore.CompareRequest `json:"items"`
	}
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 256<<10)).Decode(&req); err != nil {
		writeJSONError(w, http.StatusBadRequest, "请求体不是合法 JSON")
		return
	}
	wait := len(req.Items) == 0
	if wait {
		if req.OldID == "" || req.NewID == "" || req.OldID == req.NewID {
			writeJSONError(w, http.StatusBadRequest, "请选择两个不同的版本进行比对")
			return
		}
		req.Items = []diffstore.CompareRequest{{NewID: req.NewID, Pick: diffstore.PickRelease, BaseID: req.OldID}}
	}
	if len(req.Items) > 20 {
		writeJSONError(w, http.StatusBadRequest, "一次最多比 20 个版本")
		return
	}
	if paused, _ := s.diffs.Degraded(); paused {
		s.compareRefusal(w, diffstore.ErrDiffPaused)
		return
	}
	for _, it := range req.Items { // all or none
		if err := s.diffs.CheckCompare(it); err != nil {
			s.compareRefusal(w, err)
			return
		}
	}
	ip := clientIP(r)
	user, by := ac.User, ac.Operator(ip).Display() // pages show the name
	type started struct {
		NewID   string `json:"new_id"`
		Version string `json:"version"`
		Already bool   `json:"already,omitempty"` // was running before
	}
	out := []started{}
	for _, it := range req.Items {
		it.By = by
		m, _ := s.diffs.MetaByID(it.NewID)
		st := started{NewID: it.NewID, Version: m.VersionName}
		st.Already = !s.compares.start(it.NewID, m.VersionName)
		out = append(out, st)
		if st.Already {
			continue
		}
		if err := s.diffs.BeginCompare(m, by); err != nil {
			s.compares.end(it.NewID, "", s.sanitizePublic(err.Error()))
			continue
		}
		if wait {
			rep, err := s.runCompare(it, m, user, ip)
			if err != nil {
				writeJSONError(w, http.StatusInternalServerError, s.sanitizePublic(err.Error()))
				return
			}
			rep, canSQL := s.filterDiffReportForCaller(r, rep)
			writeJSON(w, http.StatusOK, map[string]any{"report_id": rep.ID, "can_sql": canSQL, "report": rep})
			return
		}
		s.goBackground(func() {
			s.compares.run.Lock()
			defer s.compares.run.Unlock()
			select {
			case <-s.stopCleanup:
				return // the card says that it is running; the next start corrects that
			default:
			}
			ioprio.Background("compare", func() { _, _ = s.runCompare(it, m, user, ip) })
		})
	}
	if wait { // someone else is comparing it right now
		writeCodedError(w, http.StatusConflict, "diff_running", "这个版本正在比对，完成后再试", "")
		return
	}
	writeJSON(w, http.StatusAccepted, map[string]any{"jobs": out})
}

// runCompare compares, and puts the outcome on the card and in the audit log.
func (s *Server) runCompare(it diffstore.CompareRequest, m diffstore.SnapshotMeta, user, ip string) (rep *diffstore.Report, err error) {
	defer func() {
		if p := recover(); p != nil {
			err = fmt.Errorf("比对中断：%v", p)
		}
		cause, id := "", ""
		if err != nil {
			cause = s.sanitizePublic(err.Error())
			rep = nil
		} else {
			id = rep.ID
		}
		_ = s.diffs.EndCompare(m, rep, cause)
		s.compares.end(it.NewID, id, cause)
		if err != nil {
			s.auditOp(user, ip, "版本比对", m.VersionRel, "失败: "+cause)
			return
		}
		s.auditOp(user, ip, "版本比对", m.VersionRel, fmt.Sprintf("%s 报告=%s", rep.Label, rep.ID))
	}()
	return s.diffs.CompareRelease(it)
}

// handleDiffJobs serves GET /api/diff/jobs?ids=a,b: how far the comparisons
// of these snapshots are.
func (s *Server) handleDiffJobs(w http.ResponseWriter, r *http.Request) {
	if _, ok := s.guardFeatureRead(w, r, access.FeatureDiff, "diff-jobs", false); !ok {
		return
	}
	s.compares.mu.Lock()
	defer s.compares.mu.Unlock()
	out := map[string]compareJob{}
	for _, id := range strings.Split(r.URL.Query().Get("ids"), ",") {
		if j := s.compares.byID[strings.TrimSpace(id)]; j != nil {
			out[strings.TrimSpace(id)] = *j
		}
	}
	writeJSON(w, http.StatusOK, map[string]any{"jobs": out})
}

// handleDiffPlan serves GET /api/diff/plan?id=<snapshot>.
func (s *Server) handleDiffPlan(w http.ResponseWriter, r *http.Request) {
	id := strings.TrimSpace(r.URL.Query().Get("id"))
	if _, ok := s.guardFeatureRead(w, r, access.FeatureDiff, "diff-plan/"+id, false); !ok {
		return
	}
	plan, err := s.diffs.Plan(id)
	if err != nil {
		s.compareRefusal(w, err)
		return
	}
	if !s.canReadFeature(r, access.FeatureSQLList) {
		plan.Parts = slices.DeleteFunc(plan.Parts, func(p diffstore.PlanPart) bool { return p.Kind == diffstore.PartSQL })
	}
	resp := map[string]any{"plan": plan}
	if c, ok := s.diffs.GetCardSummary(plan.Target.VersionRel); ok {
		s.diffs.CardNotes(map[string]*diffstore.CardSummary{c.VersionRel: c})
		resp["card"] = s.cardForCaller(r, c)
	}
	writeJSON(w, http.StatusOK, resp)
}

// reportLine is one comparison of the version a report is about.
type reportLine struct {
	Label    string `json:"label"`
	ReportID string `json:"report_id"`
	By       string `json:"by,omitempty"`
	At       int64  `json:"at,omitempty"`
}

// reportLinesFor lists the comparisons of the report's version that its
// card knows, the newest first.
func (s *Server) reportLinesFor(r *http.Request, rep *diffstore.Report) []reportLine {
	out := []reportLine{}
	c, ok := s.diffs.GetCardSummary(rep.NewSnapshot.VersionRel)
	if !ok {
		return out
	}
	c = s.cardForCaller(r, c)
	if c.ReportID != "" {
		out = append(out, reportLine{c.BaselineLabel, c.ReportID, c.ComparedBy, c.ComparedAt})
	}
	if c.SameBatchReportID != "" {
		out = append(out, reportLine{c.SameBatchLabel, c.SameBatchReportID, "", c.UpdatedAt})
	}
	for _, h := range c.History {
		out = append(out, reportLine{h.Label, h.ReportID, h.By, h.At})
	}
	for i := range out {
		if out[i].Label == "" {
			out[i].Label = "比上一版"
		}
	}
	return out
}

// handleOwnCandidates serves POST /api/admin/diff/own-modules: the jars
// under lib of the 正式版本 on record, to pick our own ones from.
func (s *Server) handleOwnCandidates(w http.ResponseWriter, r *http.Request) {
	if _, ok := s.guardAdmin(w, r); !ok {
		return
	}
	list := s.diffs.OwnCandidates()
	writeJSON(w, http.StatusOK, map[string]any{"jars": list, "saved": s.diffs.Config().OwnModules != nil})
}

// ownJarsChanged runs after the choice of our own jars changed: results
// say so, and what they rest on is worked out again in the background.
func (s *Server) ownJarsChanged() {
	_ = s.diffs.MarkRulesChanged()
	s.recaptureFormal()
}

// recaptureFormal takes new snapshots of the sealed 正式版本 whose snapshot
// was made by an older program that left out large modules, or under other
// settings. It also runs at the start: the service may have been stopped
// before it was through. Nothing is compared.
func (s *Server) recaptureFormal() {
	if s.diffs == nil || s.seals == nil || !s.accessPolicy.FeatureEnabled(access.FeatureDiff) {
		return
	}
	s.goBackground(func() {
		s.recapture.Lock()
		defer s.recapture.Unlock()
		ioprio.Background("recapture", func() {
			s.diffs.RefreshParts()
			for _, m := range s.diffs.ListSnapshots("") {
				select {
				case <-s.stopCleanup:
					return
				default:
				}
				if m.LayerType != diffstore.LayerFormal || !s.diffs.NeedsCapture(m, true) {
					continue
				}
				layer, ok := seal.GoverningLayer(m.VersionRel)
				if !ok {
					continue
				}
				rec := s.seals.LayerStatus(layer).Record
				if rec == nil || rec.State != seal.StateSealed {
					continue // captured when it is sealed
				}
				i := slices.IndexFunc(rec.Folders, func(f seal.FolderDigest) bool { return f.Name == m.VersionName })
				abs, fi, _, err := s.resolveRel(m.VersionRel)
				if err != nil || !fi.IsDir() || i < 0 || rec.Folders[i].Digest != m.ContentDigest {
					continue
				}
				s.captureVersionFolder(m.VersionRel, abs, m.ContentDigest)
			}
		})
	})
}
