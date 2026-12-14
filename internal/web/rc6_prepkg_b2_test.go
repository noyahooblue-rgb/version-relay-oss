package web

import (
	"bytes"
	"fmt"
	"io"
	"mime/multipart"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// TestShareUploadDoesNotHoldLockWhileStreaming verifies b8w7qjwc #508 B2:
// streaming an upload body into the staging temp file must NOT hold shareWriteMu,
// so concurrent share operations (mkdir / fast uploads) are not blocked by a slow uploader.
func TestShareUploadDoesNotHoldLockWhileStreaming(t *testing.T) {
	srv, _, cleanup := newShareTestServer(t)
	defer cleanup()
	ts := httptest.NewServer(srv.Handler())
	defer ts.Close()

	adminClient, adminCSRF := loginTestUser(t, ts.URL, "admin", "AdminPass123!")

	pr, pw := io.Pipe()
	mw := multipart.NewWriter(pw)
	contentType := mw.FormDataContentType()

	streamingStarted := make(chan struct{})
	releaseSlow := make(chan struct{})
	go func() {
		defer pw.Close()
		part, err := mw.CreateFormFile("file", "slow.bin")
		if err != nil {
			return
		}
		_, _ = part.Write([]byte("chunk-1-"))
		close(streamingStarted)
		<-releaseSlow
		_, _ = part.Write([]byte("chunk-2"))
		_ = mw.Close()
	}()

	slowDone := make(chan int, 1)
	go func() {
		req, _ := http.NewRequest("POST", ts.URL+"/api/share/upload", pr)
		req.Header.Set("Content-Type", contentType)
		req.Header.Set("X-CSRF-Token", adminCSRF)
		req.Header.Set("Origin", ts.URL)
		resp, err := adminClient.Do(req)
		if err != nil {
			slowDone <- -1
			return
		}
		_, _ = io.Copy(io.Discard, resp.Body)
		resp.Body.Close()
		slowDone <- resp.StatusCode
	}()

	select {
	case <-streamingStarted:
	case <-time.After(3 * time.Second):
		close(releaseSlow)
		t.Fatal("slow upload did not start streaming in time")
	}
	// Give the server a brief moment to enter io.Copy on the slow upload.
	time.Sleep(80 * time.Millisecond)

	// While slow upload is still streaming, a concurrent mkdir must complete quickly
	// without waiting for the slow upload to finish.
	mkdirDone := make(chan int, 1)
	go func() {
		req, _ := http.NewRequest("POST", ts.URL+"/api/share/mkdir", strings.NewReader(`{"path":"fast-dir"}`))
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("X-CSRF-Token", adminCSRF)
		req.Header.Set("Origin", ts.URL)
		resp, err := adminClient.Do(req)
		if err != nil {
			mkdirDone <- -1
			return
		}
		_, _ = io.Copy(io.Discard, resp.Body)
		resp.Body.Close()
		mkdirDone <- resp.StatusCode
	}()

	select {
	case code := <-mkdirDone:
		if code != http.StatusOK {
			close(releaseSlow)
			t.Fatalf("concurrent mkdir returned %d, want 200", code)
		}
	case <-time.After(1500 * time.Millisecond):
		close(releaseSlow)
		t.Fatal("concurrent mkdir blocked while slow upload was streaming (shareWriteMu held during streaming!)")
	}

	close(releaseSlow)
	select {
	case code := <-slowDone:
		if code != http.StatusOK {
			t.Fatalf("slow upload returned %d, want 200", code)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("slow upload did not finish after release")
	}
}

// TestShareUploadRechecksQuotaBeforeRename verifies the second half of B2:
// if another upload consumes the remaining quota while a slow upload is streaming,
// the slow upload must re-check quota under shareWriteMu before rename, return 413,
// and clean up its temp file.
func TestShareUploadRechecksQuotaBeforeRename(t *testing.T) {
	srv, _, cleanup := newShareTestServer(t)
	defer cleanup()
	if err := srv.setShareQuota(2048); err != nil {
		t.Fatal(err)
	}
	ts := httptest.NewServer(srv.Handler())
	defer ts.Close()

	adminClient, adminCSRF := loginTestUser(t, ts.URL, "admin", "AdminPass123!")

	pr, pw := io.Pipe()
	mw := multipart.NewWriter(pw)
	contentType := mw.FormDataContentType()

	streamingStarted := make(chan struct{})
	releaseSlow := make(chan struct{})
	go func() {
		defer pw.Close()
		part, err := mw.CreateFormFile("file", "slow-1500.bin")
		if err != nil {
			return
		}
		_, _ = part.Write(bytes.Repeat([]byte("A"), 200))
		close(streamingStarted)
		<-releaseSlow
		_, _ = part.Write(bytes.Repeat([]byte("A"), 1300))
		_ = mw.Close()
	}()

	slowDone := make(chan int, 1)
	go func() {
		req, _ := http.NewRequest("POST", ts.URL+"/api/share/upload", pr)
		req.Header.Set("Content-Type", contentType)
		req.Header.Set("X-CSRF-Token", adminCSRF)
		req.Header.Set("Origin", ts.URL)
		resp, err := adminClient.Do(req)
		if err != nil {
			slowDone <- -1
			return
		}
		_, _ = io.Copy(io.Discard, resp.Body)
		resp.Body.Close()
		slowDone <- resp.StatusCode
	}()

	select {
	case <-streamingStarted:
	case <-time.After(3 * time.Second):
		close(releaseSlow)
		t.Fatal("slow upload did not start streaming")
	}
	time.Sleep(80 * time.Millisecond)

	// Fast upload takes 1500 of the 2048-byte quota while slow upload is mid-stream.
	var buf bytes.Buffer
	mwFast := multipart.NewWriter(&buf)
	pFast, _ := mwFast.CreateFormFile("file", "fast-1500.bin")
	_, _ = pFast.Write(bytes.Repeat([]byte("B"), 1500))
	_ = mwFast.Close()

	fastDone := make(chan int, 1)
	go func() {
		req, _ := http.NewRequest("POST", ts.URL+"/api/share/upload", &buf)
		req.Header.Set("Content-Type", mwFast.FormDataContentType())
		req.Header.Set("X-CSRF-Token", adminCSRF)
		req.Header.Set("Origin", ts.URL)
		resp, err := adminClient.Do(req)
		if err != nil {
			fastDone <- -1
			return
		}
		_, _ = io.Copy(io.Discard, resp.Body)
		resp.Body.Close()
		fastDone <- resp.StatusCode
	}()

	select {
	case code := <-fastDone:
		if code != http.StatusOK {
			close(releaseSlow)
			t.Fatalf("fast upload returned %d, want 200", code)
		}
	case <-time.After(1500 * time.Millisecond):
		close(releaseSlow)
		t.Fatal("fast upload blocked by slow upload streaming")
	}

	// Now release slow upload (1500 bytes > remaining 548 bytes): must fail 413 on quota re-check.
	close(releaseSlow)
	select {
	case code := <-slowDone:
		if code != http.StatusRequestEntityTooLarge {
			t.Fatalf("slow upload returned %d after concurrent quota fill, want 413", code)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("slow upload did not finish")
	}

	// Verify slow-1500.bin was NOT committed and no .vr-tmp-* file was left behind.
	if _, err := os.Stat(filepath.Join(srv.shareRoot, "slow-1500.bin")); !os.IsNotExist(err) {
		t.Fatalf("slow-1500.bin should not exist after quota rejection")
	}
	entries, _ := os.ReadDir(srv.shareRoot)
	for _, e := range entries {
		if strings.HasPrefix(e.Name(), ".vr-tmp-") {
			t.Fatalf("leftover staging temp file found: %s", e.Name())
		}
	}
	if got := srv.shareUsedBytes(); got != 1500 {
		t.Fatalf("shareUsedBytes = %d, want 1500 (%s)", got, fmt.Sprintf("quota=%d", srv.shareQuota()))
	}
}
