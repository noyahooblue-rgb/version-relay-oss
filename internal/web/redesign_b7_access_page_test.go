package web

import (
	"net/http"
	"strings"
	"testing"
)

// Redesign v2 batch 7: 开放范围与功能开关 runs on the new front-end stack.
// The admin page is a server-rendered shell plus the Preact bundle; the
// CSRF bootstrap still comes before app.js (VR.csrf reads it once).
func TestRedesignB7AccessPageShell(t *testing.T) {
	srv, _, _ := newM2Server(t, "")
	ck, csrf := loginAdminForTest(t, srv)
	rec := doAuthGET(t, srv, "/settings/access", ck, "")
	if rec.Code != http.StatusOK {
		t.Fatalf("GET /settings/access = %d", rec.Code)
	}
	page := rec.Body.String()
	for _, want := range []string{
		`<div id="access-app" data-csrf="`,
		`<script src="/static/dist/settings-access.js"></script>`,
	} {
		if !strings.Contains(page, want) {
			t.Fatalf("access page lacks %q", want)
		}
	}
	if strings.Contains(page, `src="/static/settings-access.js"`) {
		t.Fatal("the retired settings-access.js is still loaded")
	}
	boot := strings.Index(page, "window.__VR_ACCESS__")
	app := strings.Index(page, `<script src="/static/app.js">`)
	if boot < 0 || app < 0 || boot > app {
		t.Fatalf("CSRF bootstrap must precede app.js (boot=%d app=%d)", boot, app)
	}
	// The bundle is embedded, served and talks to the same endpoints.
	rec = doAuthGET(t, srv, "/static/dist/settings-access.js", ck, "")
	body := rec.Body.String()
	if rec.Code != http.StatusOK || !strings.Contains(body, "/api/admin/access/get") || !strings.Contains(body, "/api/admin/access/set") {
		t.Fatalf("bundle: %d (%d bytes)", rec.Code, len(body))
	}
	// The endpoints still accept the page's token.
	if r := doAuthPOST(t, srv, "/api/admin/access/get", `{}`, ck, csrf); r.Code != http.StatusOK {
		t.Fatalf("access/get = %d: %s", r.Code, r.Body.String())
	}
}
