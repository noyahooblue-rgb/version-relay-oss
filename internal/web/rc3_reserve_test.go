// rc3 — rc2 incremental review, item B1 (server half) and
// the three confirmations. The rc2 frontend wiring opened a
// reservation per batch, but an init WITHOUT space_session still
// only ran the check-only CheckAdHoc: it re-ran the admission
// arithmetic and held NOTHING, so two no-session inits (a direct
// API caller, a browser running a cached pre-B1 upload.js, a
// future frontend change that forgets the field) could each pass
// against the same snapshot and jointly exceed the limit —
// contrary to §14.3. Since rc3 the server opens an IMPLICIT
// single-file reservation for a session-less init: same critical
// section, declared size as hard cap, chunk Touch, abort/expiry
// release, completion converts at actual size. CheckAdHoc was
// removed — an admission check that holds nothing must not exist
// to be mistaken for a hold again.
package web

import (
	"bytes"
	"crypto/sha256"
	"fmt"
	"net/http"
	"net/http/httptest"
	"sync"
	"testing"
	"time"
)

func adHocInit(t *testing.T, srv *Server, target string, size int, cookie *http.Cookie, csrf string) *httptest.ResponseRecorder {
	t.Helper()
	sha := fmt.Sprintf("%x", sha256.Sum256(bytes.Repeat([]byte("a"), size)))
	return post(t, srv, "/api/upload/init",
		fmt.Sprintf(`{"target":%q,"size":%d,"sha256":%q}`, target, size, sha), cookie, csrf)
}

// Pinned test 1 (quota half): two CONCURRENT session-less
// inits whose declared sizes sum past the remaining headroom —
// the second is refused, and its refusal numbers show the first
// init's implicit hold (reserved=800), exactly like an explicit
// reservation. Before rc3 both passed CheckAdHoc against the
// same snapshot and both were admitted.
func TestRC3AdHocConcurrentInitsNeverExceed(t *testing.T) {
	srv, _, _ := newM2Server(t, "")
	cookie1 := login(t, srv)
	csrf1 := csrfFor(t, srv, cookie1)
	cookie2, csrf2 := addSecondUploader(t, srv)

	used0 := srv.space.Used()
	if _, _, err := srv.space.SetLimit(used0+1000, true); err != nil {
		t.Fatal(err)
	}

	start := make(chan struct{})
	raw := make([]*httptest.ResponseRecorder, 2)
	var wg sync.WaitGroup
	init := func(i int, cookie *http.Cookie, csrf, target string) {
		defer wg.Done()
		<-start
		sha := fmt.Sprintf("%x", sha256.Sum256(bytes.Repeat([]byte("a"), 800)))
		raw[i] = post(t, srv, "/api/upload/init",
			fmt.Sprintf(`{"target":%q,"size":800,"sha256":%q}`, target, sha), cookie, csrf)
	}
	wg.Add(2)
	go init(0, cookie1, csrf1, versionRel+"/直传甲.bin")
	go init(1, cookie2, csrf2, versionRel+"/直传乙.bin")
	close(start)
	wg.Wait()

	okCount, refuseCount := 0, 0
	for i, rec := range raw {
		switch rec.Code {
		case http.StatusOK:
			okCount++
		case http.StatusConflict:
			refuseCount++
			nums, _ := decodeJSON(t, rec)["numbers"].(map[string]any)
			if nums == nil {
				t.Fatalf("init %d refusal carried no numbers: %s", i, rec.Body.String())
			}
			if nums["reserved"].(float64) != 800 {
				t.Fatalf("init %d refusal numbers = %v, want reserved=800 (the winner's implicit hold)", i, nums)
			}
		default:
			t.Fatalf("concurrent ad-hoc init %d = %d: %s", i, rec.Code, rec.Body.String())
		}
	}
	if okCount != 1 || refuseCount != 1 {
		t.Fatalf("concurrent ad-hoc inits: %d admitted, %d refused — want exactly 1/1", okCount, refuseCount)
	}
	if got := srv.space.ReservedOutstanding(); got != 800 {
		t.Fatalf("outstanding after race = %d, want 800 (one implicit hold)", got)
	}

	// The remaining headroom is exactly 200 for the next
	// session-less init; one more byte is refused.
	rec := adHocInit(t, srv, versionRel+"/直传丙.bin", 200, cookie2, csrf2)
	if rec.Code != http.StatusOK {
		t.Fatalf("headroom ad-hoc init = %d: %s", rec.Code, rec.Body.String())
	}
	rec = adHocInit(t, srv, versionRel+"/直传丁.bin", 1, cookie1, csrf1)
	if rec.Code != http.StatusConflict {
		t.Fatalf("one-byte-over ad-hoc init = %d, want 409: %s", rec.Code, rec.Body.String())
	}
	if got := srv.space.ReservedOutstanding(); got != 1000 {
		t.Fatalf("outstanding at limit = %d, want 1000 (never more)", got)
	}
}

// Pinned test 1 (disk half): with NO quota set, the disk
// check must also net out the first init's implicit hold — the
// second init is refused by the DISK watermark (507), not by
// quota, once free − held < its size + margin.
func TestRC3AdHocDiskCheckNetsImplicitReservation(t *testing.T) {
	srv, _, _ := newM2Server(t, "space:\n  safety_margin_gb: 0\n")
	cookie := login(t, srv)
	csrf := csrfFor(t, srv, cookie)
	margin := srv.space.SafetyMargin()
	if margin != 0 {
		t.Fatalf("fixture margin = %d, want 0 for this test", margin)
	}
	srv.space.FreeBytes = func() (uint64, error) { return 1200, nil }

	rec := adHocInit(t, srv, versionRel+"/磁盘甲.bin", 800, cookie, csrf)
	if rec.Code != http.StatusOK {
		t.Fatalf("first ad-hoc init = %d: %s", rec.Code, rec.Body.String())
	}
	if got := srv.space.ReservedOutstanding(); got != 800 {
		t.Fatalf("outstanding = %d, want 800", got)
	}
	// free(1200) − held(800) = 400 < 401: disk refusal.
	rec = adHocInit(t, srv, versionRel+"/磁盘乙.bin", 401, cookie, csrf)
	if rec.Code != http.StatusInsufficientStorage {
		t.Fatalf("over-disk ad-hoc init = %d, want 507 (disk, not quota): %s", rec.Code, rec.Body.String())
	}
	// Exactly 400 fits the disk watermark.
	rec = adHocInit(t, srv, versionRel+"/磁盘丙.bin", 400, cookie, csrf)
	if rec.Code != http.StatusOK {
		t.Fatalf("fits-disk ad-hoc init = %d: %s", rec.Code, rec.Body.String())
	}
	if got := srv.space.ReservedOutstanding(); got != 1200 {
		t.Fatalf("outstanding = %d, want 1200", got)
	}
}

// Pinned test 2 (abort half): a session-less init's implicit
// hold is released by the ordinary /api/upload/abort — the bytes
// are immediately reusable, no idle-expiry wait.
func TestRC3AdHocInitAbortReleasesImplicit(t *testing.T) {
	srv, _, _ := newM2Server(t, "")
	cookie := login(t, srv)
	csrf := csrfFor(t, srv, cookie)

	rec := adHocInit(t, srv, versionRel+"/直传中止.bin", 800, cookie, csrf)
	if rec.Code != http.StatusOK {
		t.Fatalf("ad-hoc init = %d: %s", rec.Code, rec.Body.String())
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
		t.Fatalf("outstanding after abort = %d, want 0 (implicit hold released)", got)
	}
	// The released bytes admit a fresh init of the same size.
	rec = adHocInit(t, srv, versionRel+"/直传再来.bin", 800, cookie, csrf)
	if rec.Code != http.StatusOK {
		t.Fatalf("post-abort ad-hoc init = %d: %s", rec.Code, rec.Body.String())
	}
}

// Pinned test 2 (expiry half): when the implicit reservation
// idles out, the cleanup path (ExpireIdle + AbortBySpaceID, as
// the server loop runs it) releases the hold and drops the
// upload session.
func TestRC3AdHocImplicitReservationExpires(t *testing.T) {
	srv, _, _ := newM2Server(t, "")
	cookie := login(t, srv)
	csrf := csrfFor(t, srv, cookie)

	base := time.Now()
	srv.space.Now = func() time.Time { return base }
	rec := adHocInit(t, srv, versionRel+"/直传过期.bin", 800, cookie, csrf)
	if rec.Code != http.StatusOK {
		t.Fatalf("ad-hoc init = %d: %s", rec.Code, rec.Body.String())
	}
	uploadID := decodeJSON(t, rec)["upload_id"].(string)
	if got := srv.space.ReservedOutstanding(); got != 800 {
		t.Fatalf("outstanding before expiry = %d, want 800", got)
	}

	srv.space.Now = func() time.Time { return base.Add(11 * time.Minute) }
	expired := srv.space.ExpireIdle()
	if len(expired) != 1 {
		t.Fatalf("expired reservations = %v, want exactly the implicit one", expired)
	}
	for id := range expired {
		srv.uploads.AbortBySpaceID(id)
	}
	if got := srv.space.ReservedOutstanding(); got != 0 {
		t.Fatalf("outstanding after expiry = %d, want 0", got)
	}
	rec = post(t, srv, "/api/upload/status",
		fmt.Sprintf(`{"upload_id":%q}`, uploadID), cookie, csrf)
	if rec.Code != http.StatusNotFound {
		t.Fatalf("status of expired upload = %d, want 404", rec.Code)
	}
}

// Confirmation 3 + 2: a batch ends with ZERO residual hold in
// every settle shape — a file landing SMALLER than declared
// converts at actual and frees the difference; a file removed
// before it ever started is released per file via
// /api/space/reserve/drop (confirmation 2's endpoint; another
// user's drop is refused); an aborted file drops out of a
// multi-file session without disturbing its sibling; the
// session closes the moment its last file settles.
func TestRC3BatchEndLeavesNoResidual(t *testing.T) {
	srv, _, _ := newM2Server(t, "")
	cookie := login(t, srv)
	csrf := csrfFor(t, srv, cookie)
	cookie2, csrf2 := addSecondUploader(t, srv)
	used0 := srv.space.Used()

	// Session 1: A declared 1000 but lands 600; B declared 500,
	// never starts, removed per file.
	tA, tB := versionRel+"/结清甲.bin", versionRel+"/结清乙.bin"
	rec := post(t, srv, "/api/space/reserve",
		fmt.Sprintf(`{"files":[{"target":%q,"size":1000},{"target":%q,"size":500}]}`, tA, tB), cookie, csrf)
	if rec.Code != http.StatusOK {
		t.Fatalf("reserve = %d: %s", rec.Code, rec.Body.String())
	}
	sid1 := decodeJSON(t, rec)["session_id"].(string)

	content := bytes.Repeat([]byte("s"), 600)
	sha := fmt.Sprintf("%x", sha256.Sum256(content))
	rec = post(t, srv, "/api/upload/init",
		fmt.Sprintf(`{"target":%q,"size":600,"sha256":%q,"space_session":%q}`, tA, sha, sid1), cookie, csrf)
	if rec.Code != http.StatusOK {
		t.Fatalf("init A = %d: %s", rec.Code, rec.Body.String())
	}
	meta := decodeJSON(t, rec)
	rec = authedReq(t, srv, fmt.Sprintf("/api/upload/chunk?id=%s&index=0", meta["upload_id"]),
		bytes.NewReader(content), cookie, writeHeaders(cookie, csrf))
	if rec.Code != http.StatusOK {
		t.Fatalf("chunk A = %d: %s", rec.Code, rec.Body.String())
	}
	rec = post(t, srv, "/api/upload/complete",
		fmt.Sprintf(`{"upload_id":%q}`, meta["upload_id"]), cookie, csrf)
	if rec.Code != http.StatusOK {
		t.Fatalf("complete A = %d: %s", rec.Code, rec.Body.String())
	}
	if got := srv.space.ReservedOutstanding(); got != 500 {
		t.Fatalf("outstanding after smaller landing = %d, want 500 (only B held; A's 400 difference freed)", got)
	}
	if got := srv.space.Used(); got != used0+600 {
		t.Fatalf("used after landing = %d, want %d (actual size)", got, used0+600)
	}

	// Another user cannot drop B out of this session.
	rec = post(t, srv, "/api/space/reserve/drop",
		fmt.Sprintf(`{"session_id":%q,"target":%q}`, sid1, tB), cookie2, csrf2)
	if rec.Code != http.StatusForbidden {
		t.Fatalf("foreign drop = %d, want 403: %s", rec.Code, rec.Body.String())
	}
	if got := srv.space.ReservedOutstanding(); got != 500 {
		t.Fatalf("outstanding after foreign drop = %d, want 500 (unchanged)", got)
	}
	// The owner drops B: session settles to zero and closes.
	rec = post(t, srv, "/api/space/reserve/drop",
		fmt.Sprintf(`{"session_id":%q,"target":%q}`, sid1, tB), cookie, csrf)
	if rec.Code != http.StatusOK {
		t.Fatalf("owner drop = %d: %s", rec.Code, rec.Body.String())
	}
	if got := srv.space.ReservedOutstanding(); got != 0 {
		t.Fatalf("outstanding after drop = %d, want 0", got)
	}
	if _, ok := srv.space.Get(sid1); ok {
		t.Fatal("session 1 still open after every file settled")
	}

	// Session 2: C aborted mid-session; D untouched until dropped.
	tC, tD := versionRel+"/结清丙.bin", versionRel+"/结清丁.bin"
	rec = post(t, srv, "/api/space/reserve",
		fmt.Sprintf(`{"files":[{"target":%q,"size":300},{"target":%q,"size":200}]}`, tC, tD), cookie, csrf)
	if rec.Code != http.StatusOK {
		t.Fatalf("reserve 2 = %d: %s", rec.Code, rec.Body.String())
	}
	sid2 := decodeJSON(t, rec)["session_id"].(string)
	sha = fmt.Sprintf("%x", sha256.Sum256(bytes.Repeat([]byte("t"), 300)))
	rec = post(t, srv, "/api/upload/init",
		fmt.Sprintf(`{"target":%q,"size":300,"sha256":%q,"space_session":%q}`, tC, sha, sid2), cookie, csrf)
	if rec.Code != http.StatusOK {
		t.Fatalf("init C = %d: %s", rec.Code, rec.Body.String())
	}
	upC := decodeJSON(t, rec)["upload_id"].(string)
	rec = post(t, srv, "/api/upload/abort",
		fmt.Sprintf(`{"upload_id":%q}`, upC), cookie, csrf)
	if rec.Code != http.StatusOK {
		t.Fatalf("abort C = %d: %s", rec.Code, rec.Body.String())
	}
	if got := srv.space.ReservedOutstanding(); got != 200 {
		t.Fatalf("outstanding after aborting C = %d, want 200 (only D)", got)
	}
	rec = post(t, srv, "/api/space/reserve/drop",
		fmt.Sprintf(`{"session_id":%q,"target":%q}`, sid2, tD), cookie, csrf)
	if rec.Code != http.StatusOK {
		t.Fatalf("drop D = %d: %s", rec.Code, rec.Body.String())
	}
	if got := srv.space.ReservedOutstanding(); got != 0 {
		t.Fatalf("final outstanding = %d, want 0 — batch leaves no residual hold", got)
	}
	if _, ok := srv.space.Get(sid2); ok {
		t.Fatal("session 2 still open after every file settled")
	}
}

// Confirmation 1 (server half): renewal is by ANY progress in
// the session. File A keeps transferring chunks; file B never
// moves a byte — B's declaration must survive past the idle
// deadline measured from the session's opening, because A's
// chunk activity re-stamps the whole reservation. Only once ALL
// activity stops for the full idle window does the session
// expire.
func TestRC3ChunkActivityRenewsWholeReservation(t *testing.T) {
	srv, _, _ := newM2Server(t, "")
	cookie := login(t, srv)
	csrf := csrfFor(t, srv, cookie)

	base := time.Now()
	cur := base
	srv.space.Now = func() time.Time { return cur }

	tA, tB := versionRel+"/续期甲.bin", versionRel+"/续期乙.bin"
	rec := post(t, srv, "/api/space/reserve",
		fmt.Sprintf(`{"files":[{"target":%q,"size":%d},{"target":%q,"size":300}]}`, tA, 1536*1024, tB), cookie, csrf)
	if rec.Code != http.StatusOK {
		t.Fatalf("reserve = %d: %s", rec.Code, rec.Body.String())
	}
	sid := decodeJSON(t, rec)["session_id"].(string)

	content := bytes.Repeat([]byte("r"), 1536*1024)
	sha := fmt.Sprintf("%x", sha256.Sum256(content))
	rec = post(t, srv, "/api/upload/init",
		fmt.Sprintf(`{"target":%q,"size":%d,"sha256":%q,"space_session":%q}`, tA, len(content), sha, sid), cookie, csrf)
	if rec.Code != http.StatusOK {
		t.Fatalf("init A = %d: %s", rec.Code, rec.Body.String())
	}
	upA := decodeJSON(t, rec)["upload_id"].(string)
	chunk := func(i int, data []byte) {
		t.Helper()
		rec := authedReq(t, srv, fmt.Sprintf("/api/upload/chunk?id=%s&index=%d", upA, i),
			bytes.NewReader(data), cookie, writeHeaders(cookie, csrf))
		if rec.Code != http.StatusOK {
			t.Fatalf("chunk %d = %d: %s", i, rec.Code, rec.Body.String())
		}
	}
	chunk(0, content[:1024*1024]) // at base
	cur = base.Add(9 * time.Minute)
	chunk(1, content[1024*1024:]) // at base+9m: re-stamps the session

	cur = base.Add(18 * time.Minute) // 9m since last activity
	if out := srv.space.ExpireIdle(); len(out) != 0 {
		t.Fatalf("session expired at 9m idle despite chunk activity: %v", out)
	}
	if got := srv.space.ReservedOutstanding(); got != 1536*1024+300 {
		t.Fatalf("outstanding = %d, want both declarations still held (B renewed by A's progress)", got)
	}
	cur = base.Add(20 * time.Minute) // 11m since last activity
	out := srv.space.ExpireIdle()
	if len(out[sid]) != 2 {
		t.Fatalf("expired = %v, want the session with both un-landed targets", out)
	}
	if got := srv.space.ReservedOutstanding(); got != 0 {
		t.Fatalf("outstanding after expiry = %d, want 0", got)
	}
}

// Confirmation 1 (touch endpoint): the hashing keep-alive's
// server half — owner can stamp, stranger cannot, unknown
// session is 404.
func TestRC3ReserveTouchEndpoint(t *testing.T) {
	srv, _, _ := newM2Server(t, "")
	cookie := login(t, srv)
	csrf := csrfFor(t, srv, cookie)
	cookie2, csrf2 := addSecondUploader(t, srv)

	rec := post(t, srv, "/api/space/reserve",
		fmt.Sprintf(`{"files":[{"target":%q,"size":100}]}`, versionRel+"/续期戳.bin"), cookie, csrf)
	if rec.Code != http.StatusOK {
		t.Fatalf("reserve = %d: %s", rec.Code, rec.Body.String())
	}
	sid := decodeJSON(t, rec)["session_id"].(string)

	rec = post(t, srv, "/api/space/reserve/touch",
		fmt.Sprintf(`{"session_id":%q}`, sid), cookie2, csrf2)
	if rec.Code != http.StatusForbidden {
		t.Fatalf("foreign touch = %d, want 403: %s", rec.Code, rec.Body.String())
	}
	rec = post(t, srv, "/api/space/reserve/touch",
		`{"session_id":"000000000000000000000000"}`, cookie, csrf)
	if rec.Code != http.StatusNotFound {
		t.Fatalf("unknown touch = %d, want 404: %s", rec.Code, rec.Body.String())
	}
	rec = post(t, srv, "/api/space/reserve/touch",
		fmt.Sprintf(`{"session_id":%q}`, sid), cookie, csrf)
	if rec.Code != http.StatusOK {
		t.Fatalf("owner touch = %d: %s", rec.Code, rec.Body.String())
	}
}

// TestRC3AdHocResumeReusesImplicitReservation pins the §4.2
// interaction the first rc3 cut broke (it failed
// TestUploadResumeAcrossInitHTTP): a session-less init retried
// with the same body — lost response, page refresh — must
// resume the SAME upload session and hold its bytes ONCE.
// Reserving first with a fresh implicit id both double-held the
// bytes and prevented the resume match (Init keys on the
// reservation id), restarting the upload from zero.
func TestRC3AdHocResumeReusesImplicitReservation(t *testing.T) {
	srv, _, _ := newM2Server(t, "")
	cookie := login(t, srv)
	csrf := csrfFor(t, srv, cookie)

	target := versionRel + "/直传续传.bin"
	rec := adHocInit(t, srv, target, 800, cookie, csrf)
	if rec.Code != http.StatusOK {
		t.Fatalf("ad-hoc init = %d: %s", rec.Code, rec.Body.String())
	}
	id1 := decodeJSON(t, rec)["upload_id"].(string)
	if got := srv.space.ReservedOutstanding(); got != 800 {
		t.Fatalf("outstanding after first init = %d, want 800", got)
	}
	rec = adHocInit(t, srv, target, 800, cookie, csrf)
	if rec.Code != http.StatusOK {
		t.Fatalf("ad-hoc re-init = %d: %s", rec.Code, rec.Body.String())
	}
	if id2 := decodeJSON(t, rec)["upload_id"].(string); id2 != id1 {
		t.Fatalf("re-init upload_id = %s, want the resumed %s", id2, id1)
	}
	if got := srv.space.ReservedOutstanding(); got != 800 {
		t.Fatalf("outstanding after resume = %d, want 800 (held once, not twice)", got)
	}
	rec = post(t, srv, "/api/upload/abort",
		fmt.Sprintf(`{"upload_id":%q}`, id1), cookie, csrf)
	if rec.Code != http.StatusOK {
		t.Fatalf("abort = %d: %s", rec.Code, rec.Body.String())
	}
	if got := srv.space.ReservedOutstanding(); got != 0 {
		t.Fatalf("outstanding after abort = %d, want 0", got)
	}
}
