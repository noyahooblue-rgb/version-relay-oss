package web

import (
	"net/http"
	"regexp"
	"strings"
	"testing"
)

// Redesign v2 visual pass: 审计日志 (/admin/audit) migrates audit.js to
// TS + Preact (/static/dist/audit.js) and brings audit.html + audit.css onto
// docs/design-system.md (single workspace card .aud-main, breadcrumbs + icon
// tile, collapsible custom time inputs, empty cells blank without dashes,
// skeleton + retry + 401 auth recovery, token-only CSS with zero hardcoded
// hex colors). Fails on pre-redesign audit page, passes after visual pass.
func TestRedesignV2AuditUI(t *testing.T) {
	srv, _, _ := newM2Server(t, "")
	ck, _ := loginAdminForTest(t, srv)

	// 1. Admin HTML shell: crumbs, icon tile, #audit-app mount, dist/audit.js, no retired audit.js, no inline styles.
	rec := doAuthGET(t, srv, "/admin/audit", ck, "")
	if rec.Code != http.StatusOK {
		t.Fatalf("GET /admin/audit = %d", rec.Code)
	}
	page := rec.Body.String()
	for _, want := range []string{
		`<nav class="crumbs"`,
		`class="tile tile-lg tile-solid"`,
		`<div id="audit-app"`,
		`<script src="/static/dist/audit.js"></script>`,
	} {
		if !strings.Contains(page, want) {
			t.Fatalf("admin /admin/audit lacks %q", want)
		}
	}
	if strings.Contains(page, `src="/static/audit.js"`) {
		t.Fatal("/admin/audit still loads retired /static/audit.js")
	}
	if s, e := strings.Index(page, "<main"), strings.Index(page, "</main>"); s >= 0 && e > s {
		if strings.Contains(page[s:e], `style="`) {
			t.Fatal("audit.html <main> still contains inline style attributes")
		}
	}

	// 2. Manager HTML shell: styled blank-state permission card, no admin bundle.
	if err := srv.users.Add("aud-mgr", "MgrPass123!", 6); err != nil {
		t.Fatalf("add manager: %v", err)
	}
	mgrCk := loginAs(t, srv, "aud-mgr", "MgrPass123!")
	mgrRec := doAuthGET(t, srv, "/admin/audit", mgrCk, "")
	if mgrRec.Code != http.StatusOK {
		t.Fatalf("manager GET /admin/audit = %d", mgrRec.Code)
	}
	mgrPage := mgrRec.Body.String()
	if !strings.Contains(mgrPage, `aud-blank`) {
		t.Fatal("manager /admin/audit lacks redesigned aud-blank permission card")
	}
	if strings.Contains(mgrPage, `/static/dist/audit.js`) {
		t.Fatal("manager /admin/audit must not load admin bundle")
	}

	// 3. audit.css: token-only (zero hardcoded hex colors), responsive <=520px.
	cssRec := doAuthGET(t, srv, "/static/audit.css", ck, "")
	if cssRec.Code != http.StatusOK {
		t.Fatalf("GET /static/audit.css = %d", cssRec.Code)
	}
	css := cssRec.Body.String()
	for _, want := range []string{`.aud-main`, `.aud-table`, `.aud-skeleton`, `@media (max-width: 520px)`} {
		if !strings.Contains(css, want) {
			t.Fatalf("audit.css lacks %q", want)
		}
	}
	hexRe := regexp.MustCompile(`#[0-9a-fA-F]{3,8}\b`)
	if m := hexRe.FindString(css); m != "" {
		t.Fatalf("audit.css must use tokens.css vars only, found hardcoded color %q", m)
	}
	pxFontRe := regexp.MustCompile(`font-size:\s*\d`)
	if m := pxFontRe.FindString(css); m != "" {
		t.Fatalf("audit.css must use --fs-* tokens only, found %q", m)
	}

	// 4. Compiled bundle under 50KB with endpoint, skeleton, walk hooks, and 401 recovery.
	jsRec := doAuthGET(t, srv, "/static/dist/audit.js", ck, "")
	if jsRec.Code != http.StatusOK {
		t.Fatalf("GET /static/dist/audit.js = %d", jsRec.Code)
	}
	js := jsRec.Body.String()
	if len(js) > 50*1024 {
		t.Fatalf("audit.js bundle too large: %d bytes (limit 50KB)", len(js))
	}
	for _, want := range []string{`aud-main`, `aud-skeleton`, `aud-row`, `aud-time`, `aud-action`, `aud-pager`, `aud-msg`, `/login?next=`, `/api/admin/audit/list`} {
		if !strings.Contains(js, want) {
			t.Fatalf("audit.js bundle lacks %q", want)
		}
	}
}
