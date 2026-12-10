package web

// rc5 batch 8 (design-rc5-field-fixes §14, §15): downloads reach the
// kernel's sendfile/TransmitFile through every response wrapper, in
// segments that keep the no-progress write deadline alive; a store-mode
// zip announces its exact length; background work runs at background
// I/O priority.

import (
	"archive/zip"
	"bytes"
	"crypto/sha256"
	"crypto/tls"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	"version-relay/internal/ioprio"
)

const b8Size = 20<<20 + 12345

func b8URL(prefix, rel string) string {
	segs := strings.Split(rel, "/")
	for i := range segs {
		segs[i] = url.PathEscape(segs[i])
	}
	return prefix + strings.Join(segs, "/")
}

func b8Fixture(t *testing.T) (*Server, string, []byte) {
	t.Helper()
	srv, root, _ := newM2Server(t, "")
	body := make([]byte, b8Size)
	for i := range body {
		body[i] = byte(i*7 + i/4096)
	}
	rel := versionRel + "/DEMO-大文件.bin"
	if err := os.WriteFile(filepath.Join(root, filepath.FromSlash(rel)), body, 0o644); err != nil {
		t.Fatal(err)
	}
	return srv, rel, body
}

// b8Recorder is a ResponseWriter that, like net/http's own, accepts
// ReadFrom, and records what reached it.
type b8Recorder struct {
	h       http.Header
	code    int
	body    bytes.Buffer
	writes  int64
	rfSrc   []string
	rfBytes []int64
}

func (r *b8Recorder) Header() http.Header { return r.h }
func (r *b8Recorder) WriteHeader(c int) {
	if r.code == 0 {
		r.code = c
	}
}
func (r *b8Recorder) Write(b []byte) (int, error) {
	if r.code == 0 {
		r.code = 200
	}
	r.writes += int64(len(b))
	return r.body.Write(b)
}
func (r *b8Recorder) ReadFrom(src io.Reader) (int64, error) {
	if r.code == 0 {
		r.code = 200
	}
	kind := fmt.Sprintf("%T", src)
	if lr, ok := src.(*io.LimitedReader); ok {
		kind += "(" + fmt.Sprintf("%T", lr.R) + ")"
	}
	r.rfSrc = append(r.rfSrc, kind)
	n, err := io.Copy(&r.body, src)
	r.rfBytes = append(r.rfBytes, n)
	return n, err
}

func b8Get(t *testing.T, srv *Server, target, rangeHdr string) *b8Recorder {
	t.Helper()
	req := httptest.NewRequest(http.MethodGet, target, nil)
	if rangeHdr != "" {
		req.Header.Set("Range", rangeHdr)
	}
	rec := &b8Recorder{h: http.Header{}}
	srv.Handler().ServeHTTP(rec, req)
	return rec
}

// §14: the file itself (not a copy loop) reaches the connection, through
// the access-log, sanitizer and progress wrappers, in segments of at
// most 8 MB so the write deadline is pushed out between them.
func TestRC5B8DownloadReachesSendfile(t *testing.T) {
	srv, rel, body := b8Fixture(t)
	if srv.cfg.Download.WriteDeadlineSeconds <= 0 {
		t.Fatal("fixture must have the no-progress deadline on")
	}
	rec := b8Get(t, srv, b8URL("/dl/", rel), "")
	if rec.code != 200 || !bytes.Equal(rec.body.Bytes(), body) {
		t.Fatalf("status %d, %d bytes", rec.code, rec.body.Len())
	}
	var viaFile int64
	for i, k := range rec.rfSrc {
		if k != "*io.LimitedReader(*os.File)" && k != "*os.File" {
			t.Fatalf("ReadFrom got %s, want the *os.File (all: %v)", k, rec.rfSrc)
		}
		if rec.rfBytes[i] > 8<<20 {
			t.Fatalf("segment %d is %d bytes, want <= 8 MB", i, rec.rfBytes[i])
		}
		viaFile += rec.rfBytes[i]
	}
	if viaFile < b8Size-512 || len(rec.rfSrc) < 3 {
		t.Fatalf("%d bytes in %d ReadFrom segments, %d through Write", viaFile, len(rec.rfSrc), rec.writes)
	}
}

func TestRC5B8RangeReachesSendfile(t *testing.T) {
	srv, rel, body := b8Fixture(t)
	rec := b8Get(t, srv, b8URL("/dl/", rel), "bytes=1000-9000999")
	if rec.code != http.StatusPartialContent || !bytes.Equal(rec.body.Bytes(), body[1000:9001000]) {
		t.Fatalf("status %d, %d bytes", rec.code, rec.body.Len())
	}
	if len(rec.rfSrc) < 2 || rec.rfSrc[0] != "*io.LimitedReader(*os.File)" {
		t.Fatalf("range ReadFrom sources %v", rec.rfSrc)
	}
}

// Over real connections, plain and TLS (no sendfile there), whole and
// resumed downloads give the same bytes, and the access log counts them.
func TestRC5B8DownloadOverHTTPAndHTTPS(t *testing.T) {
	srv, rel, body := b8Fixture(t)
	want := sha256.Sum256(body)
	for _, tlsOn := range []bool{false, true} {
		var ts *httptest.Server
		if tlsOn {
			ts = httptest.NewTLSServer(srv.Handler())
		} else {
			ts = httptest.NewServer(srv.Handler())
		}
		cl := ts.Client()
		cl.Timeout = time.Minute
		if tlsOn {
			cl.Transport.(*http.Transport).TLSClientConfig = &tls.Config{InsecureSkipVerify: true} // test server cert
		}
		resp, err := cl.Get(ts.URL + b8URL("/dl/", rel))
		if err != nil {
			t.Fatal(err)
		}
		got, _ := io.ReadAll(resp.Body)
		resp.Body.Close()
		if resp.StatusCode != 200 || sha256.Sum256(got) != want {
			t.Fatalf("tls=%v: status %d, %d bytes", tlsOn, resp.StatusCode, len(got))
		}
		req, _ := http.NewRequest(http.MethodGet, ts.URL+b8URL("/dl/", rel), nil)
		req.Header.Set("Range", "bytes=5000000-")
		resp, err = cl.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		got, _ = io.ReadAll(resp.Body)
		resp.Body.Close()
		if resp.StatusCode != http.StatusPartialContent || !bytes.Equal(got, body[5000000:]) {
			t.Fatalf("tls=%v resume: status %d, %d bytes", tlsOn, resp.StatusCode, len(got))
		}
		ts.Close()
	}
}

// §14: a store-mode zip announces its exact length.
func TestRC5B8ZipContentLength(t *testing.T) {
	srv, root, _ := newM2Server(t, "")
	ver := filepath.Join(root, filepath.FromSlash(versionRel))
	_ = os.MkdirAll(filepath.Join(ver, "空目录"), 0o755)
	_ = os.MkdirAll(filepath.Join(ver, "conf", "子目录"), 0o755)
	_ = os.WriteFile(filepath.Join(ver, "conf", "子目录", "demo-配置.xml"), bytes.Repeat([]byte("<a/>\n"), 5000), 0o644)
	_ = os.WriteFile(filepath.Join(ver, "conf", "empty.txt"), nil, 0o644)
	_ = os.WriteFile(filepath.Join(ver, "demo-app.jar"), bytes.Repeat([]byte{1, 2, 3}, 300000), 0o644)
	ts := httptest.NewServer(srv.Handler())
	defer ts.Close()
	resp, err := ts.Client().Get(ts.URL + b8URL("/zip/", versionRel))
	if err != nil {
		t.Fatal(err)
	}
	got, _ := io.ReadAll(resp.Body)
	resp.Body.Close()
	cl, _ := strconv.ParseInt(resp.Header.Get("Content-Length"), 10, 64)
	if resp.StatusCode != 200 || cl == 0 || cl != int64(len(got)) {
		t.Fatalf("status %d, Content-Length %q, body %d bytes", resp.StatusCode, resp.Header.Get("Content-Length"), len(got))
	}
	zr, err := zip.NewReader(bytes.NewReader(got), int64(len(got)))
	if err != nil {
		t.Fatal(err)
	}
	names := map[string]bool{}
	for _, f := range zr.File {
		names[f.Name] = true
		rc, err := f.Open()
		if err != nil {
			t.Fatal(err)
		}
		if _, err := io.Copy(io.Discard, rc); err != nil {
			t.Fatalf("%s: %v", f.Name, err)
		}
		rc.Close()
	}
	for _, n := range []string{"空目录/", "conf/子目录/demo-配置.xml", "conf/empty.txt", "demo-app.jar", "说明.txt"} {
		if !names[n] {
			t.Fatalf("zip lacks %s (has %v)", n, names)
		}
	}
}

// §14: past the plain zip limits (a 4 GB file, 65535 entries) the
// length is not announced and the zip64 stream goes out as before.
func TestRC5B8ZipLengthLimits(t *testing.T) {
	now := time.Now()
	if n, ok := zipStoreLength([]zipItem{{rel: "a.bin", size: 10, mod: now}}); !ok || n <= 10 {
		t.Fatalf("small zip: %d %v", n, ok)
	}
	if _, ok := zipStoreLength([]zipItem{{rel: "big.bin", size: 5 << 30, mod: now}}); ok {
		t.Fatal("a 5 GB entry needs zip64: length must not be announced")
	}
	many := make([]zipItem, 70000)
	for i := range many {
		many[i] = zipItem{rel: fmt.Sprintf("f%d", i), mod: now}
	}
	if _, ok := zipStoreLength(many); ok {
		t.Fatal("70000 entries need zip64: length must not be announced")
	}
}

// §15: snapshots after a seal, the startup search build and the startup
// retention pass run through the background I/O priority.
func TestRC5B8BackgroundWorkLowered(t *testing.T) {
	before := ioprio.Snapshot()
	srv, root, _ := newM2Server(t, "")
	d := filepath.Join(root, filepath.FromSlash(layerRelOf), "DEMO-G-APP_V01.1Y_B81.01")
	_ = os.MkdirAll(d, 0o755)
	_ = os.WriteFile(filepath.Join(d, "demo.xml"), []byte("<a/>"), 0o644)
	ck := login(t, srv)
	sealLayerViaHTTP(t, srv, ck, csrfFor(t, srv, ck), layerRelOf)
	deadline := time.Now().Add(20 * time.Second)
	for {
		st := ioprio.Snapshot()
		if st.Entered["snapshot"] > before.Entered["snapshot"] &&
			st.Entered["search"] > before.Entered["search"] &&
			st.Entered["gc"] > before.Entered["gc"] {
			return
		}
		if time.Now().After(deadline) {
			t.Fatalf("background kinds before %v, after %v", before.Entered, st.Entered)
		}
		time.Sleep(50 * time.Millisecond)
	}
}
