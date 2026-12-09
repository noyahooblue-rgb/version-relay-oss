package web

import (
	"fmt"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"testing"
	"time"

	"version-relay/internal/config"
)

// ---------- JFrog stub (fault injection, plan §10.4) ----------

var (
	m4StubOnce sync.Once
	m4StubPath string
	m4StubErr  error
)

func buildJFrogStub(t *testing.T) string {
	t.Helper()
	m4StubOnce.Do(func() {
		dir, err := os.MkdirTemp("", "jfrogstub-web")
		if err != nil {
			m4StubErr = err
			return
		}
		// Same Windows rule as the jfrog package stub: the built
		// file must carry .exe or CreateProcess will not run it.
		name := "jfrog"
		if runtime.GOOS == "windows" {
			name += ".exe"
		}
		m4StubPath = filepath.Join(dir, name)
		cmd := exec.Command("go", "build", "-o", m4StubPath,
			"version-relay/internal/jfrog/testdata/jfrogstub")
		if out, err := cmd.CombinedOutput(); err != nil {
			m4StubErr = fmt.Errorf("%v: %s", err, out)
		}
	})
	if m4StubErr != nil {
		t.Fatalf("build jfrog stub: %v", m4StubErr)
	}
	return m4StubPath
}

// newM4Server builds a fixture server whose jfrog section points at
// the stub CLI, with two files inside the demo version directory.
func newM4Server(t *testing.T) (*Server, string, string) {
	t.Helper()
	t.Setenv("JFROG_STUB_STATE", filepath.Join(t.TempDir(), "stub-state.json"))
	root := t.TempDir()
	dataDir := t.TempDir()
	verDir := filepath.Join(root, filepath.FromSlash(versionRel))
	if err := os.MkdirAll(filepath.Join(verDir, "V1.2.0A"), 0o755); err != nil {
		t.Fatal(err)
	}
	// Stage 1c: files live inside subfolders (the upload units).
	files := map[string]string{
		"V1.2.0A/说明.txt":  "虚构\n",
		"V1.2.0A/app.bin": "fake-app-binary\n",
		"V1.2.0B/数据.dat":  "fake-data\n",
	}
	for rel, content := range files {
		fp := filepath.Join(verDir, filepath.FromSlash(rel))
		if err := os.MkdirAll(filepath.Dir(fp), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(fp, []byte(content), 0o644); err != nil {
			t.Fatal(err)
		}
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
	srv, err := New(cfg, "test-m4")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(srv.Close)
	if err := srv.Users().Add(m2User, m2Pass, cfg.Login.PasswordMinLength); err != nil {
		t.Fatal(err)
	}
	bindTestClientIP(t, srv)
	promoteTestAdmin(t, srv)
	if chk := srv.JFrog().SelfCheck(); !chk.Available {
		t.Fatalf("jfrog self-check should be available with the stub: %+v", chk)
	}
	return srv, root, dataDir
}

// jfrogDigest fetches the layer's current light-plan digest
// (H3,: an upload start must carry one).
func jfrogDigest(t *testing.T, srv *Server, layer string) string {
	t.Helper()
	plan, err := srv.JFrog().PlanLayerLight(layer)
	if err != nil {
		t.Fatalf("light plan for %s: %v", layer, err)
	}
	return plan.PlanDigest
}

func pollJFrogTask(t *testing.T, srv *Server, cookie *http.Cookie, csrf, id string) map[string]any {
	t.Helper()
	for i := 0; i < 600; i++ {
		rec := authedReq(t, srv, "/api/jfrog/status", strings.NewReader(
			fmt.Sprintf(`{"task_id":%q}`, id)), cookie, writeHeaders(cookie, csrf))
		if rec.Code != http.StatusOK {
			t.Fatalf("jfrog status = %d: %s", rec.Code, rec.Body.String())
		}
		m := decodeJSON(t, rec)
		switch m["state"] {
		case "done", "partial", "failed", "interrupted":
			return m
		}
		time.Sleep(25 * time.Millisecond)
	}
	t.Fatal("jfrog task did not settle in time")
	return nil
}

func TestJFrogUploadFullChainHTTP(t *testing.T) {
	srv, _, _ := newM4Server(t)
	cookie := login(t, srv)
	csrf := csrfFor(t, srv, cookie)

	// Unauthenticated: 401.
	rec := doReq(t, srv, http.MethodPost, "/api/jfrog/upload",
		strings.NewReader(fmt.Sprintf(`{"path":%q}`, layerRelOf)),
		map[string]string{"Origin": "http://example.com"})
	if rec.Code != http.StatusUnauthorized {
		t.Fatalf("unauthenticated jfrog upload = %d, want 401", rec.Code)
	}
	// Unsealed layer: 409 （未封版不得上传， plan-0.8.0 §2).
	rec = authedReq(t, srv, "/api/jfrog/upload", strings.NewReader(
		fmt.Sprintf(`{"path":%q}`, layerRelOf)), cookie, writeHeaders(cookie, csrf))
	if rec.Code != http.StatusConflict {
		t.Fatalf("unsealed jfrog upload = %d, want 409: %s", rec.Code, rec.Body.String())
	}

	seedLayerSeal(t, srv, layerRelOf)

	// plan-0.8.0: the version page no longer carries the JFrog
	// upload entry — it moved to the type layer. The layer page
	// shows the JFrog section heading.
	rec = doReq(t, srv, http.MethodGet, "/browse/"+escaped(versionRel), nil,
		map[string]string{"Cookie": cookie.Name + "=" + cookie.Value})
	if strings.Contains(rec.Body.String(), "上传到 JFrog") {
		t.Fatal("version page still renders the JFrog upload entry (moved to the layer in 0.8.0)")
	}
	rec = doReq(t, srv, http.MethodGet, "/browse/"+escaped(layerRelOf), nil,
		map[string]string{"Cookie": cookie.Name + "=" + cookie.Value})
	if !strings.Contains(rec.Body.String(), "上传到 JFrog") {
		t.Fatal("layer page lacks the JFrog section")
	}

	// Start the layer upload; poll to done.
	rec = authedReq(t, srv, "/api/jfrog/upload", strings.NewReader(
		fmt.Sprintf(`{"path":%q,"plan_digest":%q}`, layerRelOf, jfrogDigest(t, srv, layerRelOf))), cookie, writeHeaders(cookie, csrf))
	if rec.Code != http.StatusAccepted {
		t.Fatalf("jfrog upload start = %d: %s", rec.Code, rec.Body.String())
	}
	done := pollJFrogTask(t, srv, cookie, csrf, decodeJSON(t, rec)["task_id"].(string))
	if done["state"] != "done" {
		t.Fatalf("task = %v", done)
	}
	if done["uploaded_count"].(float64) != 3 || done["skipped_count"].(float64) != 0 {
		t.Fatalf("counts = %v", done)
	}
	// Latest endpoint reports the finished task + derived statuses.
	rec = authedReq(t, srv, "/api/jfrog/latest", strings.NewReader(
		fmt.Sprintf(`{"path":%q}`, layerRelOf)), cookie, writeHeaders(cookie, csrf))
	latest := decodeJSON(t, rec)
	if latest["task"] == nil || latest["task"].(map[string]any)["state"] != "done" {
		t.Fatalf("latest = %s", rec.Body.String())
	}
	if latest["layer_summary"] != "全部已上传" {
		t.Fatalf("latest summary = %v", latest["layer_summary"])
	}
	// Repeat trigger: a fresh task completes with everything skipped
	// (zero-transfer after the full-snapshot comparison).
	rec = authedReq(t, srv, "/api/jfrog/upload", strings.NewReader(
		fmt.Sprintf(`{"path":%q,"plan_digest":%q}`, layerRelOf, jfrogDigest(t, srv, layerRelOf))), cookie, writeHeaders(cookie, csrf))
	done2 := pollJFrogTask(t, srv, cookie, csrf, decodeJSON(t, rec)["task_id"].(string))
	if done2["state"] != "done" || done2["skipped_count"].(float64) != 3 {
		t.Fatalf("repeat task = %v", done2)
	}
}

func TestJFrogUploadNonVersionPathRejected(t *testing.T) {
	srv, _, _ := newM4Server(t)
	cookie := login(t, srv)
	csrf := csrfFor(t, srv, cookie)
	rec := authedReq(t, srv, "/api/jfrog/upload", strings.NewReader(
		`{"path":"DEMO-演示项目/DEMO-BATCH-001"}`), cookie, writeHeaders(cookie, csrf))
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("batch path = %d, want 400: %s", rec.Code, rec.Body.String())
	}
	// A level-4 version-folder path is not a task scope anymore.
	rec = authedReq(t, srv, "/api/jfrog/upload", strings.NewReader(
		fmt.Sprintf(`{"path":%q}`, versionRel)), cookie, writeHeaders(cookie, csrf))
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("version-folder path = %d, want 400: %s", rec.Code, rec.Body.String())
	}
}

// seedFolderSealV1 seeds a 0.7.0-format folder seal directly through
// the seal store. The JFrog-flow tests exercise the task machinery,
// not the seal endpoint (the endpoint moved to the type layer in
// plan-0.8.0 M1 and is covered by the M1 tests); the v1 seal record
// is exactly the legacy state those flows still consume until M2.
// seedLayerSeal seals a type layer directly through the seal
// store (the M2 HTTP tests exercise the JFrog flow, not the seal
// endpoint, which the M1 tests cover).
func seedLayerSeal(t *testing.T, srv *Server, layer string) {
	t.Helper()
	if _, _, err := srv.Seals().SealLayer(layer, m2User); err != nil {
		t.Fatalf("seed layer seal: %v", err)
	}
}

func seedFolderSealV1(t *testing.T, srv *Server, rel string) {
	t.Helper()
	if _, _, err := srv.Seals().Seal(rel, m2User); err != nil {
		t.Fatalf("seed v1 seal: %v", err)
	}
}
