package web

import (
	"encoding/json"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"

	"version-relay/internal/seal"
)

// 12-20 用户规矩: a version pushed to JFrog stays on JFrog forever (the
// relay never deletes anything there), but its local copy on the relay
// must be deletable — 功能版、正式版、已上生产 alike, with no JFrog
// remote prompt. The delete no longer queries JFrog at all: the guard
// keeps only the local checks (publishing, upload task, op lock, seal
// window, permission, reason + confirmation, trash).

type stubSnapshot struct {
	Files    map[string]any `json:"files"`
	Searches int            `json:"searches"`
}

func readStubState(t *testing.T) stubSnapshot {
	t.Helper()
	data, err := os.ReadFile(os.Getenv("JFROG_STUB_STATE"))
	if err != nil {
		t.Fatal(err)
	}
	var st stubSnapshot
	if err := json.Unmarshal(data, &st); err != nil {
		t.Fatal(err)
	}
	return st
}

// assertJFrogUntouched: every remote file is still there and the delete
// ran no JFrog search.
func assertJFrogUntouched(t *testing.T, before stubSnapshot) {
	t.Helper()
	after := readStubState(t)
	if len(before.Files) == 0 {
		t.Fatal("setup: nothing on the stub remote")
	}
	if !reflect.DeepEqual(keysOf(before.Files), keysOf(after.Files)) {
		t.Fatalf("JFrog files changed: before %v after %v", keysOf(before.Files), keysOf(after.Files))
	}
	if after.Searches != before.Searches {
		t.Fatalf("the delete searched JFrog %d time(s); it must not query JFrog", after.Searches-before.Searches)
	}
}

func keysOf(m map[string]any) []string {
	out := make([]string, 0, len(m))
	for k := range m {
		out = append(out, k)
	}
	sortStrings(out)
	return out
}

func sortStrings(s []string) {
	for i := 1; i < len(s); i++ {
		for j := i; j > 0 && s[j] < s[j-1]; j-- {
			s[j], s[j-1] = s[j-1], s[j]
		}
	}
}

func TestJFrogKeptPublishedVersionOneStepDelete(t *testing.T) {
	srv, _, _ := newM4Server(t)
	promoteTestAdmin(t, srv)
	cookie := login(t, srv)
	csrf := csrfFor(t, srv, cookie)
	seedLayerSeal(t, srv, layerRelOf)
	p1c3bUploadDone(t, srv, cookie, csrf)
	before := readStubState(t)

	prep := authedReq(t, srv, "/api/delete/prepare", strings.NewReader(fmt.Sprintf(`{"path":%q}`, versionRel)), cookie, writeHeaders(cookie, csrf))
	body := decodeJSON(t, prep)
	if codes := previewCodes(t, body); len(codes) != 0 {
		t.Fatalf("a version pushed to JFrog must be deletable locally, got blockers %v (%s)", codes, prep.Body.String())
	}
	tok, _ := body["token"].(string)
	if tok == "" {
		t.Fatalf("no token: %s", prep.Body.String())
	}
	rec := authedReq(t, srv, "/api/delete", strings.NewReader(fmt.Sprintf(
		`{"path":%q,"token":%q,"confirm_name":%q,"reason":"DEMO 改版"}`, versionRel, tok, filepath.Base(versionRel))), cookie, writeHeaders(cookie, csrf))
	if rec.Code != http.StatusAccepted {
		t.Fatalf("one-step delete of a published version = %d %s", rec.Code, rec.Body.String())
	}
	id, _ := decodeJSON(t, rec)["task_id"].(string)
	if task := waitSealTaskDone(t, srv, id); task.State != "done" {
		t.Fatalf("task ended %s: %s", task.State, task.Error)
	}
	if _, err := os.Stat(filepath.Join(srv.cfg.Storage.Root, filepath.FromSlash(versionRel))); !os.IsNotExist(err) {
		t.Fatalf("version still in place: %v", err)
	}
	assertJFrogUntouched(t, before)
}

func TestJFrogKeptPublishedVersionDeleteUnsealThenDelete(t *testing.T) {
	srv, _, _ := newM4Server(t)
	promoteTestAdmin(t, srv)
	cookie := login(t, srv)
	csrf := csrfFor(t, srv, cookie)
	seedLayerSeal(t, srv, layerRelOf)
	p1c3bUploadDone(t, srv, cookie, csrf)
	before := readStubState(t)
	target := filepath.Base(versionRel)

	rec := authedReq(t, srv, "/api/unseal", strings.NewReader(fmt.Sprintf(
		`{"path":%q,"confirm_name":"正式版本","mode":"delete","target":%q}`, layerRelOf, target)), cookie, writeHeaders(cookie, csrf))
	if rec.Code != http.StatusOK {
		t.Fatalf("delete unseal of a published version = %d %s", rec.Code, rec.Body.String())
	}
	prep := authedReq(t, srv, "/api/delete/prepare", strings.NewReader(fmt.Sprintf(`{"path":%q}`, versionRel)), cookie, writeHeaders(cookie, csrf))
	body := decodeJSON(t, prep)
	if codes := previewCodes(t, body); len(codes) != 0 {
		t.Fatalf("blockers %v (%s)", codes, prep.Body.String())
	}
	tok, _ := body["token"].(string)
	del := authedReq(t, srv, "/api/delete", strings.NewReader(fmt.Sprintf(
		`{"path":%q,"token":%q,"confirm_name":%q,"reason":"DEMO 改版"}`, versionRel, tok, target)), cookie, writeHeaders(cookie, csrf))
	if del.Code != http.StatusOK {
		t.Fatalf("delete = %d %s", del.Code, del.Body.String())
	}
	assertJFrogUntouched(t, before)
}

// JFrog unreachable no longer matters: the delete does not ask it.
func TestJFrogKeptDeleteWhenJFrogUnreachable(t *testing.T) {
	srv, _, _ := newM4Server(t)
	promoteTestAdmin(t, srv)
	cookie := login(t, srv)
	csrf := csrfFor(t, srv, cookie)
	seedLayerSeal(t, srv, layerRelOf)
	p1c3bUploadDone(t, srv, cookie, csrf)
	t.Setenv("JFROG_STUB_FAIL_SEARCH", "/")
	prep := authedReq(t, srv, "/api/delete/prepare", strings.NewReader(fmt.Sprintf(`{"path":%q}`, versionRel)), cookie, writeHeaders(cookie, csrf))
	if codes := previewCodes(t, decodeJSON(t, prep)); len(codes) != 0 {
		t.Fatalf("an unreachable JFrog must not block a local delete, got %v (%s)", codes, prep.Body.String())
	}
}

// 已上生产 no longer blocks: delete unseal and the delete both pass.
func TestJFrogKeptProductionVersionDeletable(t *testing.T) {
	e := newP1aEnv(t)
	tok := e.token("demo-bot", `"ingest","read"`)
	y := p1aLayer + "/DEMO-G-APP_V01.1Y_B10.01"
	e.ingest(tok, y, "a.jar", "DEMO-Y")
	if _, _, err := e.srv.Seals().SealLayer(p1aLayer, "demo-admin"); err != nil {
		t.Fatal(err)
	}
	e.srv.triggerSealedLayerDiffs(p1aLayer)
	card := waitForCardReady(t, e.srv, y)
	if _, err := e.srv.DiffStore().SetProduction(card.SnapshotID, true, "demo-admin"); err != nil {
		t.Fatal(err)
	}
	prep := doAuthPOST(t, e.srv, "/api/delete/prepare", fmt.Sprintf(`{"path":%q}`, y), e.ck, e.csrf)
	if codes := previewCodes(t, decodeJSON(t, prep)); len(codes) != 0 {
		t.Fatalf("a 已上生产 version must be deletable, got blockers %v (%s)", codes, prep.Body.String())
	}
	if rec := doAuthPOST(t, e.srv, "/api/unseal", fmt.Sprintf(
		`{"path":%q,"confirm_name":"正式版本","mode":"delete","target":%q}`, p1aLayer, filepath.Base(y)), e.ck, e.csrf); rec.Code != http.StatusOK {
		t.Fatalf("delete unseal of a 已上生产 version = %d %s", rec.Code, rec.Body.String())
	}
	prep = doAuthPOST(t, e.srv, "/api/delete/prepare", fmt.Sprintf(`{"path":%q}`, y), e.ck, e.csrf)
	dtok, _ := decodeJSON(t, prep)["token"].(string)
	if rec := doAuthPOST(t, e.srv, "/api/delete", fmt.Sprintf(`{"path":%q,"token":%q,"confirm_name":%q,"reason":"DEMO 发错"}`, y, dtok, filepath.Base(y)), e.ck, e.csrf); rec.Code != http.StatusOK {
		t.Fatalf("delete of a 已上生产 version = %d %s", rec.Code, rec.Body.String())
	}
	if st := e.srv.Seals().LayerStatus(p1aLayer).State; st == seal.StateAbnormal {
		t.Fatalf("layer ended %s", st)
	}
}
