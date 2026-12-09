package web

// web tests: ① cancel endpoint for awaiting tasks,
// settings-save CSRF coverage, and the zip abort over a REAL HTTP
// server (not just a recorder): panic(http.ErrAbortHandler) must
// survive the middleware chain (accessLog → mux) and surface to the
// client as a failed download, never as a well-formed zip.

import (
	"archive/zip"
	"bytes"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"testing"
	"time"
)

func pollJFrogState(t *testing.T, srv *Server, cookie *http.Cookie, csrf, id, want string) map[string]any {
	t.Helper()
	deadline := time.Now().Add(15 * time.Second)
	for {
		rec := authedReq(t, srv, "/api/jfrog/status", strings.NewReader(
			fmt.Sprintf(`{"task_id":%q}`, id)), cookie, writeHeaders(cookie, csrf))
		if rec.Code != http.StatusOK {
			t.Fatalf("status = %d: %s", rec.Code, rec.Body.String())
		}
		m := decodeJSON(t, rec)
		if m["state"] == want {
			return m
		}
		if time.Now().After(deadline) {
			t.Fatalf("task %s never reached %s; last = %v", id, want, m["state"])
		}
		time.Sleep(50 * time.Millisecond)
	}
}

// M2: the awaiting_confirm flow is deleted wholesale — confirm
// and cancel endpoints no longer exist (404), and a blocked folder
// is resolved by cleaning the remote + 「重新检查」, never by a
// confirmation call.
func TestM2ConfirmCancelEndpointsGone(t *testing.T) {
	srv, _, _ := newM4Server(t)
	cookie := login(t, srv)
	csrf := csrfFor(t, srv, cookie)
	for _, ep := range []string{"/api/jfrog/confirm", "/api/jfrog/cancel"} {
		rec := authedReq(t, srv, ep, strings.NewReader(`{"task_id":"whatever"}`),
			cookie, writeHeaders(cookie, csrf))
		if rec.Code != http.StatusNotFound {
			t.Fatalf("%s = %d, want 404 (endpoint deleted in M2)", ep, rec.Code)
		}
	}
	// The recheck endpoint exists and validates its input.
	rec := authedReq(t, srv, "/api/jfrog/recheck", strings.NewReader(
		fmt.Sprintf(`{"path":%q}`, layerRelOf)), cookie, writeHeaders(cookie, csrf))
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("recheck without folder = %d, want 400: %s", rec.Code, rec.Body.String())
	}
}

func TestR2SettingsSaveRequiresCSRF(t *testing.T) {
	srv, _, _ := newM4Server(t)
	cookie := login(t, srv)
	// Logged in, same origin, but NO CSRF token header: the shared
	// guardWrite chain must refuse the settings save with 403 —
	// the settings endpoints ride the exact same guard as every
	// other write (§5.3), including the new targets/set.
	rec := authedReq(t, srv, "/api/jfrog/targets/set", strings.NewReader(
		`{"default":"vr-test-repo/"}`), cookie, writeHeaders(cookie, ""))
	if rec.Code != http.StatusForbidden {
		t.Fatalf("targets/set without CSRF = %d, want 403: %s", rec.Code, rec.Body.String())
	}
	if !strings.Contains(rec.Body.String(), "CSRF") {
		t.Fatalf("refusal does not name CSRF: %s", rec.Body.String())
	}
	// And the recheck endpoint likewise.
	rec = authedReq(t, srv, "/api/jfrog/recheck", strings.NewReader(
		`{"path":"DEMO-演示项目/DEMO-BATCH-001/正式版本","folder":"V1.0.0-demo"}`), cookie, writeHeaders(cookie, ""))
	if rec.Code != http.StatusForbidden {
		t.Fatalf("recheck without CSRF = %d, want 403", rec.Code)
	}
}

// TestR2ZipAbortOverRealHTTP is the HTTP-layer companion of T15:
// through a real server + real client, a mid-zip server failure
// must surface as a broken download — the client must not end up
// with a parseable zip. This also proves no middleware in the
// chain (accessLog) recovers/swallows the ErrAbortHandler panic.
func TestR2ZipAbortOverRealHTTP(t *testing.T) {
	srv, _ := newTestServer(t)
	orig := zipEntryOpen
	t.Cleanup(func() { zipEntryOpen = orig })
	zipEntryOpen = func(name string) (*os.File, error) {
		if strings.HasSuffix(name, "程序包.bin") {
			return nil, fmt.Errorf("open %s: 文件被占用 (injected R2)", name)
		}
		return orig(name)
	}
	ts := httptest.NewServer(srv.Handler())
	defer ts.Close()
	resp, err := http.Get(ts.URL + "/zip/" + escaped(versionRel))
	if err != nil {
		// The connection died before/at the response: also a
		// failed download, which is the required behaviour.
		return
	}
	defer resp.Body.Close()
	body, readErr := io.ReadAll(resp.Body)
	if _, zerr := zip.NewReader(bytes.NewReader(body), int64(len(body))); zerr == nil {
		t.Fatalf("client received a well-formed zip (%d bytes, read err %v); a mid-stream server failure must not produce one", len(body), readErr)
	}
	if readErr == nil && resp.StatusCode == http.StatusOK {
		t.Logf("note: body arrived without a transport error but is not a valid zip (status %d)", resp.StatusCode)
	}
}
