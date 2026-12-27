package web

// Overall design, phase 1 of the open API (interface A): client_ref
// (the release-order number) + attempt_no on ingest and seal, the
// superseded session state, GET /api/v1/status, seal folders[],
// folder-level status, and the start-up staging cleanup that goes
// with "sessions do not survive a restart".

import (
	"errors"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
	"time"

	"version-relay/internal/apitoken"
	"version-relay/internal/jfrog"
	"version-relay/internal/seal"
	"version-relay/internal/users"
)

// APIV1Version is the contract revision GET /api/v1/status reports.
const APIV1Version = "1.1"

var clientRefRe = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._-]{0,63}$`)

// parseClientRef validates the optional client_ref/attempt_no pair. An
// empty client_ref means a pre-phase-1 caller: attempt_no is ignored.
func parseClientRef(ref string, attempt int) (string, int, string) {
	ref = strings.TrimSpace(ref)
	if ref == "" {
		return "", 0, ""
	}
	if !clientRefRe.MatchString(ref) {
		return "", 0, "client_ref 只能包含字母、数字、点、下划线、连字符，长度 1–64"
	}
	if attempt < 1 {
		return "", 0, "带 client_ref 时 attempt_no 必须是 ≥1 的整数"
	}
	return ref, attempt, ""
}

// lookupLocked finds a session for a token. A session opened with a
// client_ref may be continued by any token holding the scope (token
// rotation); a legacy session stays bound to its token.
func (m *apiV1Manager) lookupLocked(sid, tokenID string) (*apiV1IngestSession, int, string, string) {
	sess, ok := m.sessions[sid]
	if !ok || (sess.ClientRef == "" && sess.TokenID != tokenID) {
		return nil, http.StatusNotFound, "session_not_found", "未找到入库会话（中转站重启后会话作废，请以 attempt_no+1 重建）"
	}
	if sess.Status == "superseded" {
		return nil, http.StatusConflict, "session_superseded", "该入库会话已被更新的尝试轮次取代"
	}
	return sess, http.StatusOK, "", ""
}

// releaseV1Session frees what a dropped session holds: its space
// reservation and, while it was still receiving, its staging files.
func (s *Server) releaseV1Session(sess *apiV1IngestSession) {
	if s.space != nil && sess.ReserveID != "" {
		s.space.AbortReservation(sess.ReserveID)
	}
	if sess.Status == "receiving" || sess.Status == "superseded" {
		if sess.StagingDir != "" {
			_ = os.RemoveAll(sess.StagingDir)
		}
	}
}

// auditAPIV1Ref is auditAPIV1 with the release-order reference, so the
// release platform and the relay can be reconciled.
func (s *Server) auditAPIV1Ref(rec *apitoken.Record, r *http.Request, target string, status int, nbytes int64, clientRef string, attempt int) {
	detail := fmt.Sprintf("target=%s status=%d bytes=%d", target, status, nbytes)
	if clientRef != "" {
		detail += fmt.Sprintf(" client_ref=%s attempt=%d", clientRef, attempt)
	}
	s.auditOp("token:"+rec.Name, clientIP(r), "APIv1", r.Method+" "+r.URL.Path, detail)
}

// cleanAPIV1Staging empties data_dir/apiv1-staging at start-up, and what
// a commit from another volume left in tmp_dir:
// ingest sessions live in memory only, so whatever is staged belongs
// to a session that no longer exists. Only local staging is touched,
// never the storage root or JFrog. Returns the number of entries removed.
func (s *Server) cleanAPIV1Staging() int {
	root := filepath.Join(s.cfg.Storage.DataDir, "apiv1-staging")
	entries, _ := os.ReadDir(root)
	n := 0
	for _, e := range entries {
		if err := os.RemoveAll(filepath.Join(root, e.Name())); err == nil {
			n++
		}
	}
	near, err := os.ReadDir(s.cfg.Storage.TmpDir)
	if err != nil {
		return n
	}
	for _, e := range near {
		if strings.HasPrefix(e.Name(), v1NearPrefix) && os.RemoveAll(filepath.Join(s.cfg.Storage.TmpDir, e.Name())) == nil {
			n++
		}
	}
	return n
}

// handleAPIV1Status serves GET /api/v1/status (scope=read): what the
// release platform needs to yield to downloads and check compatibility.
func (s *Server) handleAPIV1Status(w http.ResponseWriter, r *http.Request) {
	rec, ok := s.guardAPIToken(w, r, apitoken.ScopeRead, "status")
	if !ok {
		return
	}
	s.auditAPIV1(rec, r, "status", http.StatusOK, 0)
	writeJSON(w, http.StatusOK, map[string]any{
		"version":          s.version,
		"api_version":      APIV1Version,
		"active_downloads": len(s.sem),
		"max_streams":      cap(s.sem),
	})
}

// sealFolders validates seal's optional folders[]: only with a
// 3-level layer path, each a direct child folder of the layer that
// exists. Returned sorted and de-duplicated.
func (s *Server) sealFolders(parts []string, raw []string) ([]string, int, string, string) {
	if len(raw) == 0 {
		if len(parts) == 4 {
			return []string{parts[3]}, http.StatusOK, "", ""
		}
		return nil, http.StatusOK, "", ""
	}
	if len(parts) != 3 {
		return nil, http.StatusBadRequest, "invalid_folders", "folders[] 只能与 3 级类型层路径一起使用"
	}
	layerAbs, err := s.store.Resolve(parts)
	if err != nil {
		return nil, http.StatusBadRequest, "invalid_path", s.sanitizePublic(err.Error())
	}
	seen := map[string]bool{}
	var out []string
	for _, f := range raw {
		f = strings.TrimSpace(f)
		if f == "" || f == "." || f == ".." || strings.ContainsAny(f, `/\`) {
			return nil, http.StatusBadRequest, "invalid_folders", "folders[] 只能写类型层下的版本文件夹名"
		}
		if fi, err := os.Stat(filepath.Join(layerAbs, f)); err != nil || !fi.IsDir() {
			return nil, http.StatusBadRequest, "folder_not_found", "类型层下没有版本文件夹：" + f
		}
		if !seen[f] {
			seen[f] = true
			out = append(out, f)
		}
	}
	sort.Strings(out)
	return out, http.StatusOK, "", ""
}

// pipelineReusable decides whether a seal(publish=true) call may be
// answered with an existing pipeline (overall design, interface A:
// idempotency by layer + this call's folder list + the layer's current
// content). A running pipeline counts when its folder set is the same;
// a published one only if it finished after the layer's current seal,
// i.e. it pushed what the layer holds now.
func pipelineReusable(p *jfrog.PublishPipeline, folders []string, layerSealedAt time.Time) bool {
	if p == nil || !sameFolderSet(p.Folders, folders) {
		return false
	}
	switch p.State {
	case jfrog.PublishStatePublishing:
		return true
	case jfrog.PublishStatePublished:
		done := p.CompletedAt
		if done.IsZero() {
			done = p.UpdatedAt
		}
		return layerSealedAt.IsZero() || !done.Before(layerSealedAt)
	}
	return false
}

func sameFolderSet(a, b []string) bool {
	norm := func(x []string) []string {
		seen := map[string]bool{}
		var out []string
		for _, v := range x {
			if !seen[v] {
				seen[v] = true
				out = append(out, v)
			}
		}
		sort.Strings(out)
		return out
	}
	na, nb := norm(a), norm(b)
	if len(na) != len(nb) {
		return false
	}
	for i := range na {
		if na[i] != nb[i] {
			return false
		}
	}
	return true
}

// folderStatusOf returns the folder-level JFrog status of one version
// folder (the derivation the layer page shows), or nil.
func (s *Server) folderStatusOf(layerRel, folder string) any {
	if s.jfrog == nil {
		return nil
	}
	statuses, _ := s.jfrog.FolderStatuses(layerRel)
	for _, fs := range statuses {
		if fs.Name == folder {
			return fs
		}
	}
	return nil
}

// v1LayerGate decides whether an API ingest into targetRel (a 4-level
// version path) may go on (overall design v1.5, P1c-2). Sealing and
// abnormal layers refuse. A sealed layer refuses at commit time; at
// create time a NEW version opens an append window by itself, while
// a sealed version can never be overwritten through the API. Inside
// an open window the locks apply (version_locked).
func (s *Server) v1LayerGate(rec *apitoken.Record, r *http.Request, targetRel string, create bool) (int, string, string) {
	if s.seals == nil {
		return http.StatusOK, "", ""
	}
	parts := strings.Split(targetRel, "/")
	if len(parts) < 4 {
		return http.StatusBadRequest, "invalid_target", "target_path 须为 4 级版本路径"
	}
	layerRel := strings.Join(parts[:3], "/")
	lr := s.seals.LayerRecordOf(layerRel)
	if lr != nil {
		switch lr.State {
		case seal.StateSealing, seal.StateAbnormal:
			return http.StatusConflict, "layer_needs_attention", "目标类型层正在封版或处于“需要处理”，拒绝入库"
		case seal.StateSealed:
			if !create {
				return http.StatusConflict, "version_sealed", "目标版本层已封版，拒绝入库"
			}
			if lr.HasFolder(parts[3]) {
				return http.StatusConflict, "version_sealed", "版本 " + parts[3] + " 已封版，开放 API 不能覆盖；要改须系统管理员删除解封"
			}
			op := users.Operator{Login: "token:" + rec.Name, Name: rec.Name, IP: clientIP(r)}
			err := s.seals.UnsealLayerMode(layerRel, op, seal.UnsealAppend, "")
			switch {
			case err == nil:
				s.auditOp(op.Login, clientIP(r), "入库自动追加解封", layerRel, "开放 API 入库新版本 "+parts[3]+"；已有版本和层根保持锁定")
			case errors.Is(err, seal.ErrUnsealWindow), errors.Is(err, seal.ErrNotSealed):
				// A concurrent ingest opened the window first.
			default:
				return http.StatusConflict, "layer_needs_attention", s.sanitizePublic(err.Error())
			}
		}
	}
	if why := s.seals.WindowRefusal(targetRel); why != "" {
		return http.StatusConflict, "version_locked", why
	}
	return http.StatusOK, "", ""
}

// v1LayerSealed reports the layer's state for v1/seal: only
// StateSealed counts as sealed (v1.5); sealing/abnormal refuse.
func (s *Server) v1LayerSealed(layerRel string) (sealed, refuse bool) {
	if s.seals == nil {
		return false, false
	}
	lr := s.seals.LayerRecordOf(layerRel)
	if lr == nil {
		return false, false
	}
	switch lr.State {
	case seal.StateSealed:
		return true, false
	case seal.StateSealing, seal.StateAbnormal:
		return false, true
	}
	return false, false
}
