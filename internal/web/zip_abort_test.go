package web

import (
	"archive/zip"
	"bytes"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// T15 (必改 4, plan §7 阶段 1a / §8): a server-side failure mid-zip
// (a file that passed the pre-walk can no longer be opened) must abort
// the connection without a central directory — the client must NOT
// receive a well-formed zip that silently misses files — and the
// failure must be logged server-side with path and cause.
func TestZipMidStreamOpenFailureAborts(t *testing.T) {
	srv, _ := newTestServer(t)

	orig := zipEntryOpen
	t.Cleanup(func() { zipEntryOpen = orig })
	zipEntryOpen = func(name string) (*os.File, error) {
		if strings.HasSuffix(name, "程序包.bin") {
			return nil, fmt.Errorf("open %s: 文件被占用 (injected T15)", name)
		}
		return orig(name)
	}

	req := httptest.NewRequest(http.MethodGet, "/zip/"+escaped(versionRel), nil)
	rec := httptest.NewRecorder()
	var recovered any
	func() {
		defer func() { recovered = recover() }()
		srv.Handler().ServeHTTP(rec, req)
	}()
	if recovered != http.ErrAbortHandler {
		t.Fatalf("handler panic = %v, want http.ErrAbortHandler", recovered)
	}
	// Whatever partial bytes were streamed must not parse as a zip:
	// no central directory was written.
	if _, err := zip.NewReader(bytes.NewReader(rec.Body.Bytes()), int64(rec.Body.Len())); err == nil {
		t.Fatal("response parses as a valid zip; a mid-stream server failure must not produce one")
	}
	// Server log (daily audit writer under data_dir/logs) names the
	// failing path and the cause.
	logPath := filepath.Join(srv.cfg.Storage.DataDir, "logs",
		"audit-"+time.Now().Format("2006-01-02")+".log")
	body, err := os.ReadFile(logPath)
	if err != nil {
		t.Fatalf("read server log: %v", err)
	}
	if !strings.Contains(string(body), "程序包.bin") {
		t.Fatalf("server log does not name the failing file:\n%s", body)
	}
	if !strings.Contains(string(body), "文件被占用") {
		t.Fatalf("server log does not carry the failure cause:\n%s", body)
	}
}

// failAfterWriter simulates a client that disconnects mid-download:
// writes start failing after a byte budget is exhausted.
type failAfterWriter struct {
	header http.Header
	budget int
}

func (w *failAfterWriter) Header() http.Header {
	if w.header == nil {
		w.header = http.Header{}
	}
	return w.header
}

func (w *failAfterWriter) WriteHeader(int) {}

func (w *failAfterWriter) Write(p []byte) (int, error) {
	if w.budget <= 0 {
		return 0, errors.New("client disconnected (injected)")
	}
	if len(p) > w.budget {
		n := w.budget
		w.budget = 0
		return n, errors.New("client disconnected (injected)")
	}
	w.budget -= len(p)
	return len(p), nil
}

// T15 companion: a client disconnecting mid-zip keeps the historical
// behaviour — the handler finishes quietly (no abort panic, no
// server-error log line).
func TestZipClientDisconnectKeepsOldBehaviour(t *testing.T) {
	srv, _ := newTestServer(t)
	req := httptest.NewRequest(http.MethodGet, "/zip/"+escaped(versionRel), nil)
	w := &failAfterWriter{budget: 128}
	var recovered any
	func() {
		defer func() { recovered = recover() }()
		srv.Handler().ServeHTTP(w, req)
	}()
	if recovered != nil {
		t.Fatalf("client disconnect caused panic %v; want quiet finish", recovered)
	}
	logPath := filepath.Join(srv.cfg.Storage.DataDir, "logs",
		"audit-"+time.Now().Format("2006-01-02")+".log")
	body, _ := os.ReadFile(logPath)
	if strings.Contains(string(body), "打包下载中止") {
		t.Fatalf("client disconnect was logged as a server failure:\n%s", body)
	}
}
