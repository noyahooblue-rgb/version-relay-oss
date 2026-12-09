package web

// M4 (plan-0.8.0 §8/§9, B8): the backup script's read-only
// target-expansion endpoint. The script treats this answer as the
// only authoritative target source, so the endpoint must report
// the layer state faithfully (including the unsealed and legacy
// cases the script refuses on) and expand targets with the same
// template machinery as the upload pipeline.

import (
	"fmt"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"testing"

	"version-relay/internal/config"
)

// newM4ScriptServer builds a fixture whose jfrog section names a
// repository (no CLI: ScriptTargets never invokes it), with two
// version folders and one loose file at the layer root.
func newM4ScriptServer(t *testing.T) (*Server, string, string) {
	t.Helper()
	root := t.TempDir()
	dataDir := t.TempDir()
	files := map[string]string{
		versionRel + "/app.bin":               "fake-app-binary\n",
		versionRel + "/子目录/说明.txt":            "虚构\n",
		batchDir + "/正式版本/V2.0.0-demo/数据.dat": "fake-data\n",
		batchDir + "/正式版本/层根散文件.txt":          "loose\n",
	}
	for rel, content := range files {
		fp := filepath.Join(root, filepath.FromSlash(rel))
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
  repo_name: "example-repo"
`, root, dataDir)
	cfgPath := filepath.Join(t.TempDir(), "version-relay.yaml")
	if err := os.WriteFile(cfgPath, []byte(cfgYAML), 0o644); err != nil {
		t.Fatal(err)
	}
	cfg, err := config.Load(cfgPath, true)
	if err != nil {
		t.Fatal(err)
	}
	srv, err := New(cfg, "test-m4-script")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(srv.Close)
	if err := srv.Users().Add(m2User, m2Pass, cfg.Login.PasswordMinLength); err != nil {
		t.Fatal(err)
	}
	bindTestClientIP(t, srv)
	return srv, root, dataDir
}

func scriptTargetsViaHTTP(t *testing.T, srv *Server, layer string) (int, map[string]any) {
	t.Helper()
	rec := get(t, srv, "/api/jfrog/targets/expand?path="+url.QueryEscape(layer))
	if rec.Code != http.StatusOK {
		return rec.Code, nil
	}
	return rec.Code, decodeJSON(t, rec)
}

func TestM4ScriptTargetsUnsealedLayer(t *testing.T) {
	srv, _, _ := newM4ScriptServer(t)
	code, resp := scriptTargetsViaHTTP(t, srv, layerRelOf)
	if code != http.StatusOK {
		t.Fatalf("expand on unsealed layer = %d, want 200", code)
	}
	if resp["state"] != "unsealed" {
		t.Fatalf("state = %v, want unsealed", resp["state"])
	}
	if folders, _ := resp["folders"].([]any); len(folders) != 0 {
		t.Fatalf("folders = %v, want none before sealing", folders)
	}
	if legacy, _ := resp["legacy_sealed"].([]any); len(legacy) != 0 {
		t.Fatalf("legacy_sealed = %v, want none", legacy)
	}
}

func TestM4ScriptTargetsSealedLayer(t *testing.T) {
	srv, _, _ := newM4ScriptServer(t)
	cookie := login(t, srv)
	csrf := csrfFor(t, srv, cookie)
	sealLayerViaHTTP(t, srv, cookie, csrf, layerRelOf)

	code, resp := scriptTargetsViaHTTP(t, srv, layerRelOf)
	if code != http.StatusOK {
		t.Fatalf("expand on sealed layer = %d, want 200", code)
	}
	if resp["state"] != "sealed" {
		t.Fatalf("state = %v, want sealed", resp["state"])
	}
	// Default template = "<repo>/" (§1.3, no placeholders): the
	// folder name is appended straight onto the repository root.
	wantBase := "example-repo/"
	if resp["base_prefix"] != wantBase {
		t.Fatalf("base_prefix = %v, want %v", resp["base_prefix"], wantBase)
	}
	folders, _ := resp["folders"].([]any)
	if len(folders) != 2 {
		t.Fatalf("folders = %v, want the two version folders (root loose file excluded)", resp["folders"])
	}
	byName := map[string]map[string]any{}
	for _, f := range folders {
		m := f.(map[string]any)
		byName[m["name"].(string)] = m
	}
	v1 := byName["V1.0.0-demo"]
	if v1 == nil {
		t.Fatalf("folders missing V1.0.0-demo: %v", resp["folders"])
	}
	if v1["target_prefix"] != wantBase+"V1.0.0-demo/" {
		t.Fatalf("V1.0.0-demo target_prefix = %v", v1["target_prefix"])
	}
	// M5 (permPublic condition ②): the response
	// field set converged to the five ruled categories — the
	// per-folder file_count M4 originally asserted is
	// NOT among them and was removed; the backup script never
	// consumed it (it reads state / base_prefix / legacy_sealed /
	// name+target_prefix only).
	if _, ok := v1["file_count"]; ok {
		t.Fatalf("folder row still carries file_count after the M5 field convergence")
	}
	if v2 := byName["V2.0.0-demo"]; v2 == nil || v2["target_prefix"] != wantBase+"V2.0.0-demo/" {
		t.Fatalf("V2.0.0-demo row wrong: %v", byName["V2.0.0-demo"])
	}
}

func TestM4ScriptTargetsLegacySealListed(t *testing.T) {
	srv, _, _ := newM4ScriptServer(t)
	seedFolderSealV1(t, srv, versionRel)

	code, resp := scriptTargetsViaHTTP(t, srv, layerRelOf)
	if code != http.StatusOK {
		t.Fatalf("expand with legacy seal = %d, want 200", code)
	}
	if resp["state"] != "unsealed" {
		t.Fatalf("state = %v, want unsealed (legacy seals are not a layer seal)", resp["state"])
	}
	legacy, _ := resp["legacy_sealed"].([]any)
	if len(legacy) != 1 || legacy[0] != "V1.0.0-demo" {
		t.Fatalf("legacy_sealed = %v, want [V1.0.0-demo]", legacy)
	}
}

func TestM4ScriptTargetsRejectsNonLayer(t *testing.T) {
	srv, _, _ := newM4ScriptServer(t)
	rec := get(t, srv, "/api/jfrog/targets/expand?path="+url.QueryEscape(versionRel))
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("expand on a version folder = %d, want 400", rec.Code)
	}
	rec = get(t, srv, "/api/jfrog/targets/expand?path="+url.QueryEscape(batchDir+"/正式版本/不存在的层"))
	if rec.Code == http.StatusOK {
		t.Fatalf("expand on a missing layer = 200, want an error")
	}
}
