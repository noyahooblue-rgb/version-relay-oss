package web

import (
	"net/http"
	"regexp"
	"strings"
	"testing"
)

// Redesign v2 visual pass: 版本比对 (/diff) migrates diff.js to TS + Preact
// (/static/dist/diff.js) and brings diff.html + diff.css onto
// docs/design-system.md (single unified workspace card .df-main, token-only
// diff.css with zero hardcoded hex colors, collapsible secondary baseline-upload
// and admin-config folds with .field .suffix units, zero raw alert(), preserved
// #diff-app and #diff-paused/#diff-migrate-retry SSR hooks). Fails on
// pre-redesign diff page, passes after visual pass.
func TestRedesignV2DiffUI(t *testing.T) {
	srv, _, _ := newM2Server(t, "")
	ck, _ := loginAdminForTest(t, srv)

	// 1. HTML shell: #diff-app, crumbs, tile, dist/diff.js, no retired diff.js, no inline styles.
	rec := doAuthGET(t, srv, "/diff", ck, "")
	if rec.Code != http.StatusOK {
		t.Fatalf("GET /diff = %d", rec.Code)
	}
	page := rec.Body.String()
	for _, want := range []string{
		`id="diff-app"`,
		`<nav class="crumbs"`,
		`class="tile tile-lg tile-solid df-tile"`,
		`<script src="/static/dist/diff.js"></script>`,
	} {
		if !strings.Contains(page, want) {
			t.Fatalf("GET /diff lacks %q", want)
		}
	}
	if strings.Contains(page, `src="/static/diff.js"`) {
		t.Fatal("/diff still loads retired /static/diff.js")
	}
	if s, e := strings.Index(page, "<main"), strings.Index(page, "</main>"); s >= 0 && e > s {
		if strings.Contains(page[s:e], `style="`) {
			t.Fatal("diff.html <main> still contains inline style attributes")
		}
	}

	// 2. diff.css: token-only (zero hardcoded hex colors), responsive <=520px.
	cssRec := doAuthGET(t, srv, "/static/diff.css", ck, "")
	if cssRec.Code != http.StatusOK {
		t.Fatalf("GET /static/diff.css = %d", cssRec.Code)
	}
	css := cssRec.Body.String()
	for _, want := range []string{`.df-main`, `.df-tabs`, `.df-lines`, `.df-fold`, `@media (max-width: 520px)`} {
		if !strings.Contains(css, want) {
			t.Fatalf("diff.css lacks %q", want)
		}
	}
	hexRe := regexp.MustCompile(`#[0-9a-fA-F]{3,8}\b`)
	if m := hexRe.FindString(css); m != "" {
		t.Fatalf("diff.css must use tokens.css vars only, found hardcoded color %q", m)
	}
	pxFontRe := regexp.MustCompile(`font-size:\s*\d`)
	if m := pxFontRe.FindString(css); m != "" {
		t.Fatalf("diff.css must use --fs-* tokens only, found %q", m)
	}

	// 3. Compiled bundle under 64KB (50KB before 0.9.4 added choosing
	// versions, the overview and the list of own jars) with key structures, postForm (no bad_response swallow), and endpoints.
	jsRec := doAuthGET(t, srv, "/static/dist/diff.js", ck, "")
	if jsRec.Code != http.StatusOK {
		t.Fatalf("GET /static/dist/diff.js = %d", jsRec.Code)
	}
	js := jsRec.Body.String()
	if len(js) > 64*1024 {
		t.Fatalf("diff.js bundle too large: %d bytes (limit 64KB)", len(js))
	}
	for _, want := range []string{
		`df-main`,
		`diff-line`,
		`bad_response`,
		`撤销已上生产`,
		`标为已上生产`,
		`/api/diff/plan`,
		`/api/diff/jobs`,
		`/api/admin/diff/own-modules`,
		`/api/diff/report`,
		`/api/diff/snapshots`,
		`/api/diff/compare`,
		`/api/diff/production`,
		`/api/diff/baseline-upload`,
		`/api/diff/migrate-retry`,
		`/api/admin/diff/config/get`,
		`/api/admin/diff/config/set`,
	} {
		if !strings.Contains(js, want) {
			t.Fatalf("diff.js bundle lacks %q", want)
		}
	}
}
