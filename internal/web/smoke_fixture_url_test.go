package web

import (
	"archive/zip"
	"bytes"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// Regression test for the Windows exe smoke: the download and zip
// URLs for a fixture whose project folder has a Chinese name are
// derived from the fixture path (segment-wise escaping), exactly as
// the smoke step does, and they reach the files. A URL encoded from
// a different project name — what a hand-written URL becomes after
// a fixture rename — is a 404, which is the failure the smoke hit.
func TestSmokeFixtureChineseURLsFollowTheFixturePath(t *testing.T) {
	srv, root := newTestServer(t)
	fixtureRel := "DEMO-演示项目/DEMO-BATCH-001/正式版本/V1.0.0-smoke"
	dir := filepath.Join(root, filepath.FromSlash(fixtureRel))
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "app.bin"), []byte("fake-app-binary"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "说明.txt"), []byte("虚构说明"), 0o644); err != nil {
		t.Fatal(err)
	}
	relURL := escaped(fixtureRel)
	if !strings.HasPrefix(relURL, "DEMO-%E6%BC%94%E7%A4%BA%E9%A1%B9%E7%9B%AE/") {
		t.Fatalf("segment escaping changed: %s", relURL)
	}

	req := httptest.NewRequest(http.MethodGet, "/dl/"+relURL+"/app.bin", nil)
	req.Header.Set("Range", "bytes=0-3")
	rec := httptest.NewRecorder()
	srv.Handler().ServeHTTP(rec, req)
	if rec.Code != http.StatusPartialContent || rec.Body.String() != "fake" {
		t.Fatalf("range download = %d %q, want 206 \"fake\"", rec.Code, rec.Body.String())
	}

	zrec := get(t, srv, "/zip/"+relURL)
	if zrec.Code != http.StatusOK || !strings.Contains(zrec.Header().Get("Content-Type"), "zip") {
		t.Fatalf("folder zip = %d %q", zrec.Code, zrec.Header().Get("Content-Type"))
	}
	zr, err := zip.NewReader(bytes.NewReader(zrec.Body.Bytes()), int64(zrec.Body.Len()))
	if err != nil {
		t.Fatal(err)
	}
	names := map[string]bool{}
	for _, f := range zr.File {
		names[filepath.Base(f.Name)] = true
	}
	if !names["app.bin"] || !names["说明.txt"] {
		t.Fatalf("zip entries = %v, want app.bin and 说明.txt", names)
	}

	stale := escaped("DEMO-旧项目/DEMO-BATCH-001/正式版本/V1.0.0-smoke") + "/app.bin"
	if r := get(t, srv, "/dl/"+stale); r.Code != http.StatusNotFound {
		t.Fatalf("URL for a renamed fixture = %d, want 404", r.Code)
	}
}
