package web

// N9-16 (two-tier feature access scopes + dev CIDR allowlist) and G4
// (per-feature enable toggles) HTTP handlers and read-feature guard.

import (
	"encoding/json"
	"fmt"
	"net/http"
	"strings"

	"version-relay/internal/access"
)

// guardFeatureRead enforces G4 feature enablement and N9-16 two-tier scope +
// dev CIDR allowlist on every new 0.9 read-only feature endpoint.
//
// Crucially:
//   - Client IP comes strictly from RemoteAddr via clientIP(r) (never headers).
//   - Dev CIDR only grants read-only access here, never write access.
//   - Denials and dev-CIDR read accesses are audited with the client IP.
func (s *Server) guardFeatureRead(w http.ResponseWriter, r *http.Request, feature, target string, plainErr bool) (access.Decision, bool) {
	ip := clientIP(r)
	rec, loggedIn := s.currentSession(r)
	dec := s.accessPolicy.EvaluateRead(feature, loggedIn, ip)
	if !dec.Allowed {
		user := "-"
		if loggedIn && rec != nil {
			user = rec.Username
		}
		s.auditOp(user, ip, "开放范围拦截", target, fmt.Sprintf("feature=%s mode=%s: %s", feature, dec.AuthMode, dec.Reason))
		if plainErr {
			writePlainError(w, dec.Status, dec.Reason)
		} else {
			writeJSONError(w, dec.Status, dec.Reason)
		}
		return dec, false
	}
	if dec.AuthMode == "dev_cidr" {
		s.auditOp("dev-cidr", ip, "开发网段只读访问", target, "feature="+feature)
	}
	return dec, true
}

// handleSettingsAccessPage serves GET /settings/access (session-level shell;
// data APIs below are sysadmin-only, matching /admin/users and /admin/audit).
func (s *Server) handleSettingsAccessPage(w http.ResponseWriter, r *http.Request) {
	if _, ok := s.currentSession(r); !ok {
		http.Redirect(w, r, "/login?next=/settings/access", http.StatusFound)
		return
	}
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	if err := s.tmpl.ExecuteTemplate(w, "settings-access.html", s.chrome(r)); err != nil {
		fmt.Fprintf(w, "渲染开放范围设置页失败: %s\n", s.sanitizePublic(err.Error()))
	}
}

// handleAdminAccessGet serves POST /api/admin/access/get (sysadmin only).
func (s *Server) handleAdminAccessGet(w http.ResponseWriter, r *http.Request) {
	if _, ok := s.guardAdmin(w, r); !ok {
		return
	}
	pol := s.accessPolicy.Policy()
	cidrs := make([]access.CIDRInfo, 0, len(pol.DevCIDRs))
	for _, c := range pol.DevCIDRs {
		cidrs = append(cidrs, access.DescribeCIDR(c))
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"policy":        pol,
		"cidr_details":  cidrs,
		"min_prefix":    access.MinPrefixLen,
		"all_features":  access.AllFeatures,
		"caller_ip":     clientIP(r),
		"caller_in_dev": s.accessPolicy.InDevCIDR(clientIP(r)),
	})
}

// handleAdminAccessSet serves POST /api/admin/access/set (sysadmin only).
func (s *Server) handleAdminAccessSet(w http.ResponseWriter, r *http.Request) {
	ac, ok := s.guardAdmin(w, r)
	if !ok {
		return
	}
	var req access.Policy
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 64<<10)).Decode(&req); err != nil {
		writeJSONError(w, http.StatusBadRequest, "请求体不是合法 JSON")
		return
	}
	saved, err := s.accessPolicy.Set(req)
	if err != nil {
		writeJSONError(w, http.StatusBadRequest, err.Error())
		return
	}
	s.auditOp(ac.User, clientIP(r), "开放范围设置", "access-policy",
		fmt.Sprintf("已保存（开发网段 %d 条）", len(saved.DevCIDRs)))

	cidrs := make([]access.CIDRInfo, 0, len(saved.DevCIDRs))
	for _, c := range saved.DevCIDRs {
		cidrs = append(cidrs, access.DescribeCIDR(c))
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"policy":       saved,
		"cidr_details": cidrs,
	})
}

// handleAdminAccessCIDRPreview serves POST /api/admin/access/cidr-preview (sysadmin only).
func (s *Server) handleAdminAccessCIDRPreview(w http.ResponseWriter, r *http.Request) {
	if _, ok := s.guardAdmin(w, r); !ok {
		return
	}
	var req struct {
		Input string `json:"input"`
	}
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 8<<10)).Decode(&req); err != nil {
		writeJSONError(w, http.StatusBadRequest, "请求体不是合法 JSON")
		return
	}
	info := access.DescribeCIDR(strings.TrimSpace(req.Input))
	writeJSON(w, http.StatusOK, info)
}
