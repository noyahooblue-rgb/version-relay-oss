package jfrog

// Atlas acceptance tests for rc5 batch 10 (Path B experimental HTTP
// transport), written against qm7zsdrk #455 criteria 3-9 and 11.
// Criteria 1, 2 and 10 live in internal/config and internal/web
// acceptance tests. Claude does not modify these tests.

import (
	"context"
	"crypto/md5"
	"crypto/sha1"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

type recordedReq struct {
	method string
	path   string
	header http.Header
	body   []byte
}

type fakeArt struct {
	mu   sync.Mutex
	reqs []recordedReq
	fn   func(w http.ResponseWriter, r *http.Request, body []byte)
}

func (f *fakeArt) handler(w http.ResponseWriter, r *http.Request) {
	body, _ := io.ReadAll(r.Body)
	f.mu.Lock()
	f.reqs = append(f.reqs, recordedReq{r.Method, r.URL.Path, r.Header.Clone(), body})
	fn := f.fn
	f.mu.Unlock()
	if fn != nil {
		fn(w, r, body)
		return
	}
	w.WriteHeader(http.StatusCreated)
}

func (f *fakeArt) all() []recordedReq {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]recordedReq(nil), f.reqs...)
}

func b10Uploader(t *testing.T, url string) *HTTPUploader {
	t.Helper()
	up, err := NewHTTPUploader(HTTPServerConfig{ServerID: "DEMO", URL: url, User: "DEMO-USER-A", Password: "demo-pass"})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(up.Close)
	return up
}

func b10File(t *testing.T, content string) (string, fileCheck) {
	t.Helper()
	p := filepath.Join(t.TempDir(), "demo.bin")
	if err := os.WriteFile(p, []byte(content), 0o644); err != nil {
		t.Fatal(err)
	}
	s1 := sha1.Sum([]byte(content))
	m5 := md5.Sum([]byte(content))
	return p, fileCheck{SHA1: hex.EncodeToString(s1[:]), MD5: hex.EncodeToString(m5[:]), Size: int64(len(content))}
}

// Criterion 7 (declared first: ProxyFromEnvironment caches the env on
// first use in this test binary). A non-loopback hostname must go
// through HTTP_PROXY.
func TestB10ProxyEffective(t *testing.T) {
	var proxied atomic.Int32
	proxy := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		proxied.Add(1)
		if !strings.Contains(r.URL.Host, "demo-art.invalid") {
			t.Errorf("proxy saw unexpected host %q", r.URL.Host)
		}
		w.WriteHeader(http.StatusCreated)
	}))
	defer proxy.Close()
	t.Setenv("HTTP_PROXY", proxy.URL)
	t.Setenv("http_proxy", proxy.URL)
	t.Setenv("HTTPS_PROXY", proxy.URL)
	t.Setenv("NO_PROXY", "")
	t.Setenv("no_proxy", "")
	up := b10Uploader(t, "http://demo-art.invalid:18081/artifactory/")
	p, want := b10File(t, "demo-proxy-content")
	res, err := up.PutFile(context.Background(), p, "DEMO-repo/demo.bin", want)
	if err != nil {
		t.Fatalf("PutFile via proxy: %v", err)
	}
	if !res.ChecksumHit {
		t.Fatal("expected checksum hit from proxy 201")
	}
	if proxied.Load() == 0 {
		t.Fatal("proxy received no request")
	}
}

// Criterion 3: whitelist refuses before any request is built; the
// fake server must see nothing.
func TestB10WhitelistRefusesBeforeRequest(t *testing.T) {
	fake := &fakeArt{}
	srv := httptest.NewServer(http.HandlerFunc(fake.handler))
	defer srv.Close()
	up := b10Uploader(t, srv.URL+"/artifactory/")
	bad := []struct{ method, path string }{
		{"DELETE", "DEMO-repo/a.bin"},
		{"PATCH", "DEMO-repo/a.bin"},
		{"POST", "api/repositories/DEMO-repo"},
		{"POST", "DEMO-repo/a.bin"},
		{"PUT", "api/move/DEMO-repo/a.bin"},
		{"PUT", "api/copy/DEMO-repo/a.bin"},
		{"GET", "api/trash/DEMO-repo/a.bin"},
		{"GET", "api/storage/DEMO-repo/a.bin"},
		{"PUT", "DEMO-repo/a.bin?overwrite=true"},
		{"PUT", "DEMO-repo/a.bin#frag"},
	}
	for _, b := range bad {
		if _, _, err := up.artifactoryDo(context.Background(), b.method, b.path, nil, 0, nil); err == nil {
			t.Errorf("%s %s: expected refusal", b.method, b.path)
		}
		if err := CheckArtifactoryRequest(b.method, "/"+b.path); err == nil {
			t.Errorf("CheckArtifactoryRequest %s %s: expected refusal", b.method, b.path)
		}
	}
	if n := len(fake.all()); n != 0 {
		t.Fatalf("fake server received %d requests, want 0", n)
	}
	// Allowed forms still pass the gate.
	for _, ok := range []struct{ method, path string }{
		{"GET", "/DEMO-repo/a.bin"}, {"HEAD", "/DEMO-repo/a.bin"},
		{"PUT", "/DEMO-repo/a.bin"}, {"POST", "/api/search/aql"},
	} {
		if err := CheckArtifactoryRequest(ok.method, ok.path); err != nil {
			t.Errorf("CheckArtifactoryRequest %s %s refused: %v", ok.method, ok.path, err)
		}
	}
}

// Criterion 4: checksum hit sends one bodyless PUT; miss sends a
// second PUT with full content and checksum headers.
func TestB10ChecksumDeployHitAndMiss(t *testing.T) {
	p, want := b10File(t, "demo-content-123")
	hit := &fakeArt{}
	srv := httptest.NewServer(http.HandlerFunc(hit.handler))
	defer srv.Close()
	res, err := b10Uploader(t, srv.URL+"/").PutFile(context.Background(), p, "DEMO-repo/demo.bin", want)
	if err != nil || !res.ChecksumHit || res.SentBytes != 0 {
		t.Fatalf("hit: res=%+v err=%v", res, err)
	}
	reqs := hit.all()
	if len(reqs) != 1 || len(reqs[0].body) != 0 || reqs[0].header.Get("X-Checksum-Deploy") != "true" {
		t.Fatalf("hit requests = %+v", reqs)
	}

	miss := &fakeArt{fn: func(w http.ResponseWriter, r *http.Request, body []byte) {
		if r.Header.Get("X-Checksum-Deploy") == "true" {
			w.WriteHeader(http.StatusNotFound)
			return
		}
		w.WriteHeader(http.StatusCreated)
	}}
	srv2 := httptest.NewServer(http.HandlerFunc(miss.handler))
	defer srv2.Close()
	res, err = b10Uploader(t, srv2.URL+"/").PutFile(context.Background(), p, "DEMO-repo/demo.bin", want)
	if err != nil || res.ChecksumHit {
		t.Fatalf("miss: res=%+v err=%v", res, err)
	}
	reqs = miss.all()
	if len(reqs) != 2 {
		t.Fatalf("miss requests = %d, want 2", len(reqs))
	}
	second := reqs[1]
	if string(second.body) != "demo-content-123" ||
		second.header.Get("X-Checksum-Sha1") != want.SHA1 ||
		second.header.Get("X-Checksum") != want.MD5 {
		t.Fatalf("second PUT body/headers wrong: body=%q sha1=%q md5=%q",
			second.body, second.header.Get("X-Checksum-Sha1"), second.header.Get("X-Checksum"))
	}
}

// Criteria 5+6: 403 is a refusal (ErrHTTPForbidden), no overwrite
// parameter is ever sent, and an identical remote triple counts as
// already present while a different triple does not.
func TestB10ForbiddenAndNoOverwrite(t *testing.T) {
	p, want := b10File(t, "demo-content-403")
	fake := &fakeArt{fn: func(w http.ResponseWriter, r *http.Request, body []byte) {
		w.WriteHeader(http.StatusForbidden)
	}}
	srv := httptest.NewServer(http.HandlerFunc(fake.handler))
	defer srv.Close()
	_, err := b10Uploader(t, srv.URL+"/").PutFile(context.Background(), p, "DEMO-repo/demo.bin", want)
	if !errors.Is(err, ErrHTTPForbidden) {
		t.Fatalf("403 err = %v, want ErrHTTPForbidden", err)
	}
	for _, r := range fake.all() {
		if strings.Contains(r.path, "?") {
			t.Fatalf("request carried query (overwrite?): %s", r.path)
		}
		for k := range r.header {
			if strings.Contains(strings.ToLower(k), "overwrite") {
				t.Fatalf("overwrite header sent: %s", k)
			}
		}
	}
	same := remoteEntry{SHA1: want.SHA1, MD5: want.MD5, Size: want.Size}
	if !tripleEqual(want, same) {
		t.Fatal("identical triple must count as already present")
	}
	diff := remoteEntry{SHA1: strings.Repeat("0", 40), MD5: want.MD5, Size: want.Size}
	if tripleEqual(want, diff) {
		t.Fatal("different triple must not count as present (same-name intercept)")
	}
}

// Criterion 8: 100 small files reuse connections (new conns <= 4).
func TestB10ConnectionReuse100Files(t *testing.T) {
	var conns atomic.Int32
	fake := &fakeArt{}
	srv := httptest.NewUnstartedServer(http.HandlerFunc(fake.handler))
	srv.Config.ConnState = func(_ net.Conn, s http.ConnState) {
		if s == http.StateNew {
			conns.Add(1)
		}
	}
	srv.Start()
	defer srv.Close()
	up := b10Uploader(t, srv.URL+"/")
	dir := t.TempDir()
	for i := 0; i < 100; i++ {
		content := fmt.Sprintf("demo-%d", i)
		p := filepath.Join(dir, fmt.Sprintf("f%03d.bin", i))
		if err := os.WriteFile(p, []byte(content), 0o644); err != nil {
			t.Fatal(err)
		}
		s1 := sha1.Sum([]byte(content))
		m5 := md5.Sum([]byte(content))
		want := fileCheck{SHA1: hex.EncodeToString(s1[:]), MD5: hex.EncodeToString(m5[:]), Size: int64(len(content))}
		if _, err := up.PutFile(context.Background(), p, fmt.Sprintf("DEMO-repo/f%03d.bin", i), want); err != nil {
			t.Fatalf("file %d: %v", i, err)
		}
	}
	if n := conns.Load(); n > 4 {
		t.Fatalf("new connections = %d, want <= 4", n)
	}
}

// Criterion 9: stop during transfer — in-flight files finish, the
// rest are not dispatched; a resume batch sends only the missing.
func TestB10StopInFlightFinishResumeOnlyMissing(t *testing.T) {
	release := make(chan struct{})
	var hits atomic.Int32
	fake := &fakeArt{fn: func(w http.ResponseWriter, r *http.Request, body []byte) {
		hits.Add(1)
		<-release // hold every request until the test lets go
		w.WriteHeader(http.StatusCreated)
	}}
	srv := httptest.NewServer(http.HandlerFunc(fake.handler))
	defer srv.Close()
	up := b10Uploader(t, srv.URL+"/")
	dir := t.TempDir()
	var batch []string
	manifest := map[string]fileCheck{}
	for i := 0; i < 12; i++ {
		rel := fmt.Sprintf("f%02d.bin", i)
		content := "demo-" + rel
		if err := os.WriteFile(filepath.Join(dir, rel), []byte(content), 0o644); err != nil {
			t.Fatal(err)
		}
		s1 := sha1.Sum([]byte(content))
		m5 := md5.Sum([]byte(content))
		manifest[rel] = fileCheck{SHA1: hex.EncodeToString(s1[:]), MD5: hex.EncodeToString(m5[:]), Size: int64(len(content))}
		batch = append(batch, rel)
	}
	mctx, mcancel := context.WithCancel(context.Background())
	defer mcancel()
	m := &Manager{
		HTTP:    up,
		ctx:     mctx,
		cancel:  mcancel,
		tasks:   map[string]*Task{"t1": {ID: "t1", Folders: []FolderResult{{Name: "V1", TargetPrefix: "DEMO-repo/V1/"}}}},
		stopReq: map[string]bool{},
	}
	fr := m.tasks["t1"].Folders[0]
	refused := map[string]bool{}
	var mu sync.Mutex
	done := make(chan error, 1)
	go func() {
		done <- m.httpTransfer(context.Background(), "t1", 0, dir, fr, batch, manifest, refused, &mu)
	}()
	// Wait until the 4 workers are in flight, then request stop.
	deadline := time.Now().Add(10 * time.Second)
	for hits.Load() < SpecThreads && time.Now().Before(deadline) {
		time.Sleep(5 * time.Millisecond)
	}
	if hits.Load() < SpecThreads {
		t.Fatalf("only %d requests in flight", hits.Load())
	}
	m.mu.Lock()
	m.stopReq["t1"] = true
	m.mu.Unlock()
	close(release) // in-flight files finish
	if err := <-done; err != nil {
		t.Fatalf("httpTransfer after stop: %v", err)
	}
	sent := map[string]bool{}
	for _, r := range fake.all() {
		sent[filepath.Base(r.path)] = true
	}
	if len(sent) >= len(batch) {
		t.Fatalf("stop dispatched everything: %d/%d", len(sent), len(batch))
	}
	if len(sent) < SpecThreads {
		t.Fatalf("in-flight files did not finish: %d sent", len(sent))
	}
	// Resume: only the missing files go up.
	var missing []string
	for _, rel := range batch {
		if !sent[rel] {
			missing = append(missing, rel)
		}
	}
	m.mu.Lock()
	m.stopReq["t1"] = false
	m.mu.Unlock()
	before := len(fake.all())
	if err := m.httpTransfer(context.Background(), "t1", 0, dir, fr, missing, manifest, refused, &mu); err != nil {
		t.Fatalf("resume httpTransfer: %v", err)
	}
	for _, r := range fake.all()[before:] {
		if sent[filepath.Base(r.path)] {
			t.Fatalf("resume re-sent already-landed file %s", r.path)
		}
	}
}

// Criterion 11: HTTP requests are built only in httpupload.go's
// artifactoryDo within internal/jfrog, and no DELETE method exists
// anywhere in the repo's Go sources (outside gate/test data).
func TestB10GateScanSingleRequestSiteNoDelete(t *testing.T) {
	entries, err := os.ReadDir(".")
	if err != nil {
		t.Fatal(err)
	}
	for _, e := range entries {
		name := e.Name()
		if e.IsDir() || !strings.HasSuffix(name, ".go") || strings.HasSuffix(name, "_test.go") {
			continue
		}
		data, err := os.ReadFile(name)
		if err != nil {
			t.Fatal(err)
		}
		src := string(data)
		if name != "httpupload.go" {
			for _, tok := range []string{"http.NewRequest", "client.Do(", ".Do(req"} {
				if strings.Contains(src, tok) {
					t.Fatalf("%s builds/sends HTTP requests outside httpupload.go (%s)", name, tok)
				}
			}
		}
		if name != "gate.go" && (strings.Contains(src, "http.MethodDelete") || strings.Contains(src, `"DELETE"`)) {
			t.Fatalf("%s contains DELETE request method", name)
		}
	}
	// Whole repo: no DELETE as a request method outside tests/gate.
	root := filepath.Join("..", "..")
	err = filepath.WalkDir(root, func(path string, d os.DirEntry, err error) error {
		if err != nil || d.IsDir() {
			if d != nil && d.IsDir() && (d.Name() == ".git" || d.Name() == "node_modules") {
				return filepath.SkipDir
			}
			return err
		}
		rel, _ := filepath.Rel(root, path)
		rel = filepath.ToSlash(rel)
		if !strings.HasSuffix(rel, ".go") || strings.HasSuffix(rel, "_test.go") || rel == "internal/jfrog/gate.go" {
			return nil
		}
		data, rerr := os.ReadFile(path)
		if rerr != nil {
			return rerr
		}
		if strings.Contains(string(data), "http.MethodDelete") {
			t.Fatalf("%s uses http.MethodDelete", rel)
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
}

// Credentials come only from jfrog-cli.conf; encrypted or missing
// config is refused (criterion 2's loader half).
func TestB10LoadHTTPServerConfig(t *testing.T) {
	dir := t.TempDir()
	if _, err := LoadHTTPServerConfig(dir, ""); err == nil {
		t.Fatal("missing conf must error")
	}
	enc := `{"enc":true,"artifactory":[{"serverId":"DEMO","url":"http://192.0.2.1:18081/artifactory/","isDefault":true}]}`
	if err := os.WriteFile(filepath.Join(dir, "jfrog-cli.conf"), []byte(enc), 0o644); err != nil {
		t.Fatal(err)
	}
	if _, err := LoadHTTPServerConfig(dir, ""); err == nil || !strings.Contains(err.Error(), "加密") {
		t.Fatalf("encrypted conf err = %v", err)
	}
	ok := `{"artifactory":[{"serverId":"DEMO","url":"http://192.0.2.1:18081/artifactory","user":"DEMO-USER-A","password":"demo-pass","isDefault":true}]}`
	if err := os.WriteFile(filepath.Join(dir, "jfrog-cli.conf"), []byte(ok), 0o644); err != nil {
		t.Fatal(err)
	}
	cfg, err := LoadHTTPServerConfig(dir, "")
	if err != nil || cfg.URL != "http://192.0.2.1:18081/artifactory/" {
		t.Fatalf("cfg=%+v err=%v", cfg, err)
	}
	if _, err := LoadHTTPServerConfig(dir, "NOPE"); err == nil {
		t.Fatal("unknown server must error")
	}
}

// Redirects are refused, not followed (walkthrough point).
func TestB10RedirectNotFollowed(t *testing.T) {
	var targetHits atomic.Int32
	target := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		targetHits.Add(1)
		w.WriteHeader(http.StatusCreated)
	}))
	defer target.Close()
	redir := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, target.URL+"/DEMO-repo/demo.bin", http.StatusTemporaryRedirect)
	}))
	defer redir.Close()
	p, want := b10File(t, "demo-redirect")
	_, err := b10Uploader(t, redir.URL+"/").PutFile(context.Background(), p, "DEMO-repo/demo.bin", want)
	if err == nil {
		t.Fatal("redirect response must not count as uploaded")
	}
	if targetHits.Load() != 0 {
		t.Fatal("redirect was followed")
	}
}
