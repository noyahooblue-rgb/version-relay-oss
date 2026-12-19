package web

import (
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

// Redesign v2 batch 6: the share page is a server-rendered shell (trail,
// heading) plus the Preact bundle. The trail names every folder level:
// app.js moves it into the top bar before any page script runs, so it
// must come from the server (before, a subfolder showed only 共享区).
func TestRedesignB6SharePageShellAndTrail(t *testing.T) {
	srv, _ := newTestServer(t)
	rec := httptest.NewRecorder()
	srv.Handler().ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/share/DEMO-A/DEMO-B", nil))
	if rec.Code != http.StatusOK {
		t.Fatalf("share page: %d", rec.Code)
	}
	body, _ := io.ReadAll(rec.Body)
	page := string(body)
	for _, want := range []string{
		`<a href="/share/DEMO-A">DEMO-A</a>`,
		`<a href="/share/DEMO-A/DEMO-B">DEMO-B</a>`,
		`id="share-app" data-path="DEMO-A/DEMO-B"`,
		`<script src="/static/dist/share.js"></script>`,
	} {
		if !strings.Contains(page, want) {
			t.Fatalf("share page lacks %q", want)
		}
	}
	if strings.Contains(page, "/static/share.js") {
		t.Fatal("the retired share.js is still referenced")
	}
	// The bundle is embedded and served.
	rec = httptest.NewRecorder()
	srv.Handler().ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/static/dist/share.js", nil))
	if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), "/api/share/list") {
		t.Fatalf("bundle: %d (%d bytes)", rec.Code, rec.Body.Len())
	}
}

// Review ax78jgvb P2-1: a folder name with "#" or "%" keeps working in
// the trail (each level is path-escaped).
func TestRedesignB6ShareTrailEscapesNames(t *testing.T) {
	srv, _ := newTestServer(t)
	rec := httptest.NewRecorder()
	srv.Handler().ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/share/v1%23draft/a%25b", nil))
	if rec.Code != http.StatusOK {
		t.Fatalf("share page: %d", rec.Code)
	}
	page := rec.Body.String()
	for _, want := range []string{`href="/share/v1%23draft"`, `href="/share/v1%23draft/a%25b"`} {
		if !strings.Contains(page, want) {
			t.Fatalf("trail lacks %s", want)
		}
	}
}
