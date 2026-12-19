package web

import (
	"net/http"
	"regexp"
	"strings"
	"testing"
)

// Redesign v2 visual pass: 版本管理员 (/admin/users) migrates admin.js to
// TS + Preact (/static/dist/admin.js) and brings admin.html + admin.css onto
// docs/design-system.md (single primary workspace card .adm-main with one
// .btn-primary, secondary .adm-tokens section with .field .suffix for TTL and
// styled .check scope controls, accessible row menus delegating to
// closeAllMenus, skeleton + error/401 recovery, token-only CSS with zero
// hardcoded hex colors). Fails on pre-redesign admin page, passes after
// visual pass.
func TestRedesignV2AdminUI(t *testing.T) {
	srv, _, _ := newM2Server(t, "")
	ck, _ := loginAdminForTest(t, srv)

	// 1. Admin HTML shell: crumbs, icon tile, #admin-app mount, dist/admin.js, no retired admin.js, no inline styles.
	rec := doAuthGET(t, srv, "/admin/users", ck, "")
	if rec.Code != http.StatusOK {
		t.Fatalf("GET /admin/users = %d", rec.Code)
	}
	page := rec.Body.String()
	for _, want := range []string{
		`<nav class="crumbs"`,
		`class="tile tile-lg tile-solid adm-tile"`,
		`<div id="admin-app"`,
		`<script src="/static/dist/admin.js"></script>`,
	} {
		if !strings.Contains(page, want) {
			t.Fatalf("admin /admin/users lacks %q", want)
		}
	}
	if strings.Contains(page, `src="/static/admin.js"`) {
		t.Fatal("/admin/users still loads retired /static/admin.js")
	}
	if strings.Contains(page, `<noscript>`) {
		t.Fatal("/admin/users must not contain fake <noscript> controls")
	}
	if s, e := strings.Index(page, "<main"), strings.Index(page, "</main>"); s >= 0 && e > s {
		if strings.Contains(page[s:e], `style="`) {
			t.Fatal("admin.html <main> still contains inline style attributes")
		}
	}

	// 2. Manager HTML shell: styled blank-state permission card, no admin bundle.
	if err := srv.users.Add("adm-mgr", "MgrPass123!", 6); err != nil {
		t.Fatalf("add manager: %v", err)
	}
	mgrCk := loginAs(t, srv, "adm-mgr", "MgrPass123!")
	mgrRec := doAuthGET(t, srv, "/admin/users", mgrCk, "")
	if mgrRec.Code != http.StatusOK {
		t.Fatalf("manager GET /admin/users = %d", mgrRec.Code)
	}
	mgrPage := mgrRec.Body.String()
	if !strings.Contains(mgrPage, `adm-blank`) {
		t.Fatal("manager /admin/users lacks redesigned adm-blank permission card")
	}
	if strings.Contains(mgrPage, `/static/dist/admin.js`) {
		t.Fatal("manager /admin/users must not load admin bundle")
	}

	// 3. admin.css: token-only (zero hardcoded hex colors), responsive <=520px.
	cssRec := doAuthGET(t, srv, "/static/admin.css", ck, "")
	if cssRec.Code != http.StatusOK {
		t.Fatalf("GET /static/admin.css = %d", cssRec.Code)
	}
	css := cssRec.Body.String()
	for _, want := range []string{`.adm-main`, `.adm-table`, `.adm-tokens`, `.adm-skeleton`, `@media (max-width: 520px)`} {
		if !strings.Contains(css, want) {
			t.Fatalf("admin.css lacks %q", want)
		}
	}
	hexRe := regexp.MustCompile(`#[0-9a-fA-F]{3,8}\b`)
	if m := hexRe.FindString(css); m != "" {
		t.Fatalf("admin.css must use tokens.css vars only, found hardcoded color %q", m)
	}
	pxFontRe := regexp.MustCompile(`font-size:\s*\d`)
	if m := pxFontRe.FindString(css); m != "" {
		t.Fatalf("admin.css must use --fs-* tokens only, found %q", m)
	}
	if strings.Contains(css, `overflow-x: auto`) {
		t.Fatal("admin.css must not set overflow-x: auto on .adm-table-wrap (clips row menu at 390px)")
	}

	// 4. Compiled bundle under 50KB with key structures, shared confirm, check-label, closeAllMenus, endpoints, and 401 recovery.
	jsRec := doAuthGET(t, srv, "/static/dist/admin.js", ck, "")
	if jsRec.Code != http.StatusOK {
		t.Fatalf("GET /static/dist/admin.js = %d", jsRec.Code)
	}
	js := jsRec.Body.String()
	if len(js) > 50*1024 {
		t.Fatalf("admin.js bundle too large: %d bytes (limit 50KB)", len(js))
	}
	for _, want := range []string{
		`adm-main`,
		`adm-tokens`,
		`adm-skeleton`,
		`check-label`,
		`requireText`,
		`可触发推送 JFrog`,
		`/login?next=`,
		`/api/admin/users/list`,
		`/api/admin/tokens/list`,
		`closeAllMenus`,
	} {
		if !strings.Contains(js, want) {
			t.Fatalf("admin.js bundle lacks %q", want)
		}
	}
	if strings.Contains(js, `adm-modal-backdrop`) {
		t.Fatal("admin.js must use shared VRC.confirm instead of custom adm-modal-backdrop")
	}
}
