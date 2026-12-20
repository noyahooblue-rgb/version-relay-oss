package web

import (
	"net/http"
	"regexp"
	"strings"
	"testing"
)

// Redesign v2 visual pass: JFrog 仓库路径 (/settings/jfrog) migrates
// settings-jfrog.js to TS + Preact (/static/dist/settings-jfrog.js) and brings
// settings-jfrog.html + settings.css onto docs/design-system.md (single
// unified workspace card .jf-main, no untouched red invalid border on initial
// load, collapsible safety note .jf-note, preserved v081/v083 SSR contracts,
// token-only CSS with zero hardcoded hex colors). Fails on pre-redesign page,
// passes after visual pass.
func TestRedesignV2JFrogSettingsUI(t *testing.T) {
	srv, _, _ := newM2Server(t, "")
	ck, _ := loginAdminForTest(t, srv)

	// 1. Admin HTML shell: crumbs, icon tile, #jfrog-settings-app, dist/settings-jfrog.js, no retired script, no inline style.
	rec := doAuthGET(t, srv, "/settings/jfrog", ck, "")
	if rec.Code != http.StatusOK {
		t.Fatalf("GET /settings/jfrog = %d", rec.Code)
	}
	page := rec.Body.String()
	for _, want := range []string{
		`<nav class="crumbs"`,
		`class="tile tile-lg tile-solid jf-tile"`,
		`id="jfrog-settings-app"`,
		`id="cur-default"`,
		`id="cur-effect"`,
		`id="in-default"`,
		`id="btn-save"`,
		`默认路径不含 {类型} 时`,
		`修改只影响之后发起的上传`,
		`<script src="/static/dist/settings-jfrog.js"></script>`,
	} {
		if !strings.Contains(page, want) {
			t.Fatalf("admin /settings/jfrog lacks %q", want)
		}
	}
	if strings.Contains(page, `src="/static/settings-jfrog.js"`) {
		t.Fatal("/settings/jfrog still loads retired /static/settings-jfrog.js")
	}
	if s, e := strings.Index(page, "<main"), strings.Index(page, "</main>"); s >= 0 && e > s {
		if strings.Contains(page[s:e], `style="`) {
			t.Fatal("settings-jfrog.html <main> still contains inline style attributes")
		}
	}

	// 2. Manager HTML shell: read-only notice + current values, NO editable inputs/buttons.
	if err := srv.users.Add("jf-mgr", "MgrPass123!", 6); err != nil {
		t.Fatalf("add manager: %v", err)
	}
	mgrCk := loginAs(t, srv, "jf-mgr", "MgrPass123!")
	mgrRec := doAuthGET(t, srv, "/settings/jfrog", mgrCk, "")
	if mgrRec.Code != http.StatusOK {
		t.Fatalf("manager GET /settings/jfrog = %d", mgrRec.Code)
	}
	mgrPage := mgrRec.Body.String()
	for _, want := range []string{`jf-main`, `当前生效值`, `只有系统管理员可以修改`} {
		if !strings.Contains(mgrPage, want) {
			t.Fatalf("manager /settings/jfrog lacks %q", want)
		}
	}
	for _, absent := range []string{`id="btn-save"`, `id="in-default"`, `id="btn-preview"`} {
		if strings.Contains(mgrPage, absent) {
			t.Fatalf("manager /settings/jfrog must not contain %q", absent)
		}
	}

	// 3. settings.css: token-only (zero hardcoded hex colors), responsive <=520px.
	cssRec := doAuthGET(t, srv, "/static/settings.css", ck, "")
	if cssRec.Code != http.StatusOK {
		t.Fatalf("GET /static/settings.css = %d", cssRec.Code)
	}
	css := cssRec.Body.String()
	for _, want := range []string{`.jf-main`, `.jf-current`, `.jf-preview`, `.jf-note`, `@media (max-width: 520px)`} {
		if !strings.Contains(css, want) {
			t.Fatalf("settings.css lacks %q", want)
		}
	}
	hexRe := regexp.MustCompile(`#[0-9a-fA-F]{3,8}\b`)
	if m := hexRe.FindString(css); m != "" {
		t.Fatalf("settings.css must use tokens.css vars only, found hardcoded color %q", m)
	}
	pxFontRe := regexp.MustCompile(`font-size:\s*\d`)
	if m := pxFontRe.FindString(css); m != "" {
		t.Fatalf("settings.css must use --fs-* tokens only, found %q", m)
	}

	// 4. Compiled bundle under 50KB with endpoints, conflict handling, and 401 recovery.
	jsRec := doAuthGET(t, srv, "/static/dist/settings-jfrog.js", ck, "")
	if jsRec.Code != http.StatusOK {
		t.Fatalf("GET /static/dist/settings-jfrog.js = %d", jsRec.Code)
	}
	js := jsRec.Body.String()
	if len(js) > 50*1024 {
		t.Fatalf("settings-jfrog.js bundle too large: %d bytes (limit 50KB)", len(js))
	}
	for _, want := range []string{
		`jf-main`,
		`/login?next=`,
		`/api/jfrog/targets/preview`,
		`/api/jfrog/targets/set`,
		`/api/jfrog/targets/get`,
	} {
		if !strings.Contains(js, want) {
			t.Fatalf("settings-jfrog.js bundle lacks %q", want)
		}
	}
}
