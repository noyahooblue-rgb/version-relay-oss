// final-acceptance B1 on rc1: the
// shipped frontend's upload queue never opened a §14.3 space
// reservation, so the "check before upload" requirement only
// existed at the API layer. The frontend wiring lives in
// web/static/upload.js (reserveFor); these tests pin the
// web-layer behaviour it depends on: two sessions reserving
// concurrently can never jointly exceed the limit (§14.6:
// 两个人同时上传靠预留不超限）, and the release paths the
// queue calls on failure — per-upload abort (Dropped) and the
// whole-session reserve/abort — return the declared bytes.
package web

import (
	"bytes"
	"crypto/sha256"
	"fmt"
	"net/http"
	"net/http/httptest"
	"sync"
	"testing"

	"version-relay/internal/users"
)

const b1User2 = "uploader2"
const b1Pass2 = "correct-horse-43"

// addSecondUploader registers and logs in a second uploader
// reaching the server from the same test client IP. §13: a
// single IP belongs to ONE account (uploader1 owns 192.0.2.1),
// so the second account binds the covering /24 CIDR instead —
// CIDRs may overlap, single IPs may not.
func addSecondUploader(t *testing.T, srv *Server) (*http.Cookie, string) {
	t.Helper()
	if err := srv.Users().Add(b1User2, b1Pass2, srv.cfg.Login.PasswordMinLength); err != nil {
		t.Fatal(err)
	}
	if _, err := srv.Users().SetAllowedIPs(b1User2, []users.IPBinding{{Value: "192.0.2.0/24"}}); err != nil {
		t.Fatal(err)
	}
	cookie := loginAs(t, srv, b1User2, b1Pass2)
	return cookie, csrfFor(t, srv, cookie)
}

// §14.6, web layer: two users reserve CONCURRENTLY against one
// limit; the manager's single critical section admits exactly
// one of them, the refusal carries the winner's reserved bytes
// in its numbers, and the remaining headroom is then exactly
// what a follow-up reservation can take — never more.
func TestB1TwoSessionsConcurrentReserveNeverExceeds(t *testing.T) {
	srv, _, _ := newM2Server(t, "")
	cookie1 := login(t, srv)
	csrf1 := csrfFor(t, srv, cookie1)
	cookie2, csrf2 := addSecondUploader(t, srv)

	used0 := srv.space.Used()
	if _, _, err := srv.space.SetLimit(used0+1000, true); err != nil {
		t.Fatal(err)
	}

	type outcome struct {
		code int
		body map[string]any
	}
	start := make(chan struct{})
	raw := make([]*httptest.ResponseRecorder, 2)
	var wg sync.WaitGroup
	reserve := func(i int, cookie *http.Cookie, csrf, target string) {
		defer wg.Done()
		<-start
		// No decodeJSON in here: t.Fatalf is not goroutine-safe.
		raw[i] = post(t, srv, "/api/space/reserve",
			fmt.Sprintf(`{"files":[{"target":%q,"size":800}]}`, target), cookie, csrf)
	}
	wg.Add(2)
	go reserve(0, cookie1, csrf1, versionRel+"/甲.bin")
	go reserve(1, cookie2, csrf2, versionRel+"/乙.bin")
	close(start)
	wg.Wait()
	results := make([]outcome, 2)
	for i, rec := range raw {
		results[i] = outcome{code: rec.Code, body: decodeJSON(t, rec)}
	}

	okCount, refuseCount := 0, 0
	for _, r := range results {
		switch r.code {
		case http.StatusOK:
			okCount++
			if r.body["session_id"] == nil || r.body["session_id"] == "" {
				t.Fatalf("admitted reserve carried no session_id: %v", r.body)
			}
		case http.StatusConflict:
			refuseCount++
			nums, _ := r.body["numbers"].(map[string]any)
			if nums == nil {
				t.Fatalf("refusal carried no numbers: %v", r.body)
			}
			if nums["reserved"].(float64) != 800 || nums["this_total"].(float64) != 800 {
				t.Fatalf("refusal numbers = %v, want reserved=800 this_total=800", nums)
			}
			if nums["limit"].(float64) != float64(used0+1000) || nums["used"].(float64) != float64(used0) {
				t.Fatalf("refusal numbers = %v, want used=%d limit=%d", nums, used0, used0+1000)
			}
		default:
			t.Fatalf("concurrent reserve = %d: %v", r.code, r.body)
		}
	}
	if okCount != 1 || refuseCount != 1 {
		t.Fatalf("concurrent reserves: %d admitted, %d refused — want exactly 1/1", okCount, refuseCount)
	}
	if got := srv.space.ReservedOutstanding(); got != 800 {
		t.Fatalf("outstanding after race = %d, want 800", got)
	}

	// The remaining headroom is exactly 200: it fits, one more
	// byte does not.
	rec := post(t, srv, "/api/space/reserve",
		fmt.Sprintf(`{"files":[{"target":%q,"size":200}]}`, versionRel+"/丙.bin"), cookie2, csrf2)
	if rec.Code != http.StatusOK {
		t.Fatalf("headroom reserve = %d: %s", rec.Code, rec.Body.String())
	}
	rec = post(t, srv, "/api/space/reserve",
		fmt.Sprintf(`{"files":[{"target":%q,"size":1}]}`, versionRel+"/丁.bin"), cookie1, csrf1)
	if rec.Code != http.StatusConflict {
		t.Fatalf("one-byte-over reserve = %d, want 409: %s", rec.Code, rec.Body.String())
	}
	if got := srv.space.ReservedOutstanding(); got != 1000 {
		t.Fatalf("outstanding at limit = %d, want 1000 (== the whole headroom, never more)", got)
	}
}

// B1 (c)/(f③): an upload opened under a reservation and then
// aborted through /api/upload/abort — the exact call the queue
// makes when an item fails — releases its declared bytes
// immediately (no idle-expiry wait).
func TestB1ReservedInitAbortReleases(t *testing.T) {
	srv, _, _ := newM2Server(t, "")
	cookie := login(t, srv)
	csrf := csrfFor(t, srv, cookie)

	target := versionRel + "/中途放弃.bin"
	rec := post(t, srv, "/api/space/reserve",
		fmt.Sprintf(`{"files":[{"target":%q,"size":800}]}`, target), cookie, csrf)
	if rec.Code != http.StatusOK {
		t.Fatalf("reserve = %d: %s", rec.Code, rec.Body.String())
	}
	sessionID := decodeJSON(t, rec)["session_id"].(string)

	content := bytes.Repeat([]byte("q"), 800)
	sha := fmt.Sprintf("%x", sha256.Sum256(content))
	rec = post(t, srv, "/api/upload/init",
		fmt.Sprintf(`{"target":%q,"size":800,"sha256":%q,"space_session":%q}`, target, sha, sessionID), cookie, csrf)
	if rec.Code != http.StatusOK {
		t.Fatalf("reserved init = %d: %s", rec.Code, rec.Body.String())
	}
	uploadID := decodeJSON(t, rec)["upload_id"].(string)
	if got := srv.space.ReservedOutstanding(); got != 800 {
		t.Fatalf("outstanding before abort = %d, want 800", got)
	}

	rec = post(t, srv, "/api/upload/abort",
		fmt.Sprintf(`{"upload_id":%q}`, uploadID), cookie, csrf)
	if rec.Code != http.StatusOK {
		t.Fatalf("abort = %d: %s", rec.Code, rec.Body.String())
	}
	if got := srv.space.ReservedOutstanding(); got != 0 {
		t.Fatalf("outstanding after abort = %d, want 0 (declared bytes released)", got)
	}
	if _, ok := srv.space.Get(sessionID); ok {
		t.Fatal("reservation still open after its only file was aborted")
	}
	// The aborted upload session is gone too.
	rec = post(t, srv, "/api/upload/status",
		fmt.Sprintf(`{"upload_id":%q}`, uploadID), cookie, csrf)
	if rec.Code != http.StatusNotFound {
		t.Fatalf("status of aborted upload = %d, want 404", rec.Code)
	}
}

// B1 (c): the whole-session /api/space/reserve/abort the
// server offers releases every un-landed file of the session
// and aborts its in-flight upload sessions.
func TestB1ReserveAbortEndpointReleases(t *testing.T) {
	srv, _, _ := newM2Server(t, "")
	cookie := login(t, srv)
	csrf := csrfFor(t, srv, cookie)

	t1, t2 := versionRel+"/整批一.bin", versionRel+"/整批二.bin"
	rec := post(t, srv, "/api/space/reserve",
		fmt.Sprintf(`{"files":[{"target":%q,"size":300},{"target":%q,"size":500}]}`, t1, t2), cookie, csrf)
	if rec.Code != http.StatusOK {
		t.Fatalf("reserve = %d: %s", rec.Code, rec.Body.String())
	}
	sessionID := decodeJSON(t, rec)["session_id"].(string)

	content := bytes.Repeat([]byte("w"), 300)
	sha := fmt.Sprintf("%x", sha256.Sum256(content))
	rec = post(t, srv, "/api/upload/init",
		fmt.Sprintf(`{"target":%q,"size":300,"sha256":%q,"space_session":%q}`, t1, sha, sessionID), cookie, csrf)
	if rec.Code != http.StatusOK {
		t.Fatalf("reserved init = %d: %s", rec.Code, rec.Body.String())
	}
	uploadID := decodeJSON(t, rec)["upload_id"].(string)

	rec = post(t, srv, "/api/space/reserve/abort",
		fmt.Sprintf(`{"session_id":%q}`, sessionID), cookie, csrf)
	if rec.Code != http.StatusOK {
		t.Fatalf("reserve/abort = %d: %s", rec.Code, rec.Body.String())
	}
	released := decodeJSON(t, rec)["released"].([]any)
	if len(released) != 2 {
		t.Fatalf("released = %v, want both un-landed targets", released)
	}
	if got := srv.space.ReservedOutstanding(); got != 0 {
		t.Fatalf("outstanding after reserve/abort = %d, want 0", got)
	}
	rec = post(t, srv, "/api/upload/status",
		fmt.Sprintf(`{"upload_id":%q}`, uploadID), cookie, csrf)
	if rec.Code != http.StatusNotFound {
		t.Fatalf("in-flight upload survived reserve/abort: status = %d, want 404", rec.Code)
	}
}
