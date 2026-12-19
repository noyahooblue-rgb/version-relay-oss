package web

import (
	"fmt"
	"net/http"
	"path/filepath"
	"strings"
	"testing"

	"version-relay/internal/seal"
	"version-relay/internal/users"
)

// Phase 1 P1c-3b (overall design v1.5, 删除守卫): delete unseal and
// version delete re-check JFrog read-only (0 files under a published
// version's target), refuse 已上生产 and publishing versions, need a
// reason, and supersede the version's open ingest sessions.

func p1c3bUploadDone(t *testing.T, srv *Server, cookie *http.Cookie, csrf string) {
	t.Helper()
	rec := authedReq(t, srv, "/api/jfrog/upload", strings.NewReader(
		fmt.Sprintf(`{"path":%q,"plan_digest":%q}`, layerRelOf, jfrogDigest(t, srv, layerRelOf))), cookie, writeHeaders(cookie, csrf))
	if rec.Code != http.StatusAccepted {
		t.Fatalf("upload start = %d: %s", rec.Code, rec.Body.String())
	}
	done := pollJFrogTask(t, srv, cookie, csrf, decodeJSON(t, rec)["task_id"].(string))
	if done["state"] != "done" {
		t.Fatalf("task = %v", done)
	}
}

func TestP1c3bPublishedVersionNeedsEmptyRemote(t *testing.T) {
	srv, _, _ := newM4Server(t)
	promoteTestAdmin(t, srv)
	cookie := login(t, srv)
	csrf := csrfFor(t, srv, cookie)
	seedLayerSeal(t, srv, layerRelOf)
	p1c3bUploadDone(t, srv, cookie, csrf)

	target := filepath.Base(versionRel)
	unseal := func() *http.Response {
		rec := authedReq(t, srv, "/api/unseal", strings.NewReader(fmt.Sprintf(
			`{"path":%q,"confirm_name":"正式版本","mode":"delete","target":%q}`, layerRelOf, target)), cookie, writeHeaders(cookie, csrf))
		return rec.Result()
	}
	// The remote still holds the version: the delete unseal is refused.
	if r := unseal(); r.StatusCode != http.StatusConflict {
		t.Fatalf("delete unseal with remote files = %d, want 409", r.StatusCode)
	}
	if st := srv.Seals().LayerStatus(layerRelOf).State; st != seal.StateSealed {
		t.Fatalf("refused delete unseal changed the state to %s", st)
	}
	// A person removed it from JFrog by hand: the recheck sees 0 files.
	seedStubRemote(t, map[string]string{})
	if r := unseal(); r.StatusCode != http.StatusOK {
		t.Fatalf("delete unseal with an empty remote = %d", r.StatusCode)
	}
	// Redesign v2 (D1): with files back on the remote the PREVIEW
	// already says so — remote_not_empty blocker, no token — instead
	// of letting the user type the name and reason first.
	seedStubRemote(t, map[string]string{"vr-test-repo/" + target + "/说明.txt": "x"})
	prep := authedReq(t, srv, "/api/delete/prepare", strings.NewReader(fmt.Sprintf(`{"path":%q}`, versionRel)), cookie, writeHeaders(cookie, csrf))
	if pj := decodeJSON(t, prep); pj["token"] != nil || !strings.Contains(prep.Body.String(), "remote_not_empty") {
		t.Fatalf("prepare with remote files must show the blocker and issue no token: %d %s", prep.Code, prep.Body.String())
	}
	// The delete itself re-checks again: the remote empties, the
	// preview passes, files reappear before the click → 409.
	seedStubRemote(t, map[string]string{})
	prep = authedReq(t, srv, "/api/delete/prepare", strings.NewReader(fmt.Sprintf(`{"path":%q}`, versionRel)), cookie, writeHeaders(cookie, csrf))
	tok, _ := decodeJSON(t, prep)["token"].(string)
	if tok == "" {
		t.Fatalf("prepare = %d %s", prep.Code, prep.Body.String())
	}
	seedStubRemote(t, map[string]string{"vr-test-repo/" + target + "/说明.txt": "x"})
	del := func(tok, reason string) (int, string) {
		rec := authedReq(t, srv, "/api/delete", strings.NewReader(fmt.Sprintf(
			`{"path":%q,"token":%q,"confirm_name":%q,"reason":%q}`, versionRel, tok, target, reason)), cookie, writeHeaders(cookie, csrf))
		return rec.Code, rec.Body.String()
	}
	if code, body := del(tok, "发错了"); code != http.StatusConflict || !strings.Contains(body, "remote_not_empty") {
		t.Fatalf("delete with remote files = %d %s", code, body)
	}
	seedStubRemote(t, map[string]string{})
	prep = authedReq(t, srv, "/api/delete/prepare", strings.NewReader(fmt.Sprintf(`{"path":%q}`, versionRel)), cookie, writeHeaders(cookie, csrf))
	tok, _ = decodeJSON(t, prep)["token"].(string)
	if code, body := del(tok, ""); code != http.StatusBadRequest || !strings.Contains(body, "reason_required") {
		t.Fatalf("delete without a reason = %d %s", code, body)
	}
	prep = authedReq(t, srv, "/api/delete/prepare", strings.NewReader(fmt.Sprintf(`{"path":%q}`, versionRel)), cookie, writeHeaders(cookie, csrf))
	tok, _ = decodeJSON(t, prep)["token"].(string)
	if code, body := del(tok, "发错了，重传"); code != http.StatusOK {
		t.Fatalf("delete = %d %s", code, body)
	}
	found := false
	for _, line := range strings.Split(readAllAudit(t, srv), "\n") {
		if strings.Contains(line, "删除版本") && strings.Contains(line, "发错了，重传") && strings.Contains(line, "远端复检") {
			found = true
		}
	}
	if !found {
		t.Fatal("audit lacks the reason and the remote recheck result")
	}
}

func TestP1c3bProductionAndSessions(t *testing.T) {
	e := newP1aEnv(t)
	tok := e.token("demo-bot", `"ingest","read"`)
	y := p1aLayer + "/DEMO-G-APP_V01.1Y_B10.01"
	o := p1aLayer + "/DEMO-G-APP_V01.1O_B10.01"
	e.ingest(tok, y, "a.jar", "DEMO-Y")
	e.ingest(tok, o, "b.jar", "DEMO-O")
	if _, _, err := e.srv.Seals().SealLayer(p1aLayer, "demo-admin"); err != nil {
		t.Fatal(err)
	}
	e.srv.triggerSealedLayerDiffs(p1aLayer)
	card := waitForCardReady(t, e.srv, y)
	if _, err := e.srv.DiffStore().SetProduction(card.SnapshotID, true, "demo-admin"); err != nil {
		t.Fatal(err)
	}
	unseal := func(target string) int {
		return doAuthPOST(t, e.srv, "/api/unseal", fmt.Sprintf(
			`{"path":%q,"confirm_name":"正式版本","mode":"delete","target":%q}`, p1aLayer, target), e.ck, e.csrf).Code
	}
	if code := unseal(filepath.Base(y)); code != http.StatusConflict {
		t.Fatalf("delete unseal of a 已上生产 version = %d, want 409", code)
	}
	if _, err := e.srv.DiffStore().SetProduction(card.SnapshotID, false, "demo-admin"); err != nil {
		t.Fatal(err)
	}
	if code := unseal(filepath.Base(y)); code != http.StatusOK {
		t.Fatalf("delete unseal after the mark was cancelled = %d", code)
	}
	// An open ingest session for the target is superseded by the delete.
	c := e.v1(http.MethodPost, "/api/v1/ingest", p1aIngestBody(y, "DEMO-REL-10", 1, "c.jar", "DEMO-C"), tok)
	if c.Code != http.StatusCreated {
		t.Fatalf("ingest into the delete target = %d %s", c.Code, c.Body.String())
	}
	sid := p1aDecode(t, c).SessionID
	prep := doAuthPOST(t, e.srv, "/api/delete/prepare", fmt.Sprintf(`{"path":%q}`, y), e.ck, e.csrf)
	dtok, _ := decodeJSON(t, prep)["token"].(string)
	if rec := doAuthPOST(t, e.srv, "/api/delete", fmt.Sprintf(`{"path":%q,"token":%q,"confirm_name":%q,"reason":"DEMO 发错"}`, y, dtok, filepath.Base(y)), e.ck, e.csrf); rec.Code != http.StatusOK {
		t.Fatalf("delete = %d %s", rec.Code, rec.Body.String())
	}
	if r := e.v1(http.MethodPut, "/api/v1/ingest/"+sid+"/files/c.jar", "DEMO-C", tok); r.Code != http.StatusConflict || p1aDecode(t, r).Code != "session_superseded" {
		t.Fatalf("session after its version was deleted = %d %s", r.Code, r.Body.String())
	}
	// The locked sibling is untouched; delete of it is refused by the window.
	if err := e.srv.Seals().UnsealLayerMode(p1aLayer, users.Operator{Login: "x"}, seal.UnsealAppend, ""); err == nil {
		t.Fatal("second unseal inside the delete window succeeded")
	}
	_ = o
}
