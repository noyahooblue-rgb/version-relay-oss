// JFrog target-path settings endpoints + settings page
// (plan-0.7.0 §3.2/§3.4, stage 1d).
//
// get/set/preview are POST and pass the full write guard (login +
// CSRF + origin + IP whitelist), exactly like the other JFrog
// endpoints. Writes go through the stage-1c TargetStore (cross-
// process lock + revision check); a successful web save is recorded
// in the operation audit log with the old → new values of the items
// that actually changed (§3.4). Preview expands templates with the
// very same jfrog.Expand the Start pipeline uses, so the previewed
// paths cannot drift from the real upload targets (T11).
package web

import (
	"encoding/json"
	"fmt"
	"html/template"
	"io"
	"net/http"
	"sort"
	"strings"
	"time"

	"version-relay/internal/jfrog"
)

// jfrogTargetsView is the wire shape of the three templates plus
// their provenance (who/when/how last changed).
type jfrogTargetsView struct {
	Default        string `json:"default"`
	FormalOverride string `json:"formal_override"`
	FuncOverride   string `json:"func_override"`
	Revision       int    `json:"revision"`
	UpdatedBy      string `json:"updated_by"`
	UpdatedAt      string `json:"updated_at"` // RFC3339; "" when never saved
	UpdatedVia     string `json:"updated_via"`
}

func targetsView(t jfrog.Targets) jfrogTargetsView {
	v := jfrogTargetsView{
		Default:        t.Default,
		FormalOverride: t.FormalOverride,
		FuncOverride:   t.FuncOverride,
		Revision:       t.Revision,
		UpdatedBy:      t.UpdatedBy,
		UpdatedVia:     t.UpdatedVia,
	}
	if !t.UpdatedAt.IsZero() {
		v.UpdatedAt = t.UpdatedAt.Format(time.RFC3339)
	}
	return v
}

// dispTargetVal renders a template value for audit lines: an empty
// override reads as （空） instead of a blank gap.
func dispTargetVal(v string) string {
	if v == "" {
		return "（空）"
	}
	return v
}

// targetChangeList builds the §3.4 audit result fragments: one
// "名称: 旧值 → 新值" entry per item that actually changed. The
// names use the settings page's current wording (plan-0.8.0 §2
// feedback 3: 默认路径 / 按版本类型单独设置）.
func targetChangeList(old, next jfrog.Targets) []string {
	var parts []string
	if old.Default != next.Default {
		parts = append(parts, fmt.Sprintf("默认路径: %s → %s", dispTargetVal(old.Default), dispTargetVal(next.Default)))
	}
	if old.FormalOverride != next.FormalOverride {
		parts = append(parts, fmt.Sprintf("正式版本单独设置: %s → %s", dispTargetVal(old.FormalOverride), dispTargetVal(next.FormalOverride)))
	}
	if old.FuncOverride != next.FuncOverride {
		parts = append(parts, fmt.Sprintf("功能版本单独设置: %s → %s", dispTargetVal(old.FuncOverride), dispTargetVal(next.FuncOverride)))
	}
	return parts
}

// decodeTargetsBody decodes a targets request body. Pointer fields
// distinguish "item not given" (leave unchanged / fall back to the
// stored value) from "given as empty" (clear an override).
type targetsBody struct {
	Default  *string `json:"default"`
	Formal   *string `json:"formal_override"`
	Func     *string `json:"func_override"`
	Revision *int    `json:"revision"`
	Batch    string  `json:"batch"`
}

func decodeTargetsBody(w http.ResponseWriter, r *http.Request) (targetsBody, bool) {
	var req targetsBody
	if err := json.NewDecoder(io.LimitReader(r.Body, 1<<20)).Decode(&req); err != nil {
		writeJSONError(w, http.StatusBadRequest, "请求体不是合法 JSON")
		return req, false
	}
	return req, true
}

// validateGivenTemplates checks the items a request actually carries
// (default must be a valid template; an override may be empty =
// cleared, otherwise must be valid too).
func validateGivenTemplates(req targetsBody) error {
	if req.Default != nil {
		if err := jfrog.ValidateTemplate(*req.Default); err != nil {
			return fmt.Errorf("默认模板不合法：%w", err)
		}
	}
	if req.Formal != nil && *req.Formal != "" {
		if err := jfrog.ValidateTemplate(*req.Formal); err != nil {
			return fmt.Errorf("正式版本覆盖模板不合法：%w", err)
		}
	}
	if req.Func != nil && *req.Func != "" {
		if err := jfrog.ValidateTemplate(*req.Func); err != nil {
			return fmt.Errorf("功能版本覆盖模板不合法：%w", err)
		}
	}
	return nil
}

// handleJFrogTargetsGet returns the current templates (factory
// default synthesized when never saved) with their provenance.
func (s *Server) handleJFrogTargetsGet(w http.ResponseWriter, r *http.Request) {
	if _, ok := s.guardWrite(w, r); !ok {
		return
	}
	cur, err := s.jfrog.Targets().Get()
	if err != nil {
		writeJSONError(w, http.StatusInternalServerError, err.Error())
		return
	}
	writeJSON(w, http.StatusOK, targetsView(cur))
}

// handleJFrogTargetsSet saves the given template items. Validation
// runs before the store write (and again inside TargetStore.Save);
// a revision conflict is answered 409 so the page can ask for a
// reload instead of silently overwriting the other writer.
func (s *Server) handleJFrogTargetsSet(w http.ResponseWriter, r *http.Request) {
	ac, ok := s.guardWrite(w, r)
	if !ok {
		return
	}
	// §13.5/§13.5.1: JFrog 仓库路径设置只有系统管理员能改；
	// 版本管理员只读（get/preview 不在此列）。
	if !s.requireAdmin(w, r, ac) {
		return
	}
	req, ok := decodeTargetsBody(w, r)
	if !ok {
		return
	}
	if req.Default == nil && req.Formal == nil && req.Func == nil {
		writeJSONError(w, http.StatusBadRequest, "没有给出要修改的模板项（default / formal_override / func_override 至少一项）")
		return
	}
	if err := validateGivenTemplates(req); err != nil {
		writeJSONError(w, http.StatusBadRequest, err.Error())
		return
	}
	store := s.jfrog.Targets()
	cur, err := store.Get()
	if err != nil {
		writeJSONError(w, http.StatusInternalServerError, err.Error())
		return
	}
	next := cur
	if req.Default != nil {
		next.Default = *req.Default
	}
	if req.Formal != nil {
		next.FormalOverride = *req.Formal
	}
	if req.Func != nil {
		next.FuncOverride = *req.Func
	}
	baseRev := cur.Revision
	if req.Revision != nil {
		baseRev = *req.Revision
	}
	saved, previous, err := store.Save(next, baseRev, ac.User, "web")
	if err != nil {
		status := http.StatusBadRequest
		if strings.Contains(err.Error(), "已被他人修改") {
			status = http.StatusConflict
		}
		writeJSONError(w, status, err.Error())
		return
	}
	// The audit's old values come from `previous` — the predecessor
	// Save re-read inside the settings lock — not from the `cur`
	// snapshot above, which another writer may have moved past.
	if changes := targetChangeList(previous, saved); len(changes) > 0 {
		s.auditOp(ac.User, clientIP(r), "JFrog 目标路径设置", "-", strings.Join(changes, "; "))
	}
	writeJSON(w, http.StatusOK, targetsView(saved))
}

// handleJFrogTargetsPreview expands the candidate templates for an
// example batch with the same Expand + validation Start uses, and
// returns, for both version kinds, the expanded base prefix and the
// final sample path with the example subfolder V1.2.0A/ appended.
func (s *Server) handleJFrogTargetsPreview(w http.ResponseWriter, r *http.Request) {
	if _, ok := s.guardWrite(w, r); !ok {
		return
	}
	req, ok := decodeTargetsBody(w, r)
	if !ok {
		return
	}
	if err := validateGivenTemplates(req); err != nil {
		writeJSONError(w, http.StatusBadRequest, err.Error())
		return
	}
	cur, err := s.jfrog.Targets().Get()
	if err != nil {
		writeJSONError(w, http.StatusInternalServerError, err.Error())
		return
	}
	candidate := cur
	if req.Default != nil {
		candidate.Default = *req.Default
	}
	if req.Formal != nil {
		candidate.FormalOverride = *req.Formal
	}
	if req.Func != nil {
		candidate.FuncOverride = *req.Func
	}
	if candidate.Default == "" {
		writeJSONError(w, http.StatusBadRequest, "默认模板不能为空（未配置 jfrog.repo_name 时也没有出厂默认可预览）")
		return
	}
	if err := jfrog.ValidateTemplate(candidate.Default); err != nil {
		writeJSONError(w, http.StatusBadRequest, "默认模板不合法："+err.Error())
		return
	}
	batch := strings.TrimSpace(req.Batch)
	if batch == "" {
		batch = "B20251125"
	}
	type previewOne struct {
		Kind         string `json:"kind"`
		Template     string `json:"template"`
		BasePrefix   string `json:"base_prefix"`
		SamplePath   string `json:"sample_path"`
		SampleFolder string `json:"sample_folder"`
	}
	out := map[string]any{"batch": batch}
	for _, item := range []struct {
		key  string
		kind string
	}{
		{"formal", "正式版本"},
		{"func", "功能版本"},
	} {
		tmpl := candidate.EffectiveTemplate(item.kind)
		base, err := jfrog.Expand(tmpl, batch, item.kind)
		if err != nil {
			writeJSONError(w, http.StatusBadRequest, fmt.Sprintf("%s模板展开失败：%v", item.kind, err))
			return
		}
		out[item.key] = previewOne{
			Kind: item.kind, Template: tmpl, BasePrefix: base,
			SamplePath: base + "V1.2.0A/", SampleFolder: "V1.2.0A",
		}
	}
	writeJSON(w, http.StatusOK, out)
}

// ---------- settings page (§3.2) ----------

type settingsJFrogData struct {
	Version        string
	LoggedIn       bool
	Username       string
	CSRFToken      string
	Default        string
	FormalOverride string
	FuncOverride   string
	Revision       int
	UpdatedBy      string
	UpdatedAt      string
	UpdatedVia     string
	// EffectSentence is the plan-0.8.0 §2 one human sentence at the
	// top of the page stating what the current settings DO.
	EffectSentence string
	// rc6 B3: the proxy the JFrog address goes through (red banner)
	// and the CLI in use.
	Proxy      string
	NoProxyCmd string
	CLIPath    string
	CLIBundled bool
	// M5 top bar fields.
	DisplayName   string
	Initial       string
	IsAdmin       bool
	MyIP          string
	SpaceHint     string
	SpaceHintWarn bool
	// F8 top-bar capsule count (0.8.2 UI g2 CR-D), copied from
	// pageChrome like the other top-bar fields above.
	TransitionCount int
	// AdminNames is a JSON array literal of the system
	// administrators' DISPLAY names only (0.8.3 第三批 #19) —
	// never login names or IPs. settings-jfrog.js reads it from
	// __VR_SETTINGS__.adminNames to fill the read-only banner.
	// Accounts without a display name are omitted rather than
	// falling back to the login name; disabled accounts are
	// omitted (they cannot administer anything).
	AdminNames template.JS
}

// effectSentence renders the current templates' effect in one
// plain sentence, expanding both kinds with an example batch: e.g.
// 「按当前设置，版本文件夹会上传到 example-repo/2026Q4/〈版本文件夹名〉/」
// when both kinds share one base. Expansion failures (unconfigured
// repo) degrade to naming the raw default path.
func effectSentence(cur jfrog.Targets) string {
	const sampleBatch = "2026Q4"
	baseF, errF := jfrog.Expand(cur.EffectiveTemplate("正式版本"), sampleBatch, "正式版本")
	baseG, errG := jfrog.Expand(cur.EffectiveTemplate("功能版本"), sampleBatch, "功能版本")
	if errF != nil || errG != nil {
		if cur.Default == "" {
			return "按当前设置，JFrog 仓库路径尚未配置（未填写默认路径），上传不可用。"
		}
		return fmt.Sprintf("按当前设置，版本文件夹会放在 %s〈版本文件夹名〉/ 下（路径含无法展开的变量，请检查设置）。", cur.Default)
	}
	if baseF == baseG {
		return fmt.Sprintf("按当前设置，正式版本和功能版本都上传到 %s〈版本文件夹名〉/（以批次 %s 为例）。", baseF, sampleBatch)
	}
	return fmt.Sprintf("按当前设置，正式版本上传到 %s〈版本文件夹名〉/，功能版本上传到 %s〈版本文件夹名〉/（以批次 %s 为例）。",
		baseF, baseG, sampleBatch)
}

// handleSettingsJFrogPage serves GET /settings/jfrog. Any
// logged-in account may VIEW the current values; per §13.5 only
// the system administrator may change them — the template renders
// a read-only view (no inputs, no save button) for everyone else
// (F1,: the page must not look editable to a
// version admin when the server would refuse the save anyway).
// Anonymous visitors are sent to the login page.
func (s *Server) handleSettingsJFrogPage(w http.ResponseWriter, r *http.Request) {
	rec, ok := s.currentSession(r)
	if !ok {
		http.Redirect(w, r, "/login?next=/settings/jfrog", http.StatusFound)
		return
	}
	cur, err := s.jfrog.Targets().Get()
	if err != nil {
		writePlainError(w, http.StatusInternalServerError, "读取 JFrog 目标设置失败: "+err.Error())
		return
	}
	data := settingsJFrogData{
		Version:        s.version,
		LoggedIn:       true,
		Username:       rec.Username,
		CSRFToken:      rec.CSRFToken,
		Default:        cur.Default,
		FormalOverride: cur.FormalOverride,
		FuncOverride:   cur.FuncOverride,
		Revision:       cur.Revision,
		UpdatedBy:      cur.UpdatedBy,
		UpdatedVia:     cur.UpdatedVia,
		EffectSentence: effectSentence(cur),
	}
	if !cur.UpdatedAt.IsZero() {
		data.UpdatedAt = cur.UpdatedAt.Format("2006-01-02 15:04") // #15: no seconds
	}
	{
		names := []string{}
		for _, u := range s.users.List() {
			if u.IsAdmin() && !u.Disabled && u.DisplayName != "" {
				names = append(names, u.DisplayName)
			}
		}
		sort.Strings(names)
		raw, _ := json.Marshal(names)
		data.AdminNames = template.JS(raw)
	}
	if s.jfrog != nil {
		chk := s.jfrog.SelfCheck()
		data.Proxy, data.NoProxyCmd = chk.Proxy, chk.NoProxyCmd
		data.CLIPath, data.CLIBundled = s.sanitizePublic(chk.CLIPath), chk.CLIBundled
	}
	ch := s.chrome(r)
	data.DisplayName = ch.DisplayName
	data.Initial = ch.Initial
	data.IsAdmin = ch.IsAdmin
	data.MyIP = ch.MyIP
	data.SpaceHint = ch.SpaceHint
	data.SpaceHintWarn = ch.SpaceHintWarn
	data.TransitionCount = ch.TransitionCount
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	if err := s.tmpl.ExecuteTemplate(w, "settings-jfrog.html", data); err != nil {
		fmt.Fprintf(w, "渲染设置页失败: %s\n", s.sanitizePublic(err.Error()))
	}
}
