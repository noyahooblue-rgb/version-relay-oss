package web

import (
	"archive/zip"
	"encoding/json"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestRC4_DiffPageRenders200AndTopbarHasDiffLink(t *testing.T) {
	srv, _, _ := newM2Server(t, "")
	ck, _ := loginAdminForTest(t, srv)

	// GET /diff must render real diff.html with #diff-app (never "diff.html is undefined").
	rec := doAuthGET(t, srv, "/diff", ck, "")
	if rec.Code != http.StatusOK {
		t.Fatalf("GET /diff = %d, want 200: %s", rec.Code, rec.Body.String())
	}
	body := rec.Body.String()
	if !strings.Contains(body, `id="diff-app"`) {
		t.Fatalf("GET /diff missing #diff-app root element")
	}
	if strings.Contains(body, "渲染比对页面失败") || strings.Contains(body, "is undefined") {
		t.Fatalf("GET /diff rendered template error: %s", body)
	}
	if !strings.Contains(body, `href="/diff"`) || !strings.Contains(body, "版本比对") {
		t.Fatalf("topbar missing 版本比对 link")
	}
}

func TestRC4_GlobalSearchFindsVersionFileAndClass(t *testing.T) {
	srv, root, _ := newM2Server(t, "")
	verRel := "DEMO-PROJ/DEMO-BATCH2/正式版本/DEMO-G-APP_V01.1Y_B44"
	verAbs := filepath.Join(root, filepath.FromSlash(verRel))
	if err := os.MkdirAll(verAbs, 0o755); err != nil {
		t.Fatal(err)
	}
	jarPath := filepath.Join(verAbs, "demo-app.jar")
	f, err := os.Create(jarPath)
	if err != nil {
		t.Fatal(err)
	}
	zw := zip.NewWriter(f)
	w, err := zw.Create("com/demo/Rc4SearchTarget.class")
	if err != nil {
		t.Fatal(err)
	}
	_, _ = w.Write([]byte("classbytes"))
	_ = zw.Close()
	_ = f.Close()

	// Capture snapshot (simulates post-seal snapshot) so class names are indexed.
	srv.captureAndDiffVersionFolder(verRel, verAbs)

	for _, tc := range []struct {
		name string
		q    string
		kind string
	}{
		{"version", "DEMO-G-APP_V01.1Y_B44", "version"},
		{"file", "demo-app.jar", "file"},
		{"class", "Rc4SearchTarget.class", "class"},
	} {
		rec := doAuthGET(t, srv, "/api/search?q="+url.QueryEscape(tc.q), nil, "")
		if rec.Code != http.StatusOK {
			t.Fatalf("search %s HTTP %d: %s", tc.name, rec.Code, rec.Body.String())
		}
		var resp struct {
			Results []SearchHit `json:"results"`
		}
		if err := json.Unmarshal(rec.Body.Bytes(), &resp); err != nil {
			t.Fatal(err)
		}
		found := false
		for _, h := range resp.Results {
			if h.Kind == tc.kind && strings.Contains(h.Match, tc.q) {
				found = true
				break
			}
		}
		if !found {
			t.Fatalf("search %s (%q) did not find kind=%s hit; got %+v", tc.name, tc.q, tc.kind, resp.Results)
		}
	}
}
