package web

import (
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"

	"version-relay/internal/config"
	"version-relay/internal/hashman"
)

const auditLayer = "P1/DEMO/正式版本"

func auditSealedServer(tb testing.TB, size int) (*Server, string) {
	tb.Helper()
	dir := tb.TempDir()
	cfg := &config.Config{}
	cfg.Server.Listen = "127.0.0.1:0"
	cfg.Storage.Root = filepath.Join(dir, "storage")
	cfg.Storage.DataDir = filepath.Join(dir, "data")
	cfg.Storage.TmpDir = filepath.Join(dir, "tmp")
	cfg.Seal.ManifestFileName = "SHA256SUMS.txt"
	cfg.Download.MaxStreams = 8
	cfg.Upload.ChunkSizeMB = 4
	cfg.Upload.SessionExpireHours = 24
	if err := os.MkdirAll(cfg.Storage.Root, 0o755); err != nil {
		tb.Fatal(err)
	}
	srv, err := New(cfg, "test-audit")
	if err != nil {
		tb.Fatal(err)
	}
	tb.Cleanup(srv.Close)
	ver := filepath.Join(cfg.Storage.Root, filepath.FromSlash(auditLayer+"/DEMO-1.0.0"))
	for _, f := range []string{"app.jar", "conf/a.yaml", "conf/子目录/b.sql", "z.txt"} {
		abs := filepath.Join(ver, filepath.FromSlash(f))
		if err := os.MkdirAll(filepath.Dir(abs), 0o755); err != nil {
			tb.Fatal(err)
		}
		if err := os.WriteFile(abs, []byte(f+strings.Repeat("x", size)), 0o644); err != nil {
			tb.Fatal(err)
		}
	}
	if _, _, err := srv.seals.SealLayer(auditLayer, "admin"); err != nil {
		tb.Fatal(err)
	}
	return srv, ver
}

func auditManifest(srv *Server, rel string) *httptest.ResponseRecorder {
	rec := httptest.NewRecorder()
	srv.Handler().ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/api/manifest?path="+url.QueryEscape(rel), nil))
	return rec
}

// TestAuditA3SealedManifestFromSeal: below a sealed layer the manifest
// comes from the seal, byte for byte what a fresh computation gives,
// and without reading the files — proven by content changed behind the
// service's back, which must not change the answer.
func TestAuditA3SealedManifestFromSeal(t *testing.T) {
	srv, ver := auditSealedServer(t, 10)
	for _, sub := range []string{"", "/conf", "/conf/子目录"} {
		es, err := hashman.Collect(filepath.Join(ver, filepath.FromSlash(sub)), "SHA256SUMS.txt")
		if err != nil {
			t.Fatal(err)
		}
		want, err := hashman.Manifest(es)
		if err != nil {
			t.Fatal(err)
		}
		rec := auditManifest(srv, auditLayer+"/DEMO-1.0.0"+sub)
		if rec.Code != http.StatusOK || rec.Header().Get("X-Sealed") != "true" || rec.Body.String() != want {
			t.Fatalf("%q: %d sealed=%q\n%s\nwant\n%s", sub, rec.Code, rec.Header().Get("X-Sealed"), rec.Body, want)
		}
	}
	before := auditManifest(srv, auditLayer+"/DEMO-1.0.0").Body.String()
	abs := filepath.Join(ver, "app.jar")
	b, _ := os.ReadFile(abs)
	_ = os.Chmod(abs, 0o644)
	b[0] ^= 1
	if err := os.WriteFile(abs, b, 0o644); err != nil {
		t.Fatal(err)
	}
	if after := auditManifest(srv, auditLayer+"/DEMO-1.0.0").Body.String(); after != before {
		t.Error("a rotten file changed the manifest of a sealed version")
	}
	// A forged manifest file is refused, not served.
	man := filepath.Join(filepath.Dir(ver), "SHA256SUMS.txt")
	_ = os.Chmod(man, 0o644)
	if err := os.WriteFile(man, []byte(strings.Repeat("0", 64)+"  DEMO-1.0.0/app.jar\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if rec := auditManifest(srv, auditLayer+"/DEMO-1.0.0"); rec.Code != http.StatusConflict {
		t.Errorf("forged manifest: %d", rec.Code)
	}
}

// BenchmarkSealedManifest: go test -bench SealedManifest ./internal/web/
func BenchmarkSealedManifest(b *testing.B) {
	srv, _ := auditSealedServer(b, 64<<20)
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		if rec := auditManifest(srv, auditLayer+"/DEMO-1.0.0"); rec.Code != http.StatusOK {
			b.Fatal(rec.Code)
		}
	}
}

// TestAuditSearchSharesClassNames: 60 builds with the same 5000 classes
// must cost about one list, not 60.
func TestAuditSearchSharesClassNames(t *testing.T) {
	idx := &versionSearchIndex{byRel: map[string]*searchSlot{}}
	heap := func() uint64 {
		runtime.GC()
		var m runtime.MemStats
		runtime.ReadMemStats(&m)
		return m.HeapAlloc
	}
	base := heap()
	for v := 0; v < 60; v++ {
		names := make([]string, 5000)
		for i := range names {
			names[i] = fmt.Sprintf("app.jar!/com/demo/module%02d/DemoService%04d.class", i%40, i)
		}
		if v%2 == 1 {
			names[0] = "app.jar!/com/demo/Extra.class"
		}
		cs := idx.shareClasses(names)
		if cs.names[7] != names[7] || cs.lower[7] != strings.ToLower(names[7]) {
			t.Fatal("wrong list")
		}
		e := withLower(SearchIndexEntry{VersionRel: fmt.Sprint(v), Classes: cs.names, classesLower: cs.lower})
		idx.byRel[e.VersionRel] = &searchSlot{entry: e}
	}
	if used := heap() - base; used > 4<<20 {
		t.Errorf("%d KB for 60 near-identical builds, want about 2 lists", used>>10)
	}
	if len(idx.classLists) != 2 {
		t.Errorf("%d lists, want 2", len(idx.classLists))
	}
	for v := 1; v < 60; v += 2 {
		delete(idx.byRel, fmt.Sprint(v))
	}
	idx.dropUnusedClasses()
	if len(idx.classLists) != 1 || len(idx.classNames) != 10000 {
		t.Errorf("after deletion: %d lists, %d names", len(idx.classLists), len(idx.classNames))
	}
	runtime.KeepAlive(idx)
}
