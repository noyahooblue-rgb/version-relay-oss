package web

import (
	"net/http"
	"strings"
	"testing"

	"version-relay/internal/config"
)

// Phase 1 P1c-3a (overall design v1.5, 删除守卫/入口收口): every entry
// that makes version content change or disappear is system-admin
// only; cancelling 已上生产 is admin-only while setting it is not.
func TestP1c3aDeleteEntriesAdminOnly(t *testing.T) {
	srv, _, _ := newM2Server(t, "")
	cookie := login(t, srv)
	csrf := csrfFor(t, srv, cookie)
	for _, ep := range []string{
		"/api/fs/delete/prepare", "/api/fs/delete",
		"/api/space/delete-batches", "/api/space/delete-layer", "/api/space/delete-project",
		"/api/space/delete-preview",
		"/api/delete/prepare", "/api/delete",
		"/api/trash/restore",
		"/api/seal/release-legacy", "/api/seal/release-legacy-all",
	} {
		rec := authedReq(t, srv, ep, strings.NewReader(`{}`), cookie, writeHeaders(cookie, csrf))
		if rec.Code != http.StatusForbidden || !strings.Contains(rec.Body.String(), "admin_required") {
			t.Errorf("%s by a version admin = %d %s, want 403 admin_required", ep, rec.Code, rec.Body.String())
		}
	}
	// Setting 已上生产 stays open; cancelling is admin-only.
	rec := authedReq(t, srv, "/api/diff/production", strings.NewReader(`{"snapshot_id":"DEMO-NONE","production":false}`), cookie, writeHeaders(cookie, csrf))
	if rec.Code != http.StatusForbidden {
		t.Errorf("cancel production by a version admin = %d, want 403", rec.Code)
	}
	rec = authedReq(t, srv, "/api/diff/production", strings.NewReader(`{"snapshot_id":"DEMO-NONE","production":true}`), cookie, writeHeaders(cookie, csrf))
	if rec.Code == http.StatusForbidden {
		t.Errorf("set production by a version admin = 403, want allowed (404 for the unknown snapshot)")
	}
	// An empty path is a 400 for the admin, not a panic.
	promoteTestAdmin(t, srv)
	if rec := authedReq(t, srv, "/api/fs/delete/prepare", strings.NewReader(`{}`), cookie, writeHeaders(cookie, csrf)); rec.Code != http.StatusBadRequest {
		t.Errorf("fs delete prepare with no path = %d, want 400", rec.Code)
	}
	// The route table says so too (the permission matrix is generated from it).
	want := map[string]bool{"/api/fs/delete": true, "/api/delete": true, "/api/trash/restore": true,
		"/api/space/delete-layer": true, "/api/seal/release-legacy": true, "/api/delete/prepare": true}
	for _, e := range srv.Routes() {
		if want[e.Pattern] && e.Perm != permAdmin {
			t.Errorf("route %s perm = %v, want permAdmin", e.Pattern, e.Perm)
		}
	}
}

func TestP1c3aTrashRetentionDefault30(t *testing.T) {
	cfg, err := config.Load("", false)
	if err != nil {
		t.Fatal(err)
	}
	if got := cfg.Storage.TrashRetentionDays; got != 30 {
		t.Fatalf("trash_retention_days default = %d, want 30", got)
	}
}
