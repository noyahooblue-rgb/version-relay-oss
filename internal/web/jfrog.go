// JFrog one-click upload endpoints (plan-0.8.0 §5/§6/§9).
//
// All endpoints are POST and pass the full write guard (login +
// CSRF + origin + IP whitelist). The task scope is the TYPE LAYER;
// the upload units are version folders. There is no confirm/cancel
// flow anymore: the 0.7.0 awaiting_confirm gate was deleted with
// the model change — remote inconsistencies are intercepted by the
// §5 precheck （需先清理远端） instead of being confirmed away.
package web

import (
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"strings"

	"version-relay/internal/jfrog"
	"version-relay/internal/seal"
	"version-relay/internal/users"
)

// handleJFrogPlan returns the §9 layer plan: per-folder targets,
// digests and the display precheck verdicts, plus the plan_digest
// the upload call brings back (anti-drift). With "light": true it
// returns the digest-only plan (no remote precheck) that the
// folder-card retry/upload buttons fetch immediately before
// starting an upload (H3).
func (s *Server) handleJFrogPlan(w http.ResponseWriter, r *http.Request) {
	if _, ok := s.guardWrite(w, r); !ok {
		return
	}
	var req struct {
		Path  string `json:"path"`
		Light bool   `json:"light"`
	}
	if err := json.NewDecoder(io.LimitReader(r.Body, 1<<20)).Decode(&req); err != nil {
		writeJSONError(w, http.StatusBadRequest, "请求体不是合法 JSON")
		return
	}
	rel := strings.TrimSpace(req.Path)
	if !s.requireLayerDir(w, rel) {
		return
	}
	var plan *jfrog.LayerPlanResult
	var err error
	if req.Light {
		plan, err = s.jfrog.PlanLayerLight(rel)
	} else {
		plan, err = s.jfrog.PlanLayer(rel)
	}
	if err != nil {
		writeJFrogError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, plan)
}

// handleJFrogUpload starts (or rejoins) the layer's upload task.
// The body may carry the folder selection and plan_digest.
func (s *Server) handleJFrogUpload(w http.ResponseWriter, r *http.Request) {
	ac, ok := s.guardWrite(w, r)
	if !ok {
		return
	}
	var req struct {
		Path       string    `json:"path"`
		Folders    *[]string `json:"folders"`
		PlanDigest string    `json:"plan_digest"`
	}
	if err := json.NewDecoder(io.LimitReader(r.Body, 1<<20)).Decode(&req); err != nil {
		writeJSONError(w, http.StatusBadRequest, "请求体不是合法 JSON")
		return
	}
	rel := strings.TrimSpace(req.Path)
	if !s.requireLayerDir(w, rel) {
		return
	}
	task, existing, err := s.jfrog.StartLayerBy(ac.Operator(clientIP(r)), rel, jfrog.LayerStartOptions{
		Folders: req.Folders, PlanDigest: req.PlanDigest,
	})
	if err != nil {
		writeJFrogError(w, err)
		return
	}
	code := http.StatusAccepted
	if existing {
		code = http.StatusOK
	}
	writeJSON(w, code, map[string]any{
		"task_id": task.ID, "state": task.State, "existing": existing,
	})
}

// handleJFrogRecheck runs the §4 read-only recheck for one folder:
// no task is created and nothing is transferred; the result only
// refreshes the folder's card state (and, on a pass, invalidates
// the old interception via the recorded precheck observation).
func (s *Server) handleJFrogRecheck(w http.ResponseWriter, r *http.Request) {
	ac, ok := s.guardWrite(w, r)
	if !ok {
		return
	}
	var req struct {
		Path   string `json:"path"`
		Folder string `json:"folder"`
	}
	if err := json.NewDecoder(io.LimitReader(r.Body, 1<<20)).Decode(&req); err != nil {
		writeJSONError(w, http.StatusBadRequest, "请求体不是合法 JSON")
		return
	}
	rel := strings.TrimSpace(req.Path)
	if !s.requireLayerDir(w, rel) {
		return
	}
	if strings.TrimSpace(req.Folder) == "" {
		writeJSONError(w, http.StatusBadRequest, "缺少 folder")
		return
	}
	rec, err := s.jfrog.Recheck(ac.User, rel, req.Folder)
	if err != nil {
		writeJFrogError(w, err)
		return
	}
	statuses, _ := s.jfrog.FolderStatuses(rel)
	_, loggedIn := s.currentSession(r)
	statuses = stripFolderStatusIdentity(statuses, loggedIn)
	resp := map[string]any{"recheck": rec}
	for _, fs := range statuses {
		if fs.Name == req.Folder {
			resp["folder_status"] = fs
			break
		}
	}
	writeJSON(w, http.StatusOK, resp)
}

// handleJFrogStatus returns one task's full state for polling.
// handleJFrogStop is the §6 stop action (M5): permission is
// enforced server-side through CheckStopPermission (initiator or
// system administrator — §13.5.1), the stopper's identity is
// frozen onto the task by StopTask, and both the acceptance and
// the refusal are audited with the frozen operator (§13.4).
func (s *Server) handleJFrogStop(w http.ResponseWriter, r *http.Request) {
	ac, ok := s.guardWrite(w, r)
	if !ok {
		return
	}
	var req struct {
		TaskID string `json:"task_id"`
	}
	if err := json.NewDecoder(io.LimitReader(r.Body, 1<<20)).Decode(&req); err != nil {
		writeJSONError(w, http.StatusBadRequest, "请求体不是合法 JSON")
		return
	}
	if strings.TrimSpace(req.TaskID) == "" {
		writeJSONError(w, http.StatusBadRequest, "缺少 task_id")
		return
	}
	op := ac.Operator(clientIP(r))
	if err := s.jfrog.CheckStopPermission(req.TaskID, op, ac.IsAdmin()); err != nil {
		s.auditOp(ac.User, clientIP(r), "停止任务拒绝", req.TaskID, err.Error())
		writeJSONError(w, http.StatusForbidden, err.Error())
		return
	}
	if err := s.jfrog.StopTask(req.TaskID, op); err != nil {
		writeJSONError(w, http.StatusBadRequest, err.Error())
		return
	}
	s.auditOp(ac.User, clientIP(r), "停止任务", req.TaskID,
		"停止人 "+op.Display()+"（已传完的文件夹不受影响；正在传的文件会传完再停）")
	writeJSON(w, http.StatusOK, map[string]any{"ok": true, "stopping": true})
}

// sanitizeTaskForRole redacts admin-only diagnosis details (proxy routing
// state) before returning a task snapshot to non-admin users (rc6 B5 P2-3).
func sanitizeTaskForRole(task *jfrog.Task, isAdmin bool) *jfrog.Task {
	if task == nil || isAdmin || task.Diag == nil {
		return task
	}
	cp := *task
	d := *task.Diag
	d.ViaProxy = false
	cp.Diag = &d
	return &cp
}

func (s *Server) handleJFrogStatus(w http.ResponseWriter, r *http.Request) {
	ac, ok := s.guardWrite(w, r)
	if !ok {
		return
	}
	id, ok := decodeTaskID(w, r)
	if !ok {
		return
	}
	task, found := s.jfrog.Get(id)
	if !found {
		writeJSONError(w, http.StatusNotFound, "任务不存在")
		return
	}
	writeJSON(w, http.StatusOK, sanitizeTaskForRole(task, ac.IsAdmin()))
}

// stripFolderStatusIdentity applies the 2-3/H4 serving rule
// to derived folder statuses: an
// anonymous reader keeps only the operator's DISPLAY name
// (last_user_name); the login name (last_user) and IP
// (last_user_ip) fields are removed entirely, never blanked
// placeholders. Every endpoint serving folder_status today is
// login-gated, so this is the structural backstop at the single
// choke point — the rule holds by construction if a public
// surface ever serves these rows.
func stripFolderStatusIdentity(statuses []jfrog.FolderStatus, loggedIn bool) []jfrog.FolderStatus {
	if loggedIn {
		return statuses
	}
	out := make([]jfrog.FolderStatus, len(statuses))
	for i, fs := range statuses {
		fs.LastUser = ""
		fs.LastUserIP = ""
		// The nested BlockedInfo (§13.9 source uploader) gets
		// the same treatment: login/IP cleared, display name
		// kept. Blocked is a pointer into shared derived data,
		// so it is copied before clearing.
		if fs.Blocked != nil {
			b := *fs.Blocked
			b.SourceUser = ""
			b.SourceUserIP = ""
			fs.Blocked = &b
		}
		out[i] = fs
	}
	return out
}

// handleJFrogLatest returns the layer page's JFrog state after a
// reload: the solidified self-check, the newest task of the layer,
// and the §4 derived per-folder statuses + layer summary.
func (s *Server) handleJFrogLatest(w http.ResponseWriter, r *http.Request) {
	ac, ok := s.guardWrite(w, r)
	if !ok {
		return
	}
	rel, ok := decodePathReq(w, r)
	if !ok {
		return
	}
	if !s.requireLayerDir(w, rel) {
		return
	}
	chk := s.jfrog.SelfCheck()
	// rc6 B3: the proxy address and the NO_PROXY command are ops
	// details for system admins; others only learn that one exists.
	if ac.Role != users.RoleAdmin && chk.Proxy != "" {
		chk.Proxy, chk.NoProxyCmd, chk.ProxyHidden = "", "", true
	}
	resp := map[string]any{"self_check": chk}
	if task, found := s.jfrog.LatestForLayer(rel); found {
		resp["task"] = sanitizeTaskForRole(task, ac.IsAdmin())
	} else {
		resp["task"] = nil
	}
	statuses, summary := s.jfrog.FolderStatuses(rel)
	_, loggedIn := s.currentSession(r)
	resp["folder_status"] = stripFolderStatusIdentity(statuses, loggedIn)
	resp["layer_summary"] = summary
	// S5-6 companion (0.8.2): the machine-readable summary key —
	// release step ④ completion is judged by this, never by
	// comparing the Chinese sentence (contract §0.5/§1).
	resp["layer_summary_key"] = jfrog.LayerSummaryKey(summary)
	// N-03(b): who completed step ④, present
	// only when the layer is 全部已上传. Identity follows the
	// same rule as the folder statuses above: display names for
	// every reader, login names only for logged-in readers
	// (decision 2-3/H4).
	if comp, ok := s.jfrog.UploadCompletion(rel); ok {
		if !loggedIn {
			comp.CompleterLogin = ""
			comp.InitiatorLogins = nil
		}
		resp["upload_completion"] = comp
	}
	writeJSON(w, http.StatusOK, resp)
}

// writeJFrogError maps manager errors to HTTP statuses + stable
// codes (S5-6 registry in errcodes.go).
func writeJFrogError(w http.ResponseWriter, err error) {
	switch {
	case errors.Is(err, jfrog.ErrPlanRequired):
		writeCodedError(w, http.StatusBadRequest, "plan_required", err.Error(), "")
	case errors.Is(err, jfrog.ErrFolderNotInManifest):
		writeCodedError(w, http.StatusBadRequest, "folder_not_in_manifest", err.Error(), "")
	case errors.Is(err, seal.ErrManifestTampered):
		writeCodedError(w, http.StatusConflict, "manifest_tampered", err.Error(), "")
	case errors.Is(err, seal.ErrSealAbnormal):
		writeCodedError(w, http.StatusConflict, "seal_abnormal", err.Error(), "")
	case errors.Is(err, jfrog.ErrPlanExpired):
		writeCodedError(w, http.StatusConflict, "plan_expired", err.Error(), "")
	case errors.Is(err, jfrog.ErrTargetLocked):
		writeCodedError(w, http.StatusConflict, "target_locked", err.Error(), "")
	case errors.Is(err, jfrog.ErrNotReady):
		writeCodedError(w, http.StatusServiceUnavailable, "jfrog_not_ready", err.Error(), "")
	case strings.Contains(err.Error(), "未封版"):
		writeCodedError(w, http.StatusConflict, "not_sealed", err.Error(), "")
	default:
		writeJSONError(w, http.StatusBadRequest, err.Error())
	}
}

func decodeTaskID(w http.ResponseWriter, r *http.Request) (string, bool) {
	var req struct {
		TaskID string `json:"task_id"`
	}
	if err := json.NewDecoder(io.LimitReader(r.Body, 1<<20)).Decode(&req); err != nil {
		writeJSONError(w, http.StatusBadRequest, "请求体不是合法 JSON")
		return "", false
	}
	if strings.TrimSpace(req.TaskID) == "" {
		writeJSONError(w, http.StatusBadRequest, "缺少 task_id")
		return "", false
	}
	return req.TaskID, true
}
