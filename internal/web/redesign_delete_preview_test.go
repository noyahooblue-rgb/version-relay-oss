package web

import (
	"fmt"
	"net/http"
	"path/filepath"
	"strings"
	"testing"
	"time"
	"version-relay/internal/seal"
	"version-relay/internal/users"
)

// Redesign v2 D1: the version delete preview carries the 删除守卫
// classes, so a preview that shows no blocker is never refused by a
// rule only the delete knew about ("03 删不了").

func previewCodes(t *testing.T, body map[string]any) []string {
	t.Helper()
	pv, _ := body["preview"].(map[string]any)
	list, _ := pv["blockers"].([]any)
	var out []string
	for _, b := range list {
		if m, ok := b.(map[string]any); ok {
			out = append(out, fmt.Sprint(m["code"]))
		}
	}
	return out
}

// Since 12-20 the 删除守卫 keeps one class: a layer being published.
// The preview lists it up front (and issues no token); 已上生产 and
// anything about JFrog no longer block (jfrog_kept_delete_test.go).
func TestRedesignD1PreviewShowsPublishing(t *testing.T) {
	srv, _, _ := newM4Server(t)
	promoteTestAdmin(t, srv)
	cookie := login(t, srv)
	csrf := csrfFor(t, srv, cookie)
	seedLayerSeal(t, srv, layerRelOf)
	t.Setenv("JFROG_STUB_UPLOAD_DELAY_MS", "3000")
	op := users.Operator{Login: "demo-admin", IP: "192.0.2.1"}
	if _, _, err := srv.jfrog.StartOneClickPublish(op, "192.0.2.1", layerRelOf, nil); err != nil {
		t.Fatal(err)
	}
	defer func() {
		deadline := time.Now().Add(90 * time.Second)
		for srv.jfrog.LayerPublishing(layerRelOf) && time.Now().Before(deadline) {
			time.Sleep(100 * time.Millisecond)
		}
	}()
	if !srv.jfrog.LayerPublishing(layerRelOf) {
		t.Fatal("setup: the layer is not publishing")
	}
	prep := authedReq(t, srv, "/api/delete/prepare", strings.NewReader(fmt.Sprintf(`{"path":%q}`, versionRel)), cookie, writeHeaders(cookie, csrf))
	body := decodeJSON(t, prep)
	if codes := strings.Join(previewCodes(t, body), ","); !strings.Contains(codes, "publishing") {
		t.Fatalf("preview during publishing must list the publishing blocker, got %q (%s)", codes, prep.Body.String())
	}
	if body["token"] != nil {
		t.Fatalf("a blocked preview must not issue a delete token: %s", prep.Body.String())
	}
}

func TestRedesignD1ClearPreviewMeansDeleteSucceeds(t *testing.T) {
	srv, _, _ := newM4Server(t)
	promoteTestAdmin(t, srv)
	cookie := login(t, srv)
	csrf := csrfFor(t, srv, cookie)
	// Never published, never sealed: the guard passes without a remote query.
	prep := authedReq(t, srv, "/api/delete/prepare", strings.NewReader(fmt.Sprintf(`{"path":%q}`, versionRel)), cookie, writeHeaders(cookie, csrf))
	body := decodeJSON(t, prep)
	if codes := previewCodes(t, body); len(codes) != 0 {
		t.Fatalf("unexpected blockers %v", codes)
	}
	tok, _ := body["token"].(string)
	if tok == "" {
		t.Fatalf("clear preview issued no token: %s", prep.Body.String())
	}
	name := versionRel[strings.LastIndex(versionRel, "/")+1:]
	rec := authedReq(t, srv, "/api/delete", strings.NewReader(fmt.Sprintf(
		`{"path":%q,"token":%q,"confirm_name":%q,"reason":"DEMO 原因"}`, versionRel, tok, name)), cookie, writeHeaders(cookie, csrf))
	if rec.Code != http.StatusOK {
		t.Fatalf("a delete whose preview showed no blocker was refused: %d %s", rec.Code, rec.Body.String())
	}
}

// Review P0-1 (antigravity, PR #40): while an unseal window is open the
// layer is StateUnsealed, so LayerFrozen is false — but the versions
// that existed at unseal time stay locked (WindowRefusal). The preview
// must say so and issue no token for a plain file inside a locked
// version (fs delete preview). Since 0.9.1 the whole locked version can
// be deleted by a system admin (window_delete_test.go), but never
// without a valid token.
func TestRedesignD1UnsealWindowLockedVersion(t *testing.T) {
	for _, mode := range []string{seal.UnsealAppend, seal.UnsealDelete} {
		t.Run(mode, func(t *testing.T) {
			e := newP1aEnv(t)
			tok := e.token("demo-bot", `"ingest","read"`)
			v1 := p1aLayer + "/DEMO-G-APP_V01.1Y_B10.01"
			v2 := p1aLayer + "/DEMO-G-APP_V01.1Y_B10.02"
			e.ingest(tok, v1, "a.jar", "DEMO-V1")
			e.ingest(tok, v2, "b.jar", "DEMO-V2")
			if _, _, err := e.srv.Seals().SealLayer(p1aLayer, "demo-admin"); err != nil {
				t.Fatal(err)
			}
			target := ""
			if mode == seal.UnsealDelete {
				target = filepath.Base(v1) // the window targets V1; V2 stays locked
			}
			if err := e.srv.Seals().UnsealLayerMode(p1aLayer, users.Operator{Login: "demo-admin"}, mode, target); err != nil {
				t.Fatal(err)
			}
			prep := doAuthPOST(t, e.srv, "/api/delete/prepare", fmt.Sprintf(`{"path":%q}`, v2), e.ck, e.csrf)
			body := decodeJSON(t, prep)
			if codes := strings.Join(previewCodes(t, body), ","); codes != "" || body["token"] == nil {
				t.Fatalf("locked version in a %s window: blockers %q token %v (%s)", mode, codes, body["token"], prep.Body.String())
			}
			if rec := doAuthPOST(t, e.srv, "/api/delete", fmt.Sprintf(`{"path":%q,"token":"x","confirm_name":%q,"reason":"DEMO"}`, v2, filepath.Base(v2)), e.ck, e.csrf); rec.Code == http.StatusOK {
				t.Fatalf("locked version deleted without a valid token inside a %s window", mode)
			}
			fprep := doAuthPOST(t, e.srv, "/api/fs/delete/prepare", fmt.Sprintf(`{"path":%q}`, v2+"/b.jar"), e.ck, e.csrf)
			fbody := decodeJSON(t, fprep)
			if codes := strings.Join(previewCodes(t, fbody), ","); !strings.Contains(codes, "sealed") || fbody["token"] != nil {
				t.Fatalf("file in a locked version, %s window: blockers %q token %v (%s)", mode, codes, fbody["token"], fprep.Body.String())
			}
		})
	}
}
