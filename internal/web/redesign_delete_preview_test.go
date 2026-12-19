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

func TestRedesignD1PreviewShowsProductionMark(t *testing.T) {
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
	body := decodeJSON(t, prep)
	codes := strings.Join(previewCodes(t, body), ",")
	if !strings.Contains(codes, "production") {
		t.Fatalf("preview of a 已上生产 version must list the production blocker, got %q (%s)", codes, prep.Body.String())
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
// must say so and issue no token, for the version delete AND for a
// plain file inside a locked version (fs delete preview).
func TestRedesignD1UnsealWindowLockedVersionHasNoToken(t *testing.T) {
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
			if codes := strings.Join(previewCodes(t, body), ","); !strings.Contains(codes, "sealed") || body["token"] != nil {
				t.Fatalf("locked version in a %s window: blockers %q token %v (%s)", mode, codes, body["token"], prep.Body.String())
			}
			if rec := doAuthPOST(t, e.srv, "/api/delete", fmt.Sprintf(`{"path":%q,"token":"x","confirm_name":%q,"reason":"DEMO"}`, v2, filepath.Base(v2)), e.ck, e.csrf); rec.Code == http.StatusOK {
				t.Fatalf("locked version deleted inside a %s window", mode)
			}
			fprep := doAuthPOST(t, e.srv, "/api/fs/delete/prepare", fmt.Sprintf(`{"path":%q}`, v2+"/b.jar"), e.ck, e.csrf)
			fbody := decodeJSON(t, fprep)
			if codes := strings.Join(previewCodes(t, fbody), ","); !strings.Contains(codes, "sealed") || fbody["token"] != nil {
				t.Fatalf("file in a locked version, %s window: blockers %q token %v (%s)", mode, codes, fbody["token"], fprep.Body.String())
			}
		})
	}
}
