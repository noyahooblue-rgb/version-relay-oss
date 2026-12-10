package web

import (
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"testing"
)

// Phase 1 P1b (ruling on RP-O6): same-machine handoff. The release
// platform writes a package into the handoff root and claims it into
// an ingest session; the relay checks the path, refuses links and
// reparse points, needs a single-link regular file on the same
// volume, renames it into staging, and complete re-hashes as usual.

type p1bEnv struct {
	*p1aEnv
	handoff string
}

func newP1bEnv(t *testing.T, enabled bool) *p1bEnv {
	t.Helper()
	handoff := ""
	extra := ""
	if enabled {
		handoff = t.TempDir()
		extra = fmt.Sprintf("ingest:\n  handoff_dir: %q\n", handoff)
	}
	srv, _, dataDir := newM2Server(t, extra)
	ck, csrf := loginAdminForTest(t, srv)
	_ = doAuthPOST(t, srv, "/api/admin/publish/config/set",
		`{"auto_publish":false,"recheck_interval_seconds":600,"recheck_max_hours":24}`, ck, csrf)
	return &p1bEnv{p1aEnv: &p1aEnv{t: t, srv: srv, dataDir: dataDir, ck: ck, csrf: csrf}, handoff: handoff}
}

func (e *p1bEnv) put(rel, content string) string {
	e.t.Helper()
	abs := filepath.Join(e.handoff, filepath.FromSlash(rel))
	if err := os.MkdirAll(filepath.Dir(abs), 0o755); err != nil {
		e.t.Fatal(err)
	}
	if err := os.WriteFile(abs, []byte(content), 0o444); err != nil {
		e.t.Fatal(err)
	}
	return abs
}

func (e *p1bEnv) session(tok, target, rel, payload string) string {
	e.t.Helper()
	c := e.v1(http.MethodPost, "/api/v1/ingest", p1aIngestBody(target, "", 0, rel, payload), tok)
	if c.Code != http.StatusCreated {
		e.t.Fatalf("create = %d %s", c.Code, c.Body.String())
	}
	return p1aDecode(e.t, c).SessionID
}

func (e *p1bEnv) claim(tok, sid, file, handoffRel string) (int, string) {
	r := e.v1(http.MethodPost, "/api/v1/ingest/"+sid+"/claim", fmt.Sprintf(`{"file":%q,"handoff_rel":%q}`, file, handoffRel), tok)
	return r.Code, p1aDecode(e.t, r).Code
}

func TestP1bClaimMovesFileAndCompleteRehashes(t *testing.T) {
	e := newP1bEnv(t, true)
	tok := e.token("demo-bot", `"ingest","read"`)
	target := p1aLayer + "/DEMO-ABC-V1.2.3-20260101"
	sid := e.session(tok, target, "app.jar", "DEMO-PAYLOAD")
	src := e.put("DEMO-REL-1/1/app.jar", "DEMO-PAYLOAD")
	if code, c := e.claim(tok, sid, "app.jar", "DEMO-REL-1/1/app.jar"); code != http.StatusOK {
		t.Fatalf("claim = %d %s", code, c)
	}
	if _, err := os.Lstat(src); !os.IsNotExist(err) {
		t.Fatal("claimed file still at its handoff path")
	}
	// Writing the old path again changes nothing already claimed.
	e.put("DEMO-REL-1/1/app.jar", "OTHER-BYTES!")
	if r := e.v1(http.MethodPost, "/api/v1/ingest/"+sid+"/complete", "", tok); r.Code != http.StatusOK {
		t.Fatalf("complete = %d %s", r.Code, r.Body.String())
	}
	got, err := os.ReadFile(filepath.Join(e.srv.cfg.Storage.Root, filepath.FromSlash(target), "app.jar"))
	if err != nil || string(got) != "DEMO-PAYLOAD" {
		t.Fatalf("stored = %q %v", got, err)
	}
	// Same size, different bytes: complete re-hashes and refuses.
	sid2 := e.session(tok, p1aLayer+"/DEMO-ABC-V1.2.4-20260101", "b.jar", "DEMO-B-GOOD")
	e.put("DEMO-REL-1/2/b.jar", "DEMO-B-EVIL")
	if code, c := e.claim(tok, sid2, "b.jar", "DEMO-REL-1/2/b.jar"); code != http.StatusOK {
		t.Fatalf("claim = %d %s", code, c)
	}
	if r := e.v1(http.MethodPost, "/api/v1/ingest/"+sid2+"/complete", "", tok); r.Code != http.StatusUnprocessableEntity {
		t.Fatalf("complete with wrong bytes = %d", r.Code)
	}
}

func TestP1bClaimRefusals(t *testing.T) {
	e := newP1bEnv(t, true)
	tok := e.token("demo-bot", `"ingest","read"`)
	sid := e.session(tok, p1aLayer+"/DEMO-ABC-V1.2.5-20260101", "app.jar", "DEMO-PAYLOAD")

	if code, c := e.claim(tok, sid, "app.jar", "../outside/app.jar"); code != http.StatusBadRequest {
		t.Fatalf("escaping path = %d %s", code, c)
	}
	if code, _ := e.claim(tok, sid, "app.jar", "missing/app.jar"); code != http.StatusNotFound {
		t.Fatalf("missing file = %d", code)
	}
	if code, _ := e.claim(tok, sid, "other.jar", "x/app.jar"); code != http.StatusNotFound {
		t.Fatalf("file not in the session = %d", code)
	}
	e.put("size/app.jar", "SHORT")
	if code, c := e.claim(tok, sid, "app.jar", "size/app.jar"); code != http.StatusUnprocessableEntity || c != "size_mismatch" {
		t.Fatalf("size mismatch = %d %s", code, c)
	}
	// Hard link: nlink > 1 → refused, file left where it was.
	src := e.put("hl/app.jar", "DEMO-PAYLOAD")
	if err := os.Link(src, filepath.Join(e.handoff, "hl", "second.jar")); err == nil {
		if code, c := e.claim(tok, sid, "app.jar", "hl/app.jar"); code != http.StatusUnprocessableEntity || c != "handoff_rejected" {
			t.Fatalf("hard-linked file = %d %s", code, c)
		}
		if _, err := os.Lstat(src); err != nil {
			t.Fatal("refused file was moved")
		}
	}
	// Symlinked file and symlinked parent directory.
	outside := filepath.Join(t.TempDir(), "secret.jar")
	_ = os.WriteFile(outside, []byte("DEMO-PAYLOAD"), 0o644)
	if err := os.Symlink(outside, filepath.Join(e.handoff, "link.jar")); err == nil {
		if code, c := e.claim(tok, sid, "app.jar", "link.jar"); code != http.StatusUnprocessableEntity || c != "handoff_rejected" {
			t.Fatalf("symlinked file = %d %s", code, c)
		}
		if err := os.Symlink(filepath.Dir(outside), filepath.Join(e.handoff, "linkdir")); err != nil {
			t.Fatal(err)
		}
		if code, c := e.claim(tok, sid, "app.jar", "linkdir/secret.jar"); code != http.StatusUnprocessableEntity || c != "handoff_rejected" {
			t.Fatalf("symlinked parent = %d %s", code, c)
		}
		if _, err := os.Stat(outside); err != nil {
			t.Fatal("file outside the handoff root was moved")
		}
	} else {
		t.Logf("symlink cases skipped: %v", err)
	}
	// A directory is not a regular file.
	_ = os.MkdirAll(filepath.Join(e.handoff, "dir", "app.jar"), 0o755)
	if code, c := e.claim(tok, sid, "app.jar", "dir/app.jar"); code != http.StatusUnprocessableEntity || c != "handoff_rejected" {
		t.Fatalf("directory = %d %s", code, c)
	}
}

func TestP1bClaimDisabledFallsBack(t *testing.T) {
	e := newP1bEnv(t, false)
	tok := e.token("demo-bot", `"ingest","read"`)
	sid := e.session(tok, p1aLayer+"/DEMO-ABC-V1.2.6-20260101", "app.jar", "DEMO-PAYLOAD")
	if code, c := e.claim(tok, sid, "app.jar", "x/app.jar"); code != http.StatusConflict || c != "handoff_disabled" {
		t.Fatalf("claim with handoff off = %d %s", code, c)
	}
	// The HTTP path still works.
	if r := e.v1(http.MethodPut, "/api/v1/ingest/"+sid+"/files/app.jar", "DEMO-PAYLOAD", tok); r.Code != http.StatusOK {
		t.Fatalf("put = %d", r.Code)
	}
	if r := e.v1(http.MethodPost, "/api/v1/ingest/"+sid+"/complete", "", tok); r.Code != http.StatusOK {
		t.Fatalf("complete = %d %s", r.Code, r.Body.String())
	}
}
