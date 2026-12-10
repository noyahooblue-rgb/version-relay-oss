package web

import (
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"version-relay/internal/seal"
)

// Phase 1 P1c-1 (overall design v1.5): /api/unseal takes a mode;
// delete is admin-only and names its target; writes inside the
// window honour the locks; only the admin entry clears 需要处理.
func TestP1cUnsealModesHTTP(t *testing.T) {
	srv, root, _ := newM2Server(t, "")
	cookie := login(t, srv)
	csrf := csrfFor(t, srv, cookie)
	sealLayerViaHTTP(t, srv, cookie, csrf, layerRelOf)
	target := filepath.Base(versionRel)
	unseal := func(cookie *http.Cookie, csrf, body string) int {
		return authedReq(t, srv, "/api/unseal", strings.NewReader(body), cookie, writeHeaders(cookie, csrf)).Code
	}
	delBody := fmt.Sprintf(`{"path":%q,"confirm_name":"正式版本","mode":"delete","target":%q}`, layerRelOf, target)
	if code := unseal(cookie, csrf, delBody); code != http.StatusForbidden {
		t.Fatalf("delete unseal by a version admin = %d, want 403", code)
	}
	if code := unseal(cookie, csrf, fmt.Sprintf(`{"path":%q,"confirm_name":"正式版本","mode":"both"}`, layerRelOf)); code != http.StatusBadRequest {
		t.Fatalf("unknown mode = %d, want 400", code)
	}
	promoteTestAdmin(t, srv)
	cookie = login(t, srv)
	csrf = csrfFor(t, srv, cookie)
	if code := unseal(cookie, csrf, fmt.Sprintf(`{"path":%q,"confirm_name":"正式版本","mode":"delete","target":"V0-NONE"}`, layerRelOf)); code != http.StatusBadRequest {
		t.Fatalf("delete unseal of a missing version = %d, want 400", code)
	}
	if code := unseal(cookie, csrf, delBody); code != http.StatusOK {
		t.Fatalf("admin delete unseal = %d", code)
	}
	if code := unseal(cookie, csrf, fmt.Sprintf(`{"path":%q,"confirm_name":"正式版本"}`, layerRelOf)); code != http.StatusConflict {
		t.Fatalf("append inside a delete window = %d, want 409", code)
	}
	mkdir := func(path string) int {
		return authedReq(t, srv, "/api/mkdir", strings.NewReader(fmt.Sprintf(`{"path":%q}`, path)), cookie, writeHeaders(cookie, csrf)).Code
	}
	if code := mkdir(layerRelOf + "/V9-OTHER"); code != http.StatusForbidden {
		t.Fatalf("mkdir of another version in a delete window = %d, want 403", code)
	}
	if code := mkdir(versionRel + "/补传"); code != http.StatusOK && code != http.StatusCreated {
		t.Fatalf("mkdir inside the delete target = %d", code)
	}
	// A loose file at the layer root breaks the reseal → 需要处理.
	if err := os.WriteFile(filepath.Join(root, filepath.FromSlash(layerRelOf), "loose.txt"), []byte("x"), 0o644); err != nil {
		t.Fatal(err)
	}
	if _, _, err := srv.Seals().SealLayer(layerRelOf, m2User); err == nil {
		t.Fatal("reseal with a new root file succeeded")
	}
	clear := func(body string) int {
		return authedReq(t, srv, "/api/seal/clear-abnormal", strings.NewReader(body), cookie, writeHeaders(cookie, csrf)).Code
	}
	if code := clear(fmt.Sprintf(`{"path":%q,"confirm_name":"正式版本"}`, layerRelOf)); code != http.StatusBadRequest {
		t.Fatalf("clear without reason = %d, want 400", code)
	}
	if code := clear(fmt.Sprintf(`{"path":%q,"confirm_name":"正式版本","reason":"已核对"}`, layerRelOf)); code != http.StatusOK {
		t.Fatalf("admin clear = %d", code)
	}
	if st := srv.Seals().LayerStatus(layerRelOf).State; st != seal.StateUnsealed {
		t.Fatalf("state after clear = %s", st)
	}
	if code := clear(fmt.Sprintf(`{"path":%q,"confirm_name":"正式版本","reason":"再清"}`, layerRelOf)); code != http.StatusConflict {
		t.Fatalf("clear of a non-abnormal layer = %d, want 409", code)
	}
}

func TestP1cClearAbnormalAdminOnly(t *testing.T) {
	srv, _, _ := newM2Server(t, "")
	cookie := login(t, srv)
	csrf := csrfFor(t, srv, cookie)
	rec := authedReq(t, srv, "/api/seal/clear-abnormal", strings.NewReader(
		fmt.Sprintf(`{"path":%q,"confirm_name":"正式版本","reason":"x"}`, layerRelOf)), cookie, writeHeaders(cookie, csrf))
	if rec.Code != http.StatusForbidden {
		t.Fatalf("clear by a version admin = %d, want 403", rec.Code)
	}
}
