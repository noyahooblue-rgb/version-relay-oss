package web

// N9-08 (One-Click Publish), N9-09 (Post-Interception Auto-Recheck & Cleanup
// Sheet), and N9-10 (HTTP/CLI Transport Config) HTTP handlers.

import (
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"strings"

	"version-relay/internal/jfrog"
)

// handlePublishStart handles POST /api/publish/start (permUser):
// N9-08 one-click "完成并发布" — automatically runs seal -> precheck -> upload -> reconcile.
func (s *Server) handlePublishStart(w http.ResponseWriter, r *http.Request) {
	ac, ok := s.guardWrite(w, r)
	if !ok {
		return
	}
	if s.jfrog == nil {
		writeCodedError(w, http.StatusServiceUnavailable, "jfrog_not_ready", "发布服务未初始化", "")
		return
	}
	var req struct {
		Path    string   `json:"path"`
		Folders []string `json:"folders"`
	}
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 1<<20)).Decode(&req); err != nil {
		writeCodedError(w, http.StatusBadRequest, "bad_request", "请求格式不正确", "")
		return
	}
	rel := strings.Trim(strings.TrimSpace(req.Path), "/")
	if !s.requireLayerDir(w, rel) {
		return
	}
	p, existing, err := s.jfrog.StartOneClickPublish(ac.Operator(clientIP(r)), clientIP(r), rel, req.Folders)
	var busy *jfrog.BusyError
	if errors.As(err, &busy) {
		writeCodedError(w, http.StatusConflict, "publishing", busy.Error(), p.ID)
		return
	}
	if err != nil {
		writeCodedError(w, http.StatusConflict, "publish_failed", s.sanitizePublic(err.Error()), "")
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"ok":       true,
		"existing": existing,
		"pipeline": p,
	})
}

// handlePublishStatus handles POST /api/publish/status (permUser):
// Returns the requested pipeline (by id) or latest pipeline for a layer (by path),
// including 3-state status, N9-09 cleanup sheet, and recheck state.
func (s *Server) handlePublishStatus(w http.ResponseWriter, r *http.Request) {
	if _, ok := s.guardWrite(w, r); !ok {
		return
	}
	if s.jfrog == nil {
		writeCodedError(w, http.StatusServiceUnavailable, "jfrog_not_ready", "发布服务未初始化", "")
		return
	}
	var req struct {
		ID   string `json:"id"`
		Path string `json:"path"`
	}
	_ = json.NewDecoder(http.MaxBytesReader(w, r.Body, 64<<10)).Decode(&req)

	var p *jfrog.PublishPipeline
	var found bool
	if id := strings.TrimSpace(req.ID); id != "" {
		p, found = s.jfrog.GetPipeline(id)
	} else if rel := strings.Trim(strings.TrimSpace(req.Path), "/"); rel != "" {
		p, found = s.jfrog.LatestPipelineForLayer(rel)
	}
	var jt *jfrog.Task
	if found && p.JFrogTaskID != "" {
		jt, _ = s.jfrog.Get(p.JFrogTaskID)
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"ok":         true,
		"found":      found,
		"pipeline":   p,
		"jfrog_task": jt,
		"config":     s.jfrog.PublishConfig(),
	})
}

// handlePublishRecheckNow handles POST /api/publish/recheck-now (permUser):
// Triggers an immediate read-only N9-09 recheck cycle for a blocked pipeline.
func (s *Server) handlePublishRecheckNow(w http.ResponseWriter, r *http.Request) {
	if _, ok := s.guardWrite(w, r); !ok {
		return
	}
	if s.jfrog == nil {
		writeCodedError(w, http.StatusServiceUnavailable, "jfrog_not_ready", "发布服务未初始化", "")
		return
	}
	var req struct {
		ID string `json:"id"`
	}
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 64<<10)).Decode(&req); err != nil || strings.TrimSpace(req.ID) == "" {
		writeCodedError(w, http.StatusBadRequest, "bad_request", "缺少发布流水 ID", "")
		return
	}
	id := strings.TrimSpace(req.ID)
	if _, ok := s.jfrog.GetPipeline(id); !ok {
		writeCodedError(w, http.StatusNotFound, "not_found", "未找到该发布流水", "")
		return
	}
	cleared := s.jfrog.RunRecheckOnce(r.Context(), id)
	p, _ := s.jfrog.GetPipeline(id)
	writeJSON(w, http.StatusOK, map[string]any{
		"ok":       true,
		"cleared":  cleared,
		"pipeline": p,
	})
}

// handleAdminPublishConfigGet handles POST /api/admin/publish/config/get (permAdmin).
func (s *Server) handleAdminPublishConfigGet(w http.ResponseWriter, r *http.Request) {
	if _, ok := s.guardAdmin(w, r); !ok {
		return
	}
	if s.jfrog == nil {
		writeCodedError(w, http.StatusServiceUnavailable, "jfrog_not_ready", "发布服务未初始化", "")
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"ok":     true,
		"config": s.jfrog.PublishConfig(),
	})
}

// handleAdminPublishConfigSet handles POST /api/admin/publish/config/set (permAdmin):
// Allows sysadmin to toggle auto_publish (N9-08), transport http|cli (N9-10),
// and recheck_interval_seconds / recheck_max_hours (N9-09).
func (s *Server) handleAdminPublishConfigSet(w http.ResponseWriter, r *http.Request) {
	ac, ok := s.guardAdmin(w, r)
	if !ok {
		return
	}
	if s.jfrog == nil {
		writeCodedError(w, http.StatusServiceUnavailable, "jfrog_not_ready", "发布服务未初始化", "")
		return
	}
	var cfg jfrog.PublishConfig
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 64<<10)).Decode(&cfg); err != nil {
		writeCodedError(w, http.StatusBadRequest, "bad_request", "配置参数格式不正确", "")
		return
	}
	if err := s.jfrog.SetPublishConfig(cfg); err != nil {
		writeCodedError(w, http.StatusBadRequest, "bad_request", s.sanitizePublic(err.Error()), "")
		return
	}
	saved := s.jfrog.PublishConfig()
	s.auditOp(ac.User, clientIP(r), "发布配置更新", "/api/admin/publish/config/set",
		"recheck="+fmt.Sprintf("%ds/%dh", saved.RecheckIntervalSeconds, saved.RecheckMaxHours)+
			fmt.Sprintf("；auto_publish=%v；上传自诊断=%s", saved.AutoPublish, map[bool]string{true: "关", false: "开"}[saved.SelfDiagnosisOff]))
	writeJSON(w, http.StatusOK, map[string]any{
		"ok":     true,
		"config": saved,
	})
}
