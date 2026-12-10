package web

import (
	"encoding/json"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"version-relay/internal/jfrog"
	"version-relay/internal/seal"
	"version-relay/internal/users"
)

// Phase 1 P1c-2 (overall design v1.5): API ingest into a sealed layer
// opens an append window by itself; ingest create/complete honour the
// window locks; v1/seal and the pipeline only take StateSealed as
// sealed; trash restore refuses frozen layers and open windows.

func p1c2SealLayer(t *testing.T, e *p1aEnv) {
	t.Helper()
	if _, _, err := e.srv.Seals().SealLayer(p1aLayer, "demo-admin"); err != nil {
		t.Fatal(err)
	}
}

func TestP1c2IngestAutoAppendUnseal(t *testing.T) {
	e := newP1aEnv(t)
	tok := e.token("demo-bot", `"ingest","seal","read"`)
	y := p1aLayer + "/DEMO-G-APP_V01.1Y_B5.01"
	e.ingest(tok, y, "a.jar", "DEMO-Y")
	p1c2SealLayer(t, e)

	// A new version into the sealed layer: the server opens an
	// append window by itself.
	o := p1aLayer + "/DEMO-G-APP_V01.1O_B5.01"
	e.ingest(tok, o, "b.jar", "DEMO-O")
	info := e.srv.Seals().LayerStatus(p1aLayer)
	if info.State != seal.StateUnsealed || info.Record == nil || info.Record.Guard == nil || info.Record.Guard.Mode != seal.UnsealAppend {
		t.Fatalf("after ingest into a sealed layer: state %s record %+v", info.State, info.Record)
	}
	// The sealed version stays locked: no overwrite, no new file.
	for _, body := range []string{
		p1aIngestBody(y, "", 0, "a.jar", "DEMO-Y"),
		p1aIngestBody(y, "", 0, "extra.jar", "DEMO-X"),
		p1aIngestBody(p1aLayer+"/DEMO-G-APP_V01.1O_B5.01/../x", "", 0, "x", "x"),
	} {
		r := e.v1(http.MethodPost, "/api/v1/ingest", body, tok)
		if r.Code != http.StatusConflict && r.Code != http.StatusBadRequest {
			t.Fatalf("ingest into a locked version = %d: %s", r.Code, r.Body.String())
		}
	}
	r := e.v1(http.MethodPost, "/api/v1/ingest", p1aIngestBody(y, "", 0, "extra.jar", "DEMO-X"), tok)
	if r.Code != http.StatusConflict || p1aDecode(t, r).Code != "version_locked" {
		t.Fatalf("locked version code = %d %s", r.Code, r.Body.String())
	}
	// Reseal through the API: both versions, the old digest unchanged.
	if r := e.v1(http.MethodPost, "/api/v1/seal", fmt.Sprintf(`{"path":%q}`, p1aLayer), tok); r.Code != http.StatusOK {
		t.Fatalf("reseal = %d: %s", r.Code, r.Body.String())
	}
	rec := e.srv.Seals().LayerStatus(p1aLayer).Record
	if rec == nil || rec.State != seal.StateSealed || len(rec.Folders) != 2 || rec.Guard != nil {
		t.Fatalf("after reseal: %+v", rec)
	}
}

func TestP1c2IngestCompleteRechecksWindow(t *testing.T) {
	e := newP1aEnv(t)
	tok := e.token("demo-bot", `"ingest","read"`)
	y := p1aLayer + "/DEMO-G-APP_V01.1Y_B6.01"
	e.ingest(tok, y, "a.jar", "DEMO-Y")
	e.ingest(tok, p1aLayer+"/DEMO-G-APP_V01.1O_B6.01", "o.jar", "DEMO-O")
	p1c2SealLayer(t, e)
	if err := e.srv.Seals().UnsealLayerMode(p1aLayer, users.Operator{Login: "demo-admin"}, seal.UnsealDelete, "DEMO-G-APP_V01.1Y_B6.01"); err != nil {
		t.Fatal(err)
	}
	// Delete window: only the target may be written; a new version is refused at create.
	r := e.v1(http.MethodPost, "/api/v1/ingest", p1aIngestBody(p1aLayer+"/DEMO-G-APP_V01.1M_B6.01", "", 0, "m.jar", "DEMO-M"), tok)
	if r.Code != http.StatusConflict || p1aDecode(t, r).Code != "version_locked" {
		t.Fatalf("new version in a delete window = %d %s", r.Code, r.Body.String())
	}
	// The target may be re-uploaded (after the admin removed it).
	_ = os.RemoveAll(filepath.Join(e.srv.cfg.Storage.Root, filepath.FromSlash(y)))
	c := e.v1(http.MethodPost, "/api/v1/ingest", p1aIngestBody(y, "", 0, "a.jar", "DEMO-Y2"), tok)
	if c.Code != http.StatusCreated {
		t.Fatalf("re-upload of the target = %d %s", c.Code, c.Body.String())
	}
	sid := p1aDecode(t, c).SessionID
	if r := e.v1(http.MethodPut, "/api/v1/ingest/"+sid+"/files/a.jar", "DEMO-Y2", tok); r.Code != http.StatusOK {
		t.Fatalf("put = %d", r.Code)
	}
	// The layer is resealed (window closed) before the commit: complete refuses.
	if _, _, err := e.srv.Seals().SealLayer(p1aLayer, "demo-admin"); err != nil {
		t.Fatal(err)
	}
	if r := e.v1(http.MethodPost, "/api/v1/ingest/"+sid+"/complete", "", tok); r.Code != http.StatusConflict {
		t.Fatalf("complete into a resealed layer = %d %s", r.Code, r.Body.String())
	}
}

func TestP1c2AbnormalLayerRefusesAPI(t *testing.T) {
	e := newP1aEnv(t)
	tok := e.token("demo-pub", `"ingest","seal","publish","read"`)
	y := p1aLayer + "/DEMO-G-APP_V01.1Y_B7.01"
	e.ingest(tok, y, "a.jar", "DEMO-Y")
	p1c2SealLayer(t, e)
	if err := e.srv.Seals().UnsealLayer(p1aLayer, "demo-admin"); err != nil {
		t.Fatal(err)
	}
	abs := filepath.Join(e.srv.cfg.Storage.Root, filepath.FromSlash(y), "a.jar")
	_ = os.Chmod(abs, 0o644)
	if err := os.WriteFile(abs, []byte("TAMPERED"), 0o644); err != nil {
		t.Fatal(err)
	}
	// v1/seal runs SealLayer's baseline check → 409, layer 需要处理.
	if r := e.v1(http.MethodPost, "/api/v1/seal", fmt.Sprintf(`{"path":%q}`, p1aLayer), tok); r.Code != http.StatusConflict {
		t.Fatalf("seal with a broken baseline = %d %s", r.Code, r.Body.String())
	}
	if st := e.srv.Seals().LayerStatus(p1aLayer).State; st != seal.StateAbnormal {
		t.Fatalf("state %s, want abnormal", st)
	}
	for name, body := range map[string]string{
		"seal":    fmt.Sprintf(`{"path":%q}`, p1aLayer),
		"publish": fmt.Sprintf(`{"path":%q,"publish":true}`, p1aLayer),
	} {
		r := e.v1(http.MethodPost, "/api/v1/seal", body, tok)
		if r.Code != http.StatusConflict || p1aDecode(t, r).Code != "layer_needs_attention" {
			t.Fatalf("%s on an abnormal layer = %d %s", name, r.Code, r.Body.String())
		}
	}
	r := e.v1(http.MethodPost, "/api/v1/ingest", p1aIngestBody(p1aLayer+"/DEMO-NEW", "", 0, "n.jar", "N"), tok)
	if r.Code != http.StatusConflict || p1aDecode(t, r).Code != "layer_needs_attention" {
		t.Fatalf("ingest into an abnormal layer = %d %s", r.Code, r.Body.String())
	}
	v := e.v1(http.MethodGet, "/api/v1/versions/"+p1aLayer, "", tok)
	var vs struct {
		Status string `json:"status"`
	}
	_ = json.Unmarshal(v.Body.Bytes(), &vs)
	if vs.Status != "needs_attention" {
		t.Fatalf("status of an abnormal layer = %s", v.Body.String())
	}
}

func TestP1c2PipelineRefusesAbnormal(t *testing.T) {
	e := newP1aEnv(t)
	tok := e.token("demo-bot", `"ingest","read"`)
	e.ingest(tok, p1aLayer+"/DEMO-G-APP_V01.1Y_B8.01", "a.jar", "DEMO-Y")
	p1c2SealLayer(t, e)
	// Force abnormal through verify.
	abs := filepath.Join(e.srv.cfg.Storage.Root, filepath.FromSlash(p1aLayer+"/DEMO-G-APP_V01.1Y_B8.01/a.jar"))
	_ = os.Chmod(abs, 0o644)
	_ = os.WriteFile(abs, []byte("TAMPERED"), 0o644)
	if _, err := e.srv.Seals().VerifyLayer(p1aLayer); err != nil {
		t.Fatal(err)
	}
	p, _, err := e.srv.jfrog.StartOneClickPublish(users.Operator{Login: "demo-admin"}, "192.0.2.1", p1aLayer, nil)
	if err != nil {
		if !strings.Contains(err.Error(), "需要处理") {
			t.Fatalf("refusal err = %v", err)
		}
		return
	}
	deadline := time.Now().Add(10 * time.Second)
	for time.Now().Before(deadline) {
		if cur, _ := e.srv.jfrog.GetPipeline(p.ID); cur != nil && cur.State != jfrog.PublishStatePublishing {
			if !strings.Contains(cur.Reason, "需要处理") {
				t.Fatalf("pipeline on abnormal layer: %+v", cur)
			}
			return
		}
		time.Sleep(25 * time.Millisecond)
	}
	t.Fatal("pipeline did not settle")
}

func TestP1c2TrashRestoreRefusesFrozenAndWindow(t *testing.T) {
	e := newP1aEnv(t)
	tok := e.token("demo-bot", `"ingest","read"`)
	a := p1aLayer + "/DEMO-G-APP_V01.1Y_B9.01"
	b := p1aLayer + "/DEMO-G-APP_V01.1O_B9.01"
	e.ingest(tok, a, "a.jar", "DEMO-A")
	e.ingest(tok, b, "b.jar", "DEMO-B")
	// Move b into the trash through the web delete (layer unsealed).
	rec := doAuthPOST(t, e.srv, "/api/delete/prepare", fmt.Sprintf(`{"path":%q}`, b), e.ck, e.csrf)
	var prep struct {
		Token string `json:"token"`
	}
	_ = json.Unmarshal(rec.Body.Bytes(), &prep)
	if prep.Token == "" {
		t.Fatalf("prepare = %d %s", rec.Code, rec.Body.String())
	}
	if rec := doAuthPOST(t, e.srv, "/api/delete", fmt.Sprintf(`{"path":%q,"token":%q,"confirm_name":%q,"reason":"DEMO 删除原因"}`, b, prep.Token, filepath.Base(b)), e.ck, e.csrf); rec.Code != http.StatusOK {
		t.Fatalf("delete = %d %s", rec.Code, rec.Body.String())
	}
	sess := ""
	des, _ := os.ReadDir(e.srv.trashDir)
	for _, de := range des {
		if it, ok := e.srv.findTrashItem(de.Name()); ok && it.Rel == b {
			sess = it.Session
		}
	}
	if sess == "" {
		t.Fatal("trash item not found")
	}
	restore := func() int {
		return doAuthPOST(t, e.srv, "/api/trash/restore", fmt.Sprintf(`{"session":%q}`, sess), e.ck, e.csrf).Code
	}
	p1c2SealLayer(t, e)
	if code := restore(); code != http.StatusConflict {
		t.Fatalf("restore into a sealed layer = %d, want 409", code)
	}
	if err := e.srv.Seals().UnsealLayerMode(p1aLayer, users.Operator{Login: "demo-admin"}, seal.UnsealDelete, "DEMO-G-APP_V01.1Y_B9.01"); err != nil {
		t.Fatal(err)
	}
	if code := restore(); code != http.StatusConflict {
		t.Fatalf("restore of a non-target version in a delete window = %d, want 409", code)
	}
}
