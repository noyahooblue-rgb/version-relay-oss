package web

import (
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"version-relay/internal/seal"
)

// Redesign v2 batch 4 review (antigravity, PR #40):
// P1-1 the last version of a sealed layer could not be deleted in one
// step (the reseal found no version folder and rolled the delete back);
// P1-2 a delete did not register in the shared op registry, so it could
// run inside the delete window a one-step delete had opened.

func TestRedesignB4RevLastVersionDeleteLeavesLayerUnsealed(t *testing.T) {
	e := newP1aEnv(t)
	tok := e.token("demo-bot", `"ingest","read"`)
	v1 := p1aLayer + "/DEMO-G-APP_V01.1Y_B20.01"
	e.ingest(tok, v1, "a.jar", "DEMO-ONLY")
	if _, _, err := e.srv.Seals().SealLayer(p1aLayer, "demo-admin"); err != nil {
		t.Fatal(err)
	}
	prep := doAuthPOST(t, e.srv, "/api/delete/prepare", fmt.Sprintf(`{"path":%q}`, v1), e.ck, e.csrf)
	body := decodeJSON(t, prep)
	pv, _ := body["preview"].(map[string]any)
	if note, _ := pv["reseal_note"].(string); !strings.Contains(note, "最后一个版本") {
		t.Fatalf("preview must say this is the last version, got %q", note)
	}
	ctok, _ := body["token"].(string)
	rec := doAuthPOST(t, e.srv, "/api/delete", fmt.Sprintf(`{"path":%q,"token":%q,"confirm_name":%q,"reason":"DEMO 原因"}`, v1, ctok, filepath.Base(v1)), e.ck, e.csrf)
	if rec.Code != http.StatusAccepted {
		t.Fatalf("delete: %d %s", rec.Code, rec.Body.String())
	}
	id, _ := decodeJSON(t, rec)["task_id"].(string)
	if task := waitSealTaskDone(t, e.srv, id); task.State != "done" {
		t.Fatalf("task ended %s: %s", task.State, task.Error)
	}
	if _, err := os.Stat(filepath.Join(e.srv.cfg.Storage.Root, filepath.FromSlash(v1))); !os.IsNotExist(err) {
		t.Fatalf("the last version is still in place: %v", err)
	}
	lr := e.srv.Seals().LayerRecordOf(p1aLayer)
	if lr == nil || lr.State != seal.StateUnsealed || lr.Guard != nil {
		t.Fatalf("layer must end plain unsealed (no window), got %+v", lr)
	}
}

func TestRedesignB4RevDeleteRefusedWhileLayerOpRuns(t *testing.T) {
	e := newP1aEnv(t)
	tok := e.token("demo-bot", `"ingest","read"`)
	v1 := p1aLayer + "/DEMO-G-APP_V01.1Y_B21.01"
	e.ingest(tok, v1, "a.jar", "DEMO-1")
	e.ingest(tok, v1, "b.jar", "DEMO-2")
	prep := doAuthPOST(t, e.srv, "/api/delete/prepare", fmt.Sprintf(`{"path":%q}`, v1), e.ck, e.csrf)
	ctok, _ := decodeJSON(t, prep)["token"].(string)
	if ctok == "" {
		t.Fatalf("no token: %s", prep.Body.String())
	}
	// A layer op (seal, unseal, one-step delete, cleanup) is running.
	release, err := e.srv.ops.BeginOp(p1aLayer, "删除版本")
	if err != nil {
		t.Fatal(err)
	}
	rec := doAuthPOST(t, e.srv, "/api/delete", fmt.Sprintf(`{"path":%q,"token":%q,"confirm_name":%q,"reason":"DEMO"}`, v1, ctok, filepath.Base(v1)), e.ck, e.csrf)
	if rec.Code != http.StatusConflict {
		t.Fatalf("version delete during a layer op: want 409, got %d %s", rec.Code, rec.Body.String())
	}
	rec = doAuthPOST(t, e.srv, "/api/fs/delete", fmt.Sprintf(`{"path":%q}`, v1+"/a.jar"), e.ck, e.csrf)
	if rec.Code != http.StatusConflict {
		t.Fatalf("file delete during a layer op: want 409, got %d %s", rec.Code, rec.Body.String())
	}
	for _, f := range []string{"a.jar", "b.jar"} {
		if _, err := os.Stat(filepath.Join(e.srv.cfg.Storage.Root, filepath.FromSlash(v1), f)); err != nil {
			t.Fatalf("%s moved during a layer op: %v", f, err)
		}
	}
	release()
	// The token was not consumed by the refusal: the same delete goes
	// through once the op ends.
	rec = doAuthPOST(t, e.srv, "/api/delete", fmt.Sprintf(`{"path":%q,"token":%q,"confirm_name":%q,"reason":"DEMO"}`, v1, ctok, filepath.Base(v1)), e.ck, e.csrf)
	if rec.Code != http.StatusOK {
		t.Fatalf("delete after the op ended: %d %s", rec.Code, rec.Body.String())
	}
}
