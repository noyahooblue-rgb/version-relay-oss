package web

import (
	"archive/zip"
	"bytes"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"version-relay/internal/config"
)

const (
	batchDir   = "DEMO-演示项目/DEMO-BATCH-001"
	versionRel = batchDir + "/正式版本/V1.0.0-demo"
	betaRel    = batchDir + "/功能版本/V1.1.0-beta"
)

// newTestServer builds the fictional four-level fixture tree (§8.0) and a
// Server over it via the real config-loading path.
func newTestServer(t *testing.T) (*Server, string) {
	t.Helper()
	root := t.TempDir()
	dataDir := t.TempDir()
	dirs := []string{
		filepath.Join(root, filepath.FromSlash(versionRel)),
		filepath.Join(root, filepath.FromSlash(betaRel)),
	}
	for _, d := range dirs {
		if err := os.MkdirAll(d, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	files := map[string]string{
		filepath.Join(dirs[0], "安装说明.txt"):      "虚构安装说明\n",
		filepath.Join(dirs[0], "程序包.bin"):       strings.Repeat("0123456789abcdef", 4096), // 64 KiB
		filepath.Join(dirs[0], "子目录", "配置.ini"): "[demo]\n",
		filepath.Join(dirs[1], "测试数据.csv"):      "a,b,c\n",
	}
	for p, c := range files {
		if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(p, []byte(c), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	cfgYAML := fmt.Sprintf(`
server:
  listen: ":0"
storage:
  root: %q
  data_dir: %q
download:
  max_streams: 2
`, root, dataDir)
	cfgPath := filepath.Join(t.TempDir(), "version-relay.yaml")
	if err := os.WriteFile(cfgPath, []byte(cfgYAML), 0o644); err != nil {
		t.Fatal(err)
	}
	cfg, err := config.Load(cfgPath, true)
	if err != nil {
		t.Fatal(err)
	}
	srv, err := New(cfg, "test")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(srv.Close)
	return srv, root
}

func get(t *testing.T, srv *Server, target string) *httptest.ResponseRecorder {
	t.Helper()
	req := httptest.NewRequest(http.MethodGet, target, nil)
	rec := httptest.NewRecorder()
	srv.Handler().ServeHTTP(rec, req)
	return rec
}

func escaped(rel string) string {
	parts := strings.Split(rel, "/")
	for i, p := range parts {
		parts[i] = url.PathEscape(p)
	}
	return strings.Join(parts, "/")
}

func TestHealth(t *testing.T) {
	srv, _ := newTestServer(t)
	rec := get(t, srv, "/api/health")
	if rec.Code != http.StatusOK || !strings.HasPrefix(rec.Body.String(), "ok") {
		t.Fatalf("health = %d %q", rec.Code, rec.Body.String())
	}
}

func TestBrowseAndListChinese(t *testing.T) {
	srv, _ := newTestServer(t)
	rec := get(t, srv, "/browse/"+escaped("DEMO-演示项目"))
	if rec.Code != http.StatusOK {
		t.Fatalf("browse status %d: %s", rec.Code, rec.Body.String())
	}
	if !strings.Contains(rec.Body.String(), "DEMO-BATCH-001") {
		t.Fatal("browse page does not list the batch dir")
	}
	rec = get(t, srv, "/api/list?path="+url.QueryEscape(versionRel))
	if rec.Code != http.StatusOK {
		t.Fatalf("list status %d: %s", rec.Code, rec.Body.String())
	}
	body := rec.Body.String()
	if !strings.Contains(body, "安装说明.txt") || !strings.Contains(body, "程序包.bin") {
		t.Fatalf("list JSON missing files: %s", body)
	}
}

func TestRangeDownload(t *testing.T) {
	srv, _ := newTestServer(t)
	req := httptest.NewRequest(http.MethodGet, "/dl/"+escaped(versionRel+"/程序包.bin"), nil)
	req.Header.Set("Range", "bytes=100-199")
	rec := httptest.NewRecorder()
	srv.Handler().ServeHTTP(rec, req)
	if rec.Code != http.StatusPartialContent {
		t.Fatalf("range status = %d, want 206", rec.Code)
	}
	if got := rec.Header().Get("Content-Range"); got != "bytes 100-199/65536" {
		t.Fatalf("Content-Range = %q", got)
	}
	want := strings.Repeat("0123456789abcdef", 4096)[100:200]
	if rec.Body.String() != want {
		t.Fatal("range body mismatch")
	}
	// Full GET through the query-param script endpoint too.
	rec = get(t, srv, "/api/file?path="+url.QueryEscape(versionRel+"/程序包.bin"))
	if rec.Code != http.StatusOK || rec.Body.Len() != 65536 {
		t.Fatalf("api/file = %d len %d", rec.Code, rec.Body.Len())
	}
	cd := rec.Header().Get("Content-Disposition")
	if !strings.Contains(cd, "filename*=UTF-8''") {
		t.Fatalf("Content-Disposition lacks RFC5987 name: %q", cd)
	}
}

func TestZipDownloadIntegrity(t *testing.T) {
	srv, root := newTestServer(t)
	rec := get(t, srv, "/zip/"+escaped(versionRel))
	if rec.Code != http.StatusOK {
		t.Fatalf("zip status %d: %s", rec.Code, rec.Body.String())
	}
	zr, err := zip.NewReader(bytes.NewReader(rec.Body.Bytes()), int64(rec.Body.Len()))
	if err != nil {
		t.Fatalf("response is not a valid zip: %v", err)
	}
	got := map[string]string{}
	for _, f := range zr.File {
		if strings.HasSuffix(f.Name, "/") {
			continue
		}
		rc, err := f.Open()
		if err != nil {
			t.Fatal(err)
		}
		b, err := io.ReadAll(rc)
		rc.Close()
		if err != nil {
			t.Fatal(err)
		}
		got[f.Name] = string(b)
	}
	if len(got) != 3 {
		t.Fatalf("zip contains %d files, want 3: %v", len(got), got)
	}
	// Byte-compare against the fixture on disk (Chinese names included).
	for rel, content := range got {
		disk, err := os.ReadFile(filepath.Join(root, filepath.FromSlash(versionRel), filepath.FromSlash(rel)))
		if err != nil {
			t.Fatal(err)
		}
		if content != string(disk) {
			t.Fatalf("zip entry %q content differs from disk", rel)
		}
	}
	if _, ok := got["子目录/配置.ini"]; !ok {
		t.Fatalf("zip missing nested Chinese entry, has %v", got)
	}
}

func TestManifestEndpointVerifiable(t *testing.T) {
	srv, root := newTestServer(t)
	rec := get(t, srv, "/api/manifest?path="+url.QueryEscape(versionRel))
	if rec.Code != http.StatusOK {
		t.Fatalf("manifest status %d: %s", rec.Code, rec.Body.String())
	}
	if got := rec.Header().Get("X-Sealed"); got != "false" {
		t.Fatalf("X-Sealed = %q, want false (M1)", got)
	}
	versionDir := filepath.Join(root, filepath.FromSlash(versionRel))
	manifestPath := filepath.Join(versionDir, "SHA256SUMS.txt")
	if err := os.WriteFile(manifestPath, rec.Body.Bytes(), 0o644); err != nil {
		t.Fatal(err)
	}
	cmd := exec.Command("sha256sum", "-c", "SHA256SUMS.txt")
	cmd.Dir = versionDir
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("sha256sum -c on endpoint output failed: %v\n%s", err, out)
	}
	if n := strings.Count(string(out), ": OK"); n != 3 {
		t.Fatalf("sha256sum -c OK lines = %d, want 3:\n%s", n, out)
	}
}

func TestTraversalAndHiddenRejected(t *testing.T) {
	srv, root := newTestServer(t)
	// Hidden file inside the tree.
	if err := os.WriteFile(filepath.Join(root, filepath.FromSlash(versionRel), ".secret"), []byte("x"), 0o644); err != nil {
		t.Fatal(err)
	}
	cases := []struct {
		target string
		want   int
	}{
		{"/api/file?path=" + url.QueryEscape("../../etc/passwd"), http.StatusBadRequest},
		{"/api/file?path=" + url.QueryEscape("DEMO-演示项目/../../etc/passwd"), http.StatusBadRequest},
		{"/api/file?path=" + url.QueryEscape(`C:\windows\win.ini`), http.StatusBadRequest},
		{"/api/file?path=" + url.QueryEscape(versionRel+"/a.txt:stream"), http.StatusBadRequest},
		{"/api/file?path=" + url.QueryEscape(versionRel+"/CON.txt"), http.StatusBadRequest},
		{"/api/manifest?path=" + url.QueryEscape(".."), http.StatusBadRequest},
		{"/api/file?path=" + url.QueryEscape(versionRel+"/.secret"), http.StatusNotFound},
		{"/api/file?path=" + url.QueryEscape(versionRel+"/不存在.txt"), http.StatusNotFound},
		{"/api/file?path=" + url.QueryEscape(versionRel), http.StatusBadRequest}, // dir, not file
	}
	for _, c := range cases {
		rec := get(t, srv, c.target)
		if rec.Code != c.want {
			t.Errorf("GET %s = %d, want %d (body: %s)", c.target, rec.Code, c.want, rec.Body.String())
		}
	}
}

func TestDownloadSemaphore503(t *testing.T) {
	srv, _ := newTestServer(t) // max_streams: 2 in fixture config
	// Occupy both slots, then a third download must get 503 + Retry-After.
	srv.sem <- struct{}{}
	srv.sem <- struct{}{}
	defer func() { <-srv.sem; <-srv.sem }()
	rec := get(t, srv, "/dl/"+escaped(versionRel+"/程序包.bin"))
	if rec.Code != http.StatusServiceUnavailable {
		t.Fatalf("saturated download = %d, want 503", rec.Code)
	}
	if rec.Header().Get("Retry-After") == "" {
		t.Fatal("503 response lacks Retry-After")
	}
}
