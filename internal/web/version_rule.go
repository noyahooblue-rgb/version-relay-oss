package web

// Version-name rule settings (0.9.0): an administrator pastes real
// version names, sees how a rule reads them, and only then saves it.

import (
	"encoding/json"
	"fmt"
	"net/http"
	"strings"

	"version-relay/internal/diffstore"
)

const (
	maxRuleSamples   = 50
	maxRuleSampleLen = 200
	maxRuleLostShown = 5
)

type versionRuleReq struct {
	Pattern string   `json:"pattern"`
	Names   []string `json:"names"`
}

// versionRuleRow is how one sample name reads under the rule.
type versionRuleRow struct {
	Name       string `json:"name"`
	Recognized bool   `json:"recognized"`
	Product    string `json:"product,omitempty"`
	Version    string `json:"version,omitempty"`
	SubVersion string `json:"sub_version,omitempty"`
	Build      string `json:"build,omitempty"`
	// NewerBy names the sample that is a newer build of the same line.
	NewerBy string `json:"newer_by,omitempty"`
}

type versionRulePreset struct {
	diffstore.VersionRulePreset
	Matched int `json:"matched"`
}

// versionRuleLibrary is what saving the rule does to versions already here.
type versionRuleLibrary struct {
	Total      int      `json:"total"`
	Recognized int      `json:"recognized"`
	LostCount  int      `json:"lost_count"` // recognised now, not under the rule
	Lost       []string `json:"lost"`
}

// handleSettingsNamingPage serves GET /settings/naming (session-level
// shell; only sysadmins may read or change the rule).
func (s *Server) handleSettingsNamingPage(w http.ResponseWriter, r *http.Request) {
	if _, ok := s.currentSession(r); !ok {
		http.Redirect(w, r, "/login?next=/settings/naming", http.StatusFound)
		return
	}
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	if err := s.tmpl.ExecuteTemplate(w, "settings-naming.html", s.chrome(r)); err != nil {
		fmt.Fprintf(w, "渲染版本命名规则页失败: %s\n", s.sanitizePublic(err.Error()))
	}
}

func readVersionRow(pattern, name string) versionRuleRow {
	p := diffstore.ParseVersionName(pattern, name)
	if p.Unrecognized {
		return versionRuleRow{Name: name}
	}
	product := p.App
	if p.Region != diffstore.NoRegion {
		product = p.Region + "-" + p.App
	}
	return versionRuleRow{Name: name, Recognized: true, Product: product, Version: p.Ver, SubVersion: p.SubVersion, Build: p.Build}
}

// handleVersionRulePreview serves POST /api/admin/version-rule/preview
// {pattern, names} (sysadmin only). It changes nothing. An empty pattern
// means the rule in force.
func (s *Server) handleVersionRulePreview(w http.ResponseWriter, r *http.Request) {
	if _, ok := s.guardAdmin(w, r); !ok || s.configUnread(w) {
		return
	}
	var req versionRuleReq
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 32<<10)).Decode(&req); err != nil {
		writeJSONError(w, http.StatusBadRequest, "请求体不是合法 JSON")
		return
	}
	current := s.versionPattern()
	pattern := strings.TrimSpace(req.Pattern)
	if pattern == "" {
		pattern = current
	}
	if pattern != strings.TrimSpace(current) {
		if err := diffstore.CheckVersionRule(pattern); err != nil {
			writeJSONError(w, http.StatusBadRequest, err.Error())
			return
		}
	}
	seen := map[string]bool{}
	names := []string{}
	for _, n := range req.Names {
		if n = strings.TrimSpace(n); n == "" || seen[n] {
			continue
		}
		if len(n) > maxRuleSampleLen {
			writeJSONError(w, http.StatusBadRequest, "版本号太长，请只贴版本文件夹的名字")
			return
		}
		seen[n] = true
		names = append(names, n)
	}
	if len(names) > maxRuleSamples {
		writeJSONError(w, http.StatusBadRequest, "一次最多贴 50 个版本号")
		return
	}

	older := diffstore.CleanableFeatures(pattern, names)
	rows := make([]versionRuleRow, len(names))
	for i, n := range names {
		rows[i] = readVersionRow(pattern, n)
		rows[i].NewerBy = older[n]
	}
	presets := []versionRulePreset{}
	suggest := ""
	for _, p := range diffstore.VersionRulePresets() {
		vp := versionRulePreset{VersionRulePreset: p}
		for _, n := range names {
			if !diffstore.ParseVersionName(p.Pattern, n).Unrecognized {
				vp.Matched++
			}
		}
		if suggest == "" && len(names) > 0 && vp.Matched == len(names) {
			suggest = p.ID
		}
		presets = append(presets, vp)
	}
	lib := versionRuleLibrary{Lost: []string{}}
	for _, e := range s.searchEntries() {
		lib.Total++
		if !diffstore.ParseVersionName(pattern, e.VersionName).Unrecognized {
			lib.Recognized++
		} else if !e.Unrecognized {
			if lib.LostCount++; len(lib.Lost) < maxRuleLostShown {
				lib.Lost = append(lib.Lost, e.VersionName)
			}
		}
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"pattern": pattern, "current": pattern == strings.TrimSpace(current),
		"rows": rows, "presets": presets, "suggest": suggest, "library": lib,
	})
}

// applyNewVersionRule re-files snapshots and the home page after a save.
func (s *Server) applyNewVersionRule(user, ip, oldRule, newRule string) {
	s.auditOp(user, ip, "版本命名规则修改", "diff-config", "旧规则="+oldRule+" 新规则="+newRule)
	s.diffs.ApplyVersionRule()
	s.auditDroppedBaselines()
	s.publishSearch()
}
