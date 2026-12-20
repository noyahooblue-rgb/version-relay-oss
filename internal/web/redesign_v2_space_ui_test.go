package web

import (
	"net/http"
	"regexp"
	"strings"
	"testing"
)

// Redesign v2 visual pass: 空间管理 (/settings/space) migrates space.js to
// TS + Preact (/static/dist/space.js) and brings space.html + space.css onto
// docs/design-system.md (single workspace card with inline quota meter + GB
// suffix editor, batch cleanup list with server-driven delete-preview,
// collapsible trash & archive sections with counts, skeleton + retry + 401
// auth recovery, token-only CSS with zero hardcoded hex colors).
// Fails on the pre-redesign space page, passes after the visual pass.
func TestRedesignV2SpaceUI(t *testing.T) {
	srv, _, _ := newM2Server(t, "")
	ck, _ := loginAdminForTest(t, srv)

	// 1. Admin HTML shell: crumbs, icon tile, #space-app mount, dist/space.js, no retired space.js, no inline styles.
	rec := doAuthGET(t, srv, "/settings/space", ck, "")
	if rec.Code != http.StatusOK {
		t.Fatalf("GET /settings/space = %d", rec.Code)
	}
	page := rec.Body.String()
	for _, want := range []string{
		`<nav class="crumbs"`,
		`class="tile tile-lg tile-solid"`,
		`<div id="space-app"`,
		`data-admin="1"`,
		`<script src="/static/dist/space.js"></script>`,
	} {
		if !strings.Contains(page, want) {
			t.Fatalf("admin /settings/space lacks %q", want)
		}
	}
	if strings.Contains(page, `src="/static/space.js"`) {
		t.Fatal("/settings/space still loads retired /static/space.js")
	}
	if s, e := strings.Index(page, "<main"), strings.Index(page, "</main>"); s >= 0 && e > s {
		if strings.Contains(page[s:e], `style="`) {
			t.Fatal("space.html <main> still contains inline style attributes")
		}
	}

	// 2. Manager HTML shell: read-only data-admin="0".
	if err := srv.users.Add("sp-mgr", "MgrPass123!", 6); err != nil {
		t.Fatalf("add manager: %v", err)
	}
	mgrCk := loginAs(t, srv, "sp-mgr", "MgrPass123!")
	mgrRec := doAuthGET(t, srv, "/settings/space", mgrCk, "")
	if mgrRec.Code != http.StatusOK {
		t.Fatalf("manager GET /settings/space = %d", mgrRec.Code)
	}
	if !strings.Contains(mgrRec.Body.String(), `data-admin="0"`) {
		t.Fatal("manager /settings/space lacks data-admin=\"0\"")
	}

	// 3. space.css: token-only (zero hardcoded hex colors), responsive <=520px.
	cssRec := doAuthGET(t, srv, "/static/space.css", ck, "")
	if cssRec.Code != http.StatusOK {
		t.Fatalf("GET /static/space.css = %d", cssRec.Code)
	}
	css := cssRec.Body.String()
	for _, want := range []string{`.sp-main`, `.sp-meter`, `.sp-trash`, `.sp-table`, `@media (max-width: 520px)`} {
		if !strings.Contains(css, want) {
			t.Fatalf("space.css lacks %q", want)
		}
	}
	hexRe := regexp.MustCompile(`#[0-9a-fA-F]{3,8}\b`)
	if m := hexRe.FindString(css); m != "" {
		t.Fatalf("space.css must use tokens.css vars only, found hardcoded color %q", m)
	}

	// 4. Compiled bundle under 50KB with full endpoints + skeleton + 401 recovery.
	jsRec := doAuthGET(t, srv, "/static/dist/space.js", ck, "")
	if jsRec.Code != http.StatusOK {
		t.Fatalf("GET /static/dist/space.js = %d", jsRec.Code)
	}
	js := jsRec.Body.String()
	if len(js) > 50*1024 {
		t.Fatalf("space.js bundle too large: %d bytes (limit 50KB)", len(js))
	}
	for _, want := range []string{
		`sp-main`,
		`sp-meter`,
		`sp-trash`,
		`sp-skeleton`,
		`/login?next=`,
		`/api/space/status`,
		`/api/space/delete-preview`,
		`/api/space/delete-batches`,
		`/api/space/delete-layer`,
		`/api/space/limit`,
		`/api/space/recalibrate`,
		`/api/trash/list`,
		`/api/trash/restore`,
		`/api/trash/release`,
		`/api/trash/empty`,
	} {
		if !strings.Contains(js, want) {
			t.Fatalf("space.js bundle lacks %q", want)
		}
	}
}
