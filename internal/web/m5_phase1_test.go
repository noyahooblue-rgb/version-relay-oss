package web

// M5 phase 1: R4 replacement accounting
// (six named tests), the §6 stop endpoint's permission enforcement,
// the password-change token rotation, and the space status
// surface (low-space / probe-failure / retention days).

import (
	"bytes"
	"crypto/sha256"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"version-relay/internal/config"
	"version-relay/internal/users"
)

// driveUpload runs one full init → chunk → complete cycle and
// returns the complete call's status code and decoded body.
func driveUpload(t *testing.T, srv *Server, cookie *http.Cookie, csrf, target string, content []byte, overwrite bool) (int, map[string]any) {
	t.Helper()
	sha := fmt.Sprintf("%x", sha256.Sum256(content))
	rec := authedReq(t, srv, "/api/upload/init", strings.NewReader(
		fmt.Sprintf(`{"target":%q,"size":%d,"sha256":%q}`, target, len(content), sha)),
		cookie, writeHeaders(cookie, csrf))
	if rec.Code != http.StatusOK {
		t.Fatalf("init %s = %d: %s", target, rec.Code, rec.Body.String())
	}
	id := decodeJSON(t, rec)["upload_id"].(string)
	rec = authedReq(t, srv, fmt.Sprintf("/api/upload/chunk?id=%s&index=0", id),
		bytes.NewReader(content), cookie, writeHeaders(cookie, csrf))
	if rec.Code != http.StatusOK {
		t.Fatalf("chunk %s = %d: %s", target, rec.Code, rec.Body.String())
	}
	rec = authedReq(t, srv, "/api/upload/complete", strings.NewReader(
		fmt.Sprintf(`{"upload_id":%q,"overwrite":%v}`, id, overwrite)),
		cookie, writeHeaders(cookie, csrf))
	if rec.Code != http.StatusOK {
		return rec.Code, nil
	}
	return rec.Code, decodeJSON(t, rec)
}

func writeDiskFile(t *testing.T, root, rel, content string) {
	t.Helper()
	abs := filepath.Join(root, filepath.FromSlash(rel))
	if err := os.MkdirAll(filepath.Dir(abs), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(abs, []byte(content), 0o644); err != nil {
		t.Fatal(err)
	}
}

func readDiskFile(t *testing.T, root, rel string) string {
	t.Helper()
	data, err := os.ReadFile(filepath.Join(root, filepath.FromSlash(rel)))
	if err != nil {
		t.Fatal(err)
	}
	return string(data)
}

func spaceUsed(t *testing.T, srv *Server, cookie *http.Cookie, csrf string) int64 {
	t.Helper()
	rec := authedReq(t, srv, "/api/space/status", strings.NewReader(`{}`), cookie, writeHeaders(cookie, csrf))
	if rec.Code != http.StatusOK {
		t.Fatalf("space status = %d: %s", rec.Code, rec.Body.String())
	}
	return int64(decodeJSON(t, rec)["used"].(float64))
}

// ---------- R4 test 1: batch-confirmed replacement ----------

func TestM5R4BatchConfirmReplace(t *testing.T) {
	srv, root, _ := newM2Server(t, "")
	cookie := login(t, srv)
	csrf := csrfFor(t, srv, cookie)
	writeDiskFile(t, root, versionRel+"/a.txt", "old-a")
	writeDiskFile(t, root, versionRel+"/b.txt", "old-b")

	// The queue precheck lists both as replaceable (the batch the
	// drawer shows behind ONE confirm checkbox).
	rec := authedReq(t, srv, "/api/upload/precheck", strings.NewReader(
		fmt.Sprintf(`{"targets":[%q,%q]}`, versionRel+"/a.txt", versionRel+"/b.txt")),
		cookie, writeHeaders(cookie, csrf))
	if rec.Code != http.StatusOK {
		t.Fatalf("precheck = %d: %s", rec.Code, rec.Body.String())
	}
	items := decodeJSON(t, rec)["items"].([]any)
	if len(items) != 2 {
		t.Fatalf("precheck items = %v", items)
	}
	for _, it := range items {
		m := it.(map[string]any)
		if m["state"] != "replaceable" || m["exists"] != true {
			t.Fatalf("precheck item = %v, want state=replaceable exists=true", m)
		}
	}
	// One batch confirmation → both complete with overwrite=true.
	for _, name := range []string{"a.txt", "b.txt"} {
		code, resp := driveUpload(t, srv, cookie, csrf, versionRel+"/"+name,
			[]byte("new-"+strings.TrimSuffix(name, ".txt")), true)
		if code != http.StatusOK || resp["replaced"] != true || resp["trash_session"] == "" {
			t.Fatalf("replace %s = %d %v", name, code, resp)
		}
	}
	if got := readDiskFile(t, root, versionRel+"/a.txt"); got != "new-a" {
		t.Fatalf("a.txt = %q, want the new content", got)
	}
	if got := readDiskFile(t, root, versionRel+"/b.txt"); got != "new-b" {
		t.Fatalf("b.txt = %q, want the new content", got)
	}
}

// ---------- R4 test 2: unconfirmed files are skipped ----------

func TestM5R4UnconfirmedSkipped(t *testing.T) {
	srv, root, _ := newM2Server(t, "")
	cookie := login(t, srv)
	csrf := csrfFor(t, srv, cookie)
	writeDiskFile(t, root, versionRel+"/keep.txt", "original-content")

	// No confirmation (overwrite=false): the complete is refused
	// with the target-exists conflict and the old file is intact —
	// the drawer marks such items 「已存在，未替换」 and skips them
	// while the rest of the queue proceeds.
	code, _ := driveUpload(t, srv, cookie, csrf, versionRel+"/keep.txt", []byte("intruder"), false)
	if code != http.StatusConflict {
		t.Fatalf("unconfirmed complete = %d, want 409", code)
	}
	if got := readDiskFile(t, root, versionRel+"/keep.txt"); got != "original-content" {
		t.Fatalf("keep.txt = %q, the unconfirmed file was replaced", got)
	}
	// The rest of the queue proceeds normally.
	code, _ = driveUpload(t, srv, cookie, csrf, versionRel+"/fresh.txt", []byte("fresh"), false)
	if code != http.StatusOK {
		t.Fatalf("unrelated upload = %d, want 200", code)
	}
}

// ---------- R4 test 3: the replaced old file is restorable ----------

func TestM5R4OldFileRestorableFromTrash(t *testing.T) {
	srv, root, _ := newM2Server(t, "")
	promoteTestAdmin(t, srv) // P1c-3a: delete/restore entries are admin-only
	// The replacer's display name deliberately DIFFERS from the
	// login (backend walkthrough suggestion 4): with name ==
	// login, the note/deleted_by assertions below could not tell
	// WHICH identity the trash surface took — they must prove
	// the frozen DISPLAY name (§13.9), not the login.
	const replacerDisp = "替换人王晓明"
	if err := srv.Users().SetDisplayName(m2User, replacerDisp); err != nil {
		t.Fatal(err)
	}
	cookie := login(t, srv)
	csrf := csrfFor(t, srv, cookie)
	target := versionRel + "/doc.txt"
	writeDiskFile(t, root, target, "version-one")

	code, resp := driveUpload(t, srv, cookie, csrf, target, []byte("version-two"), true)
	if code != http.StatusOK {
		t.Fatalf("replace = %d", code)
	}
	sess, _ := resp["trash_session"].(string)
	if sess == "" {
		t.Fatalf("complete response lacks trash_session: %v", resp)
	}
	// The trash list carries the entry with the 「由 <姓名> 替换」
	// note — the DISPLAY name, not the login (see fixture note).
	rec := authedReq(t, srv, "/api/trash/list", strings.NewReader(`{}`), cookie, writeHeaders(cookie, csrf))
	items := decodeJSON(t, rec)["items"].([]any)
	var found map[string]any
	for _, it := range items {
		m := it.(map[string]any)
		if m["session"] == sess {
			found = m
		}
	}
	if found == nil {
		t.Fatalf("trash list lacks the replacement session %s: %v", sess, items)
	}
	if found["note"] != "由 "+replacerDisp+" 替换" {
		t.Fatalf("trash note = %v, want 「由 %s 替换」", found["note"], replacerDisp)
	}
	// §13.9 N-08 (0.8.2 defect fix): the replacer is also the
	// trash item's deleter — deleted_by carries the same display
	// name (and the fixture name differs from the login, so a
	// login-valued implementation fails here).
	if found["deleted_by"] != replacerDisp {
		t.Fatalf("trash deleted_by = %v, want %q (the replacer's display name)", found["deleted_by"], replacerDisp)
	}
	if found["rel"] != target {
		t.Fatalf("trash rel = %v, want %v", found["rel"], target)
	}
	// Free the destination (delete the new file), then restore:
	// the OLD content comes back.
	rec = authedReq(t, srv, "/api/fs/delete", strings.NewReader(
		fmt.Sprintf(`{"path":%q}`, target)), cookie, writeHeaders(cookie, csrf))
	if rec.Code != http.StatusOK {
		t.Fatalf("fs delete = %d: %s", rec.Code, rec.Body.String())
	}
	rec = authedReq(t, srv, "/api/trash/restore", strings.NewReader(
		fmt.Sprintf(`{"session":%q}`, sess)), cookie, writeHeaders(cookie, csrf))
	if rec.Code != http.StatusOK {
		t.Fatalf("restore = %d: %s", rec.Code, rec.Body.String())
	}
	if got := readDiskFile(t, root, target); got != "version-one" {
		t.Fatalf("restored content = %q, want the replaced old file", got)
	}
}

// ---------- R4 test 4: a sealed layer refuses replacement ----------

func TestM5R4SealedLayerReplaceRefused(t *testing.T) {
	srv, root, _ := newM2Server(t, "")
	cookie := login(t, srv)
	csrf := csrfFor(t, srv, cookie)
	target := versionRel + "/frozen.txt"
	writeDiskFile(t, root, target, "before-seal")

	// Open the session and deliver the chunk BEFORE sealing; the
	// complete (even with overwrite=true) must refuse afterwards.
	sha := fmt.Sprintf("%x", sha256.Sum256([]byte("after-seal")))
	rec := authedReq(t, srv, "/api/upload/init", strings.NewReader(
		fmt.Sprintf(`{"target":%q,"size":%d,"sha256":%q}`, target, len("after-seal"), sha)),
		cookie, writeHeaders(cookie, csrf))
	id := decodeJSON(t, rec)["upload_id"].(string)
	rec = authedReq(t, srv, fmt.Sprintf("/api/upload/chunk?id=%s&index=0", id),
		strings.NewReader("after-seal"), cookie, writeHeaders(cookie, csrf))
	if rec.Code != http.StatusOK {
		t.Fatalf("chunk = %d: %s", rec.Code, rec.Body.String())
	}
	sealLayerViaHTTP(t, srv, cookie, csrf, layerRelOf)
	rec = authedReq(t, srv, "/api/upload/complete", strings.NewReader(
		fmt.Sprintf(`{"upload_id":%q,"overwrite":true}`, id)), cookie, writeHeaders(cookie, csrf))
	if rec.Code != http.StatusForbidden {
		t.Fatalf("replace inside a sealed layer = %d, want 403: %s", rec.Code, rec.Body.String())
	}
	if got := readDiskFile(t, root, target); got != "before-seal" {
		t.Fatalf("frozen.txt = %q, the sealed file changed", got)
	}
}

// ---------- R4 test 5: concurrent same-name — the latecomer is refused ----------

func TestM5R4ConcurrentSameNameLoserRefused(t *testing.T) {
	srv, root, _ := newM2Server(t, "")
	cookie := login(t, srv)
	csrf := csrfFor(t, srv, cookie)
	target := versionRel + "/race.txt"

	openAndFill := func(content string) string {
		sha := fmt.Sprintf("%x", sha256.Sum256([]byte(content)))
		rec := authedReq(t, srv, "/api/upload/init", strings.NewReader(
			fmt.Sprintf(`{"target":%q,"size":%d,"sha256":%q}`, target, len(content), sha)),
			cookie, writeHeaders(cookie, csrf))
		if rec.Code != http.StatusOK {
			t.Fatalf("init = %d: %s", rec.Code, rec.Body.String())
		}
		id := decodeJSON(t, rec)["upload_id"].(string)
		rec = authedReq(t, srv, fmt.Sprintf("/api/upload/chunk?id=%s&index=0", id),
			strings.NewReader(content), cookie, writeHeaders(cookie, csrf))
		if rec.Code != http.StatusOK {
			t.Fatalf("chunk = %d: %s", rec.Code, rec.Body.String())
		}
		return id
	}
	// Both sessions open while the target does NOT exist
	// (ExistedAtInit=false for both): this is a race, not an
	// overwrite confirmation. The shipped semantics (M3 R4,
	// confirmed unchanged): the latecomer's
	// ordinary complete is refused 409 AND the web layer destroys
	// its session + reservation on the spot, so it can never come
	// back with overwrite=true and win after all.
	winner := openAndFill("winner-content")
	loser := openAndFill("loser-content")
	rec := authedReq(t, srv, "/api/upload/complete", strings.NewReader(
		fmt.Sprintf(`{"upload_id":%q,"overwrite":false}`, winner)), cookie, writeHeaders(cookie, csrf))
	if rec.Code != http.StatusOK {
		t.Fatalf("winner complete = %d: %s", rec.Code, rec.Body.String())
	}
	rec = authedReq(t, srv, "/api/upload/complete", strings.NewReader(
		fmt.Sprintf(`{"upload_id":%q,"overwrite":false}`, loser)), cookie, writeHeaders(cookie, csrf))
	if rec.Code != http.StatusConflict {
		t.Fatalf("loser complete = %d, want 409 (concurrent same-name refused): %s",
			rec.Code, rec.Body.String())
	}
	rec = authedReq(t, srv, "/api/upload/complete", strings.NewReader(
		fmt.Sprintf(`{"upload_id":%q,"overwrite":true}`, loser)), cookie, writeHeaders(cookie, csrf))
	if rec.Code == http.StatusOK {
		t.Fatalf("loser retry with overwrite=true = 200 — its session should have been destroyed by the race refusal")
	}
	if got := readDiskFile(t, root, target); got != "winner-content" {
		t.Fatalf("race.txt = %q, the loser's bytes landed", got)
	}
}

// ---------- R4 test 6: usage settles new-minus-old ----------

func TestM5R4UsageSettlesNewMinusOld(t *testing.T) {
	srv, _, _ := newM2Server(t, "")
	cookie := login(t, srv)
	csrf := csrfFor(t, srv, cookie)
	target := versionRel + "/sized.bin"

	base := spaceUsed(t, srv, cookie, csrf)
	code, _ := driveUpload(t, srv, cookie, csrf, target, []byte(strings.Repeat("a", 100)), false)
	if code != http.StatusOK {
		t.Fatalf("first upload = %d", code)
	}
	if got := spaceUsed(t, srv, cookie, csrf); got != base+100 {
		t.Fatalf("used after first upload = %d, want %d", got, base+100)
	}
	// Replace 100 bytes with 30: usage must settle at base+30 —
	// the old file sits in the trash, which does not count.
	code, resp := driveUpload(t, srv, cookie, csrf, target, []byte(strings.Repeat("b", 30)), true)
	if code != http.StatusOK || resp["replaced"] != true {
		t.Fatalf("replace = %d %v", code, resp)
	}
	if got := spaceUsed(t, srv, cookie, csrf); got != base+30 {
		t.Fatalf("used after replace = %d, want %d (new counts, trashed old does not)", got, base+30)
	}
}

// ---------- stop endpoint: permission enforcement ----------

func TestM5StopEndpointPermission(t *testing.T) {
	srv, _, _ := newM4Server(t) // stub CLI wired; m2User is sysadmin here
	cookie := login(t, srv)
	csrf := csrfFor(t, srv, cookie)

	// Unknown task: the permission gate refuses (403) — the
	// endpoint never reaches StopTask for a task the caller may
	// not stop or that does not exist.
	rec := authedReq(t, srv, "/api/jfrog/stop", strings.NewReader(`{"task_id":"no-such-task"}`),
		cookie, writeHeaders(cookie, csrf))
	if rec.Code != http.StatusForbidden {
		t.Fatalf("stop unknown task as admin = %d, want 403: %s", rec.Code, rec.Body.String())
	}
	// Unauthenticated: 401.
	rec = doReq(t, srv, http.MethodPost, "/api/jfrog/stop", strings.NewReader(`{"task_id":"x"}`),
		map[string]string{"Origin": "http://example.com"})
	if rec.Code != http.StatusUnauthorized {
		t.Fatalf("unauthenticated stop = %d, want 401", rec.Code)
	}
}

// loginAs is login() with explicit credentials.
func loginAs(t *testing.T, srv *Server, user, pass string) *http.Cookie {
	t.Helper()
	form := url.Values{"username": {user}, "password": {pass}, "next": {"/browse/"}}
	rec := doReq(t, srv, http.MethodPost, "/login", strings.NewReader(form.Encode()), map[string]string{
		"Content-Type": "application/x-www-form-urlencoded",
		"Origin":       "http://example.com",
	})
	if rec.Code != http.StatusFound {
		t.Fatalf("login %s = %d: %s", user, rec.Code, rec.Body.String())
	}
	for _, c := range rec.Result().Cookies() {
		if c.Name == sessionCookie && c.Value != "" {
			return c
		}
	}
	t.Fatalf("login %s carried no session cookie", user)
	return nil
}

// --- per-source-IP request variants (bob logs in from .2) ---

func loginAsIP(t *testing.T, srv *Server, user, pass, ip string) *http.Cookie {
	t.Helper()
	form := url.Values{"username": {user}, "password": {pass}, "next": {"/browse/"}}
	req := httptest.NewRequest(http.MethodPost, "/login", strings.NewReader(form.Encode()))
	req.RemoteAddr = ip + ":1234"
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	req.Header.Set("Origin", "http://example.com")
	rec := httptest.NewRecorder()
	srv.Handler().ServeHTTP(rec, req)
	if rec.Code != http.StatusFound {
		t.Fatalf("login %s from %s = %d: %s", user, ip, rec.Code, rec.Body.String())
	}
	for _, c := range rec.Result().Cookies() {
		if c.Name == sessionCookie && c.Value != "" {
			return c
		}
	}
	t.Fatalf("login %s carried no session cookie", user)
	return nil
}

func authedReqIP(t *testing.T, srv *Server, target string, body io.Reader, cookie *http.Cookie, csrf, ip string) *httptest.ResponseRecorder {
	t.Helper()
	req := httptest.NewRequest(http.MethodPost, target, body)
	req.RemoteAddr = ip + ":1234"
	req.AddCookie(cookie)
	for k, v := range writeHeaders(cookie, csrf) {
		req.Header.Set(k, v)
	}
	rec := httptest.NewRecorder()
	srv.Handler().ServeHTTP(rec, req)
	return rec
}

func csrfForIP(t *testing.T, srv *Server, cookie *http.Cookie, ip string) string {
	t.Helper()
	req := httptest.NewRequest(http.MethodGet, "/browse/", nil)
	req.RemoteAddr = ip + ":1234"
	req.AddCookie(cookie)
	rec := httptest.NewRecorder()
	srv.Handler().ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("browse status = %d", rec.Code)
	}
	m := csrfRe.FindStringSubmatch(rec.Body.String())
	if m == nil {
		t.Fatalf("browse page has no CSRF token for the %s session", ip)
	}
	return m[1]
}

// newM5StopServer is a stub-CLI fixture with TWO version-manager
// accounts (alice1 the initiator, bob1 the bystander; neither is a
// sysadmin) and a layer holding two version folders with several
// files each, so an upload task runs long enough to stop.
func newM5StopServer(t *testing.T) (*Server, string, string) {
	t.Helper()
	t.Setenv("JFROG_STUB_STATE", filepath.Join(t.TempDir(), "stub-state.json"))
	root := t.TempDir()
	dataDir := t.TempDir()
	files := map[string]string{
		layerRelOf + "/V1.0.0-demo/a.txt": "a\n",
		layerRelOf + "/V1.0.0-demo/b.txt": "b\n",
		layerRelOf + "/V1.0.0-demo/c.txt": "c\n",
		layerRelOf + "/V2.0.0-demo/d.txt": "d\n",
		layerRelOf + "/V2.0.0-demo/e.txt": "e\n",
	}
	for rel, content := range files {
		writeDiskFile(t, root, rel, content)
	}
	cfgYAML := fmt.Sprintf(`
server:
  listen: ":0"
storage:
  root: %q
  data_dir: %q
download:
  max_streams: 2
upload:
  chunk_size_mb: 1
jfrog:
  cli_path: %q
  repo_name: "vr-test-repo"
`, root, dataDir, buildJFrogStub(t))
	cfgPath := filepath.Join(t.TempDir(), "version-relay.yaml")
	if err := os.WriteFile(cfgPath, []byte(cfgYAML), 0o644); err != nil {
		t.Fatal(err)
	}
	cfg, err := config.Load(cfgPath, true)
	if err != nil {
		t.Fatal(err)
	}
	srv, err := New(cfg, "test-m5-stop")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(srv.Close)
	// §13 IP uniqueness: one single IP belongs to ONE person —
	// alice and bob bind different source IPs, and bob's requests
	// are issued with his RemoteAddr (see the *IP helpers).
	binds := map[string]struct{ pass, ip string }{
		"alice1": {"alice-password-42", "192.0.2.1"},
		"bob1":   {"bob-password-42", "192.0.2.2"},
	}
	for user, b := range binds {
		if err := srv.Users().Add(user, b.pass, cfg.Login.PasswordMinLength); err != nil {
			t.Fatal(err)
		}
		if _, err := srv.Users().SetAllowedIPs(user, []users.IPBinding{{Value: b.ip}}); err != nil {
			t.Fatal(err)
		}
	}
	if chk := srv.JFrog().SelfCheck(); !chk.Available {
		t.Fatalf("jfrog self-check should be available with the stub: %+v", chk)
	}
	return srv, root, dataDir
}

// pollTaskStopped polls /api/jfrog/status until the task reaches
// the stopped state (pollJFrogTask's terminal set predates it).
func pollTaskStopped(t *testing.T, srv *Server, cookie *http.Cookie, csrf, id string) map[string]any {
	t.Helper()
	for i := 0; i < 600; i++ {
		rec := authedReq(t, srv, "/api/jfrog/status", strings.NewReader(
			fmt.Sprintf(`{"task_id":%q}`, id)), cookie, writeHeaders(cookie, csrf))
		if rec.Code != http.StatusOK {
			t.Fatalf("jfrog status = %d: %s", rec.Code, rec.Body.String())
		}
		m := decodeJSON(t, rec)
		if m["state"] == "stopped" {
			return m
		}
		if s, _ := m["state"].(string); s == "done" || s == "failed" || s == "partial" || s == "interrupted" {
			t.Fatalf("task settled as %q instead of stopped: %v", s, m["message"])
		}
		time.Sleep(25 * time.Millisecond)
	}
	t.Fatal("task did not reach the stopped state in time")
	return nil
}

func TestPM11M5StopEndpointNonInitiatorRefused(t *testing.T) {
	srv, _, _ := newM5StopServer(t) // fixture root/dataDir unused here
	aliceCk := loginAs(t, srv, "alice1", "alice-password-42")
	aliceCsrf := csrfFor(t, srv, aliceCk)
	sealLayerViaHTTP(t, srv, aliceCk, aliceCsrf, layerRelOf)

	t.Setenv("JFROG_STUB_UPLOAD_DELAY_MS", "900")
	rec := authedReq(t, srv, "/api/jfrog/upload", strings.NewReader(
		fmt.Sprintf(`{"path":%q,"plan_digest":%q}`, layerRelOf, jfrogDigest(t, srv, layerRelOf))), aliceCk, writeHeaders(aliceCk, aliceCsrf))
	if rec.Code != http.StatusAccepted {
		t.Fatalf("start = %d: %s", rec.Code, rec.Body.String())
	}
	taskID := decodeJSON(t, rec)["task_id"].(string)

	// Bob: logged in (from his own bound IP), not the initiator,
	// not a sysadmin → 403.
	bobCk := loginAsIP(t, srv, "bob1", "bob-password-42", "192.0.2.2")
	bobCsrf := csrfForIP(t, srv, bobCk, "192.0.2.2")
	rec = authedReqIP(t, srv, "/api/jfrog/stop", strings.NewReader(
		fmt.Sprintf(`{"task_id":%q}`, taskID)), bobCk, bobCsrf, "192.0.2.2")
	if rec.Code != http.StatusForbidden {
		t.Fatalf("non-initiator stop = %d, want 403: %s", rec.Code, rec.Body.String())
	}
	// Alice (the initiator) stops her own task → 200, and the
	// task settles in the stopped state with her identity frozen.
	rec = authedReq(t, srv, "/api/jfrog/stop", strings.NewReader(
		fmt.Sprintf(`{"task_id":%q}`, taskID)), aliceCk, writeHeaders(aliceCk, aliceCsrf))
	if rec.Code != http.StatusOK {
		t.Fatalf("initiator stop = %d: %s", rec.Code, rec.Body.String())
	}
	final := pollTaskStopped(t, srv, aliceCk, aliceCsrf, taskID)
	if final["state"] != "stopped" {
		t.Fatalf("task state = %v, want stopped (%v)", final["state"], final["message"])
	}
	sb, _ := final["stopped_by"].(map[string]any)
	if sb == nil || sb["login"] != "alice1" {
		t.Fatalf("stopped_by = %v, want alice1 frozen on the task", final["stopped_by"])
	}
}

// ---------- password change rotates the token ----------

func TestM5PasswordChangeRotatesToken(t *testing.T) {
	srv, _, _ := newM2Server(t, "")
	cookie := login(t, srv)
	csrf := csrfFor(t, srv, cookie)

	rec := authedReq(t, srv, "/api/account/password", strings.NewReader(
		fmt.Sprintf(`{"current_password":%q,"new_password":%q}`, m2Pass, "rotated-password-42")),
		cookie, writeHeaders(cookie, csrf))
	if rec.Code != http.StatusOK {
		t.Fatalf("password change = %d: %s", rec.Code, rec.Body.String())
	}
	resp := decodeJSON(t, rec)
	if resp["token_rotated"] != true || resp["current_session_kept"] != true {
		t.Fatalf("response = %v, want token_rotated + current_session_kept", resp)
	}
	newCSRF, _ := resp["csrf_token"].(string)
	if newCSRF == "" || newCSRF == csrf {
		t.Fatalf("csrf_token = %q, want a fresh token", newCSRF)
	}
	var newCookie *http.Cookie
	for _, c := range rec.Result().Cookies() {
		if c.Name == sessionCookie {
			newCookie = c
		}
	}
	if newCookie == nil || newCookie.Value == "" || newCookie.Value == cookie.Value {
		t.Fatalf("session cookie was not rotated: %+v", newCookie)
	}
	// The OLD token is dead immediately.
	rec = doReq(t, srv, http.MethodGet, "/settings/jfrog", nil,
		map[string]string{"Cookie": sessionCookie + "=" + cookie.Value})
	if rec.Code != http.StatusFound {
		t.Fatalf("old token on a session page = %d, want redirect to login", rec.Code)
	}
	// The NEW token + NEW CSRF work.
	rec = authedReq(t, srv, "/api/space/status", strings.NewReader(`{}`),
		newCookie, writeHeaders(newCookie, newCSRF))
	if rec.Code != http.StatusOK {
		t.Fatalf("new token + csrf = %d: %s", rec.Code, rec.Body.String())
	}
	// The OLD CSRF no longer works with the new token.
	rec = authedReq(t, srv, "/api/space/status", strings.NewReader(`{}`),
		newCookie, writeHeaders(newCookie, csrf))
	if rec.Code != http.StatusForbidden {
		t.Fatalf("old csrf with new token = %d, want 403", rec.Code)
	}
}

// ---------- space status surface ----------

func TestM5SpaceStatusFields(t *testing.T) {
	srv, _, _ := newM2Server(t, "")
	cookie := login(t, srv)
	csrf := csrfFor(t, srv, cookie)
	rec := authedReq(t, srv, "/api/space/status", strings.NewReader(`{}`), cookie, writeHeaders(cookie, csrf))
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d: %s", rec.Code, rec.Body.String())
	}
	m := decodeJSON(t, rec)
	if m["trash_retention_days"].(float64) != 30 {
		t.Fatalf("trash_retention_days = %v, want the config default 30 (v1.5)", m["trash_retention_days"])
	}
	if m["disk_unknown"] != false || m["low_space"] == nil || m["safety_margin"].(float64) <= 0 {
		t.Fatalf("disk fields = unknown:%v low:%v margin:%v", m["disk_unknown"], m["low_space"], m["safety_margin"])
	}
	// Probe failure: the status must say so, never fake a number.
	srv.space.FreeBytes = func() (uint64, error) { return 0, errors.New("probe boom") }
	rec = authedReq(t, srv, "/api/space/status", strings.NewReader(`{}`), cookie, writeHeaders(cookie, csrf))
	m = decodeJSON(t, rec)
	if m["disk_unknown"] != true {
		t.Fatalf("disk_unknown = %v after probe failure, want true", m["disk_unknown"])
	}
	if m["low_space"] != false {
		t.Fatalf("low_space = %v on probe failure, want false (unknown is its own flag)", m["low_space"])
	}
}
