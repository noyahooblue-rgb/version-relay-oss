package web

// plan-0.8.0 M1 HTTP-level tests: legacy (0.7.0) seal recognition
// and release over the API, the layer-seal refusal while legacy
// seals exist below, and the non-compliant type-name note (§1.1/§9).

import (
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func layerStatusViaHTTP(t *testing.T, srv *Server, cookie *http.Cookie, csrf, layer string) map[string]any {
	t.Helper()
	rec := authedReq(t, srv, "/api/seal/layer-status", strings.NewReader(
		fmt.Sprintf(`{"path":%q}`, layer)), cookie, writeHeaders(cookie, csrf))
	if rec.Code != http.StatusOK {
		t.Fatalf("layer-status = %d: %s", rec.Code, rec.Body.String())
	}
	return decodeJSON(t, rec)
}

func TestM1LegacyReleaseFlowHTTP(t *testing.T) {
	srv, root, _ := newM2Server(t, "")
	promoteTestAdmin(t, srv) // P1c-3a: delete/restore entries are admin-only
	cookie := login(t, srv)
	csrf := csrfFor(t, srv, cookie)

	// A 0.7.0 folder seal below the layer.
	seedFolderSealV1(t, srv, versionRel)

	// layer-status exposes it as an old_seal entry (§9 state set).
	st := layerStatusViaHTTP(t, srv, cookie, csrf, layerRelOf)
	legacy, _ := st["legacy_seals"].([]any)
	if len(legacy) != 1 {
		t.Fatalf("legacy_seals = %v", st["legacy_seals"])
	}
	entry := legacy[0].(map[string]any)
	if entry["rel"] != versionRel || entry["effective"] != true {
		t.Fatalf("legacy entry = %v", entry)
	}

	// While a legacy seal exists, sealing the layer is refused (§7).
	rec := authedReq(t, srv, "/api/seal", strings.NewReader(
		fmt.Sprintf(`{"path":%q}`, layerRelOf)), cookie, writeHeaders(cookie, csrf))
	if rec.Code != http.StatusConflict {
		t.Fatalf("seal over legacy = %d, want 409: %s", rec.Code, rec.Body.String())
	}

	// The folder is frozen for writes via the legacy seal.
	sha := strings.Repeat("0", 64)
	rec = authedReq(t, srv, "/api/upload/init", strings.NewReader(
		fmt.Sprintf(`{"target":%q,"size":1,"sha256":%q}`, versionRel+"/x.bin", sha)),
		cookie, writeHeaders(cookie, csrf))
	if rec.Code != http.StatusForbidden {
		t.Fatalf("init into legacy-sealed = %d, want 403", rec.Code)
	}

	// One-click release: manifest archived away, folder writable.
	rec = authedReq(t, srv, "/api/seal/release-legacy", strings.NewReader(
		fmt.Sprintf(`{"path":%q}`, versionRel)), cookie, writeHeaders(cookie, csrf))
	if rec.Code != http.StatusOK {
		t.Fatalf("release-legacy = %d: %s", rec.Code, rec.Body.String())
	}
	if _, err := os.Stat(filepath.Join(root, filepath.FromSlash(versionRel), "SHA256SUMS.txt")); !os.IsNotExist(err) {
		t.Fatal("legacy manifest still in the folder after release")
	}
	st = layerStatusViaHTTP(t, srv, cookie, csrf, layerRelOf)
	if got, _ := st["legacy_seals"].([]any); len(got) != 0 {
		t.Fatalf("legacy_seals after release = %v", got)
	}
	rec = authedReq(t, srv, "/api/upload/init", strings.NewReader(
		fmt.Sprintf(`{"target":%q,"size":1,"sha256":%q}`, versionRel+"/x.bin", sha)),
		cookie, writeHeaders(cookie, csrf))
	if rec.Code != http.StatusOK {
		t.Fatalf("init after release = %d: %s", rec.Code, rec.Body.String())
	}

	// Releasing again (nothing left) → 400; releasing a NEW-format
	// record is refused by the format judgement (§7).
	rec = authedReq(t, srv, "/api/seal/release-legacy", strings.NewReader(
		fmt.Sprintf(`{"path":%q}`, versionRel)), cookie, writeHeaders(cookie, csrf))
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("second release = %d, want 400", rec.Code)
	}
	// Seal the layer (new format), then try to "release" the layer
	// path and a folder under it as if they were legacy.
	sealLayerViaHTTP(t, srv, cookie, csrf, layerRelOf)
	rec = authedReq(t, srv, "/api/seal/release-legacy", strings.NewReader(
		fmt.Sprintf(`{"path":%q}`, versionRel)), cookie, writeHeaders(cookie, csrf))
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("release under new-format layer seal = %d, want 400: %s", rec.Code, rec.Body.String())
	}
}

func TestM1ReleaseLegacyAllHTTP(t *testing.T) {
	srv, root, _ := newM2Server(t, "")
	promoteTestAdmin(t, srv) // P1c-3a: delete/restore entries are admin-only
	cookie := login(t, srv)
	csrf := csrfFor(t, srv, cookie)

	// Two legacy seals: the demo version + a second folder.
	other := layerRelOf + "/V9.9.9-old"
	abs := filepath.Join(root, filepath.FromSlash(other))
	if err := os.MkdirAll(abs, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(abs, "old.bin"), []byte("old"), 0o644); err != nil {
		t.Fatal(err)
	}
	seedFolderSealV1(t, srv, versionRel)
	seedFolderSealV1(t, srv, other)

	rec := authedReq(t, srv, "/api/seal/release-legacy-all", strings.NewReader(
		fmt.Sprintf(`{"path":%q}`, layerRelOf)), cookie, writeHeaders(cookie, csrf))
	if rec.Code != http.StatusOK {
		t.Fatalf("release-legacy-all = %d: %s", rec.Code, rec.Body.String())
	}
	res := decodeJSON(t, rec)
	if got := len(res["released"].([]any)); got != 2 {
		t.Fatalf("released = %v", res)
	}
	if got := len(res["failed"].([]any)); got != 0 {
		t.Fatalf("failed = %v", res)
	}
	st := layerStatusViaHTTP(t, srv, cookie, csrf, layerRelOf)
	if got, _ := st["legacy_seals"].([]any); len(got) != 0 {
		t.Fatalf("legacy_seals after release-all = %v", got)
	}
	// The layer can be sealed now.
	sealLayerViaHTTP(t, srv, cookie, csrf, layerRelOf)
}

func TestM1NonCompliantTypeDirNoteHTTP(t *testing.T) {
	srv, root, _ := newM2Server(t, "")
	cookie := login(t, srv)
	csrf := csrfFor(t, srv, cookie)

	// A level-3 directory whose name is not 正式版本/功能版本.
	badLayer := "DEMO-演示项目/DEMO-BATCH-001/测试版本"
	badVer := badLayer + "/V1"
	abs := filepath.Join(root, filepath.FromSlash(badVer))
	if err := os.MkdirAll(abs, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(abs, "a.txt"), []byte("a"), 0o644); err != nil {
		t.Fatal(err)
	}

	// Browse works and carries the one-line note (§1.1); no seal
	// panel is offered.
	rec := doReq(t, srv, http.MethodGet, "/browse/"+escaped(badLayer), nil,
		map[string]string{"Cookie": cookie.Name + "=" + cookie.Value})
	if rec.Code != http.StatusOK {
		t.Fatalf("browse bad layer = %d", rec.Code)
	}
	if !strings.Contains(rec.Body.String(), "不支持封版与上传 JFrog") {
		t.Fatal("browse page lacks the non-compliant note")
	}
	if strings.Contains(rec.Body.String(), "btn-seal") {
		t.Fatal("non-compliant layer page offers a seal button")
	}
	// Download works too.
	rec = doReq(t, srv, http.MethodGet, "/dl/"+escaped(badVer)+"/a.txt", nil, nil)
	if rec.Code != http.StatusOK || rec.Body.String() != "a" {
		t.Fatalf("download under bad layer = %d %q", rec.Code, rec.Body.String())
	}
	// Sealing it is refused by the whitelist.
	rec = authedReq(t, srv, "/api/seal", strings.NewReader(
		fmt.Sprintf(`{"path":%q}`, badLayer)), cookie, writeHeaders(cookie, csrf))
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("seal bad layer = %d, want 400: %s", rec.Code, rec.Body.String())
	}
	// layer-status still answers (state set + type_name_valid).
	st := layerStatusViaHTTP(t, srv, cookie, csrf, badLayer)
	if st["type_name_valid"] != false || st["state"] != "unsealed" {
		t.Fatalf("bad layer status = %v", st)
	}
}
