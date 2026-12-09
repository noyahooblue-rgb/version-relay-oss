package web

// Stage 1d web tests (plan-0.7.0 §8): T6 (invalid subfolder over
// HTTP), T10 (settings: web ↔ CLI-store round-trip, restart
// persistence, unauthenticated refusal, audit line), T11 (preview
// vs real Start byte-identical prefixes), plus the settings page
// route and browse-page entry links (§3.2).

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"version-relay/internal/config"
	"version-relay/internal/jfrog"
)

func targetsGet(t *testing.T, srv *Server, cookie *http.Cookie, csrf string) map[string]any {
	t.Helper()
	rec := authedReq(t, srv, "/api/jfrog/targets/get", strings.NewReader(`{}`), cookie, writeHeaders(cookie, csrf))
	if rec.Code != http.StatusOK {
		t.Fatalf("targets get = %d: %s", rec.Code, rec.Body.String())
	}
	return decodeJSON(t, rec)
}

func targetsSet(t *testing.T, srv *Server, cookie *http.Cookie, csrf, body string) *httptest.ResponseRecorder {
	t.Helper()
	return authedReq(t, srv, "/api/jfrog/targets/set", strings.NewReader(body), cookie, writeHeaders(cookie, csrf))
}

func TestStage1dSettingsPageAndGuards(t *testing.T) {
	srv, _, _ := newM4Server(t)

	// Unauthenticated: settings page redirects to login; the API
	// trio is refused by guardWrite (401).
	rec := doReq(t, srv, http.MethodGet, "/settings/jfrog", nil, nil)
	if rec.Code != http.StatusFound || !strings.Contains(rec.Header().Get("Location"), "/login") {
		t.Fatalf("unauthenticated settings page = %d loc=%q, want redirect to login", rec.Code, rec.Header().Get("Location"))
	}
	for _, p := range []string{"/api/jfrog/targets/get", "/api/jfrog/targets/set", "/api/jfrog/targets/preview"} {
		rec := doReq(t, srv, http.MethodPost, p, strings.NewReader(`{}`),
			map[string]string{"Origin": "http://example.com"})
		if rec.Code != http.StatusUnauthorized {
			t.Fatalf("unauthenticated %s = %d, want 401", p, rec.Code)
		}
	}

	cookie := login(t, srv)
	csrf := csrfFor(t, srv, cookie)

	// Settings page renders for a logged-in user, with the §3.2
	// fixed hints.
	rec = doReq(t, srv, http.MethodGet, "/settings/jfrog", nil,
		map[string]string{"Cookie": cookie.Name + "=" + cookie.Value})
	if rec.Code != http.StatusOK {
		t.Fatalf("settings page = %d", rec.Code)
	}
	body := rec.Body.String()
	for _, want := range []string{
		"JFrog 仓库路径", "vr-test-repo/",
		"默认路径不含 {类型} 时，正式版本与功能版本若版本文件夹同名会落到同一目录，靠预检拦截兜底",
		"按当前设置，正式版本和功能版本都上传到 vr-test-repo/〈版本文件夹名〉/",
		// 0.8.2 UI g2: the old actionbar sentence moved into the
		// prototype banner (same meaning, new wording); the exact
		// old sentence now renders only in the non-admin actionbar.
		"修改只影响之后发起的上传。JFrog 上已有的文件",
		"已上传的历史记录仍按当时路径显示，进行中的任务继续用它发起时的路径",
		"出厂默认（未修改）",
	} {
		if !strings.Contains(body, want) {
			t.Fatalf("settings page missing %q", want)
		}
	}
	// Browse top bar (logged in) links to the settings page.
	rec = doReq(t, srv, http.MethodGet, "/browse/", nil,
		map[string]string{"Cookie": cookie.Name + "=" + cookie.Value})
	if !strings.Contains(rec.Body.String(), `href="/settings/jfrog"`) ||
		!strings.Contains(rec.Body.String(), "JFrog 仓库路径") {
		t.Fatal("browse top bar lacks the JFrog 仓库路径 link")
	}
	// The version page's JFrog panel links there too.
	seedFolderSealV1(t, srv, versionRel)
	rec = doReq(t, srv, http.MethodGet, "/browse/"+escaped(versionRel), nil,
		map[string]string{"Cookie": cookie.Name + "=" + cookie.Value})
	if !strings.Contains(rec.Body.String(), `href="/settings/jfrog"`) {
		t.Fatal("version page JFrog panel lacks the settings link")
	}
	// targets/get shows the synthesized factory default.
	got := targetsGet(t, srv, cookie, csrf)
	if got["default"] != "vr-test-repo/" || got["updated_by"] != "出厂默认（未修改）" || got["revision"].(float64) != 0 {
		t.Fatalf("factory targets view = %v", got)
	}
}

// T10: web set → fresh store read (the CLI's read path) sees the
// same value; a CLI-side store write → web get sees it; the value
// survives a "restart" (a brand-new TargetStore over the same
// data_dir, which is exactly what service startup constructs); the
// web change leaves exactly the §3.4 audit line.
func TestT10SettingsRoundTripAndAudit(t *testing.T) {
	srv, _, dataDir := newM4Server(t)
	cookie := login(t, srv)
	csrf := csrfFor(t, srv, cookie)

	// {版本号} is refused over the web surface with its special text.
	rec := targetsSet(t, srv, cookie, csrf, `{"default":"vr-test-repo/{版本号}/","revision":0}`)
	if rec.Code != http.StatusBadRequest || !strings.Contains(rec.Body.String(), "版本文件夹名会自动追加为目标路径的最后一层") {
		t.Fatalf("set with {版本号} = %d: %s", rec.Code, rec.Body.String())
	}

	// Web save: change default + set the formal override.
	rec = targetsSet(t, srv, cookie, csrf,
		`{"default":"vr-test-repo/{批次}/","formal_override":"vr-test-repo/formal/","revision":0}`)
	if rec.Code != http.StatusOK {
		t.Fatalf("web targets set = %d: %s", rec.Code, rec.Body.String())
	}
	saved := decodeJSON(t, rec)
	if saved["default"] != "vr-test-repo/{批次}/" || saved["formal_override"] != "vr-test-repo/formal/" ||
		saved["updated_by"] != m2User || saved["updated_via"] != "web" || saved["revision"].(float64) != 1 {
		t.Fatalf("saved view = %v", saved)
	}

	// CLI read path: a fresh TargetStore over the same data_dir
	// (what `jfrog-target show` and a restarted service construct).
	fresh := jfrog.NewTargetStore(dataDir, "vr-test-repo")
	cur, err := fresh.Get()
	if err != nil {
		t.Fatal(err)
	}
	if cur.Default != "vr-test-repo/{批次}/" || cur.FormalOverride != "vr-test-repo/formal/" || cur.Revision != 1 {
		t.Fatalf("fresh store after web set = %+v", cur)
	}

	// CLI write path → web get reads the same value.
	next := cur
	next.FuncOverride = "vr-test-repo/func-{类型}/"
	if _, _, err := fresh.Save(next, cur.Revision, "cli:tester", "cli"); err != nil {
		t.Fatal(err)
	}
	got := targetsGet(t, srv, cookie, csrf)
	if got["func_override"] != "vr-test-repo/func-{类型}/" || got["updated_by"] != "cli:tester" ||
		got["updated_via"] != "cli" || got["revision"].(float64) != 2 {
		t.Fatalf("web get after CLI-side save = %v", got)
	}

	// Stale revision from the web side → 409, nothing overwritten.
	rec = targetsSet(t, srv, cookie, csrf, `{"default":"vr-test-repo/other/","revision":0}`)
	if rec.Code != http.StatusConflict || !strings.Contains(rec.Body.String(), "已被他人修改") {
		t.Fatalf("stale-revision set = %d: %s", rec.Code, rec.Body.String())
	}

	// Audit: exactly one line for the web save, carrying user, IP,
	// timestamp and both changed items' old → new values.
	auditPath := filepath.Join(dataDir, "logs", "audit-"+time.Now().Format("2006-01-02")+".log")
	data, err := os.ReadFile(auditPath)
	if err != nil {
		t.Fatal(err)
	}
	var hits []string
	for _, line := range strings.Split(string(data), "\n") {
		if strings.Contains(line, "JFrog 目标路径设置") {
			hits = append(hits, line)
		}
	}
	if len(hits) != 1 {
		t.Fatalf("audit lines for the settings change = %d, want 1: %v", len(hits), hits)
	}
	line := hits[0]
	// S8-1: the line is a JSON record — the
	// timestamp, login, IP, action and object are fields now,
	// asserted structurally (the old RFC3339 text prefix is
	// gone by design).
	var arec struct {
		Time   string `json:"time"`
		Login  string `json:"login"`
		IP     string `json:"ip"`
		Action string `json:"action"`
		Object string `json:"object"`
		Result string `json:"result"`
	}
	if err := json.Unmarshal([]byte(line), &arec); err != nil {
		t.Fatalf("settings audit line is not JSON: %v: %q", err, line)
	}
	if _, err := time.Parse(time.RFC3339, arec.Time); err != nil {
		t.Fatalf("audit record time is not RFC3339: %q", arec.Time)
	}
	if arec.Login != m2User || arec.IP != "192.0.2.1" ||
		arec.Action != "JFrog 目标路径设置" || arec.Object != "-" {
		t.Fatalf("audit record fields = %+v", arec)
	}
	for _, want := range []string{
		"默认路径: vr-test-repo/ → vr-test-repo/{批次}/",
		"正式版本单独设置: （空） → vr-test-repo/formal/",
	} {
		if !strings.Contains(arec.Result, want) {
			t.Fatalf("audit result missing %q: %q", want, arec.Result)
		}
	}
	if strings.Contains(line, "功能版本单独设置") {
		t.Fatalf("audit line records an unchanged item: %q", line)
	}
}

// T11: preview's expansion for the example batch is byte-identical
// to the target prefix the real Start persists on the task.
func TestFB5T11PreviewMatchesStart(t *testing.T) {
	srv, _, _ := newM4Server(t)
	cookie := login(t, srv)
	csrf := csrfFor(t, srv, cookie)
	seedLayerSeal(t, srv, layerRelOf)

	rec := targetsSet(t, srv, cookie, csrf, `{"default":"vr-test-repo/{批次}/{类型}/","revision":0}`)
	if rec.Code != http.StatusOK {
		t.Fatalf("set = %d: %s", rec.Code, rec.Body.String())
	}
	rec = authedReq(t, srv, "/api/jfrog/targets/preview", strings.NewReader(
		`{"default":"vr-test-repo/{批次}/{类型}/","batch":"DEMO-BATCH-001"}`), cookie, writeHeaders(cookie, csrf))
	if rec.Code != http.StatusOK {
		t.Fatalf("preview = %d: %s", rec.Code, rec.Body.String())
	}
	preview := decodeJSON(t, rec)
	formal := preview["formal"].(map[string]any)
	if formal["base_prefix"] != "vr-test-repo/DEMO-BATCH-001/正式版本/" ||
		formal["sample_path"] != "vr-test-repo/DEMO-BATCH-001/正式版本/V1.2.0A/" {
		t.Fatalf("preview formal = %v", formal)
	}
	fn := preview["func"].(map[string]any)
	if fn["base_prefix"] != "vr-test-repo/DEMO-BATCH-001/功能版本/" {
		t.Fatalf("preview func = %v", fn)
	}
	// An invalid template in preview is refused with its message.
	rec = authedReq(t, srv, "/api/jfrog/targets/preview", strings.NewReader(
		`{"default":"vr-test-repo/{版本号}/","batch":"DEMO-BATCH-001"}`), cookie, writeHeaders(cookie, csrf))
	if rec.Code != http.StatusBadRequest || !strings.Contains(rec.Body.String(), "不能再写 {版本号}") {
		t.Fatalf("preview with {版本号} = %d: %s", rec.Code, rec.Body.String())
	}

	// Real Start: the persisted task target and subfolder prefix
	// match the preview byte for byte.
	rec = authedReq(t, srv, "/api/jfrog/upload", strings.NewReader(
		fmt.Sprintf(`{"path":%q,"plan_digest":%q}`, layerRelOf, jfrogDigest(t, srv, layerRelOf))), cookie, writeHeaders(cookie, csrf))
	if rec.Code != http.StatusAccepted {
		t.Fatalf("upload start = %d: %s", rec.Code, rec.Body.String())
	}
	done := pollJFrogTask(t, srv, cookie, csrf, decodeJSON(t, rec)["task_id"].(string))
	if done["state"] != "done" {
		t.Fatalf("task = %v", done)
	}
	if done["target"] != formal["base_prefix"] {
		t.Fatalf("task target = %q, preview base = %q", done["target"], formal["base_prefix"])
	}
	// The folder's target prefix is the preview base + folder name;
	// the preview's sample_path shows the same construction with
	// its sample folder name.
	if formal["sample_path"] != formal["base_prefix"].(string)+"V1.2.0A/" {
		t.Fatalf("preview sample = %v", formal["sample_path"])
	}
	folders := done["folders"].([]any)
	found := false
	for _, s := range folders {
		m := s.(map[string]any)
		if m["name"] == "V1.0.0-demo" {
			found = true
			if m["target_prefix"] != formal["base_prefix"].(string)+"V1.0.0-demo/" {
				t.Fatalf("folder prefix = %q, want preview base + folder name", m["target_prefix"])
			}
		}
	}
	if !found {
		t.Fatalf("task folders = %v", folders)
	}
}

// ---------- T6 (web layer) ----------

// newStage1dServer is newM4Server with three version folders in
// the layer: one whose name carries a JFrog-forbidden space, one
// with a Chinese name (legal, yellow warning), one plain.
func newStage1dServer(t *testing.T) (*Server, string, string) {
	t.Helper()
	t.Setenv("JFROG_STUB_STATE", filepath.Join(t.TempDir(), "stub-state.json"))
	root := t.TempDir()
	dataDir := t.TempDir()
	verDir := filepath.Join(root, filepath.FromSlash(layerRelOf))
	files := map[string]string{
		"V1.2.0A/app.bin": "fake-app-binary\n",
		"bad name/x.bin":  "bad\n",
		"中文组/y.bin":       "cn\n",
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
	srv, err := New(cfg, "test-1d")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(srv.Close)
	if err := srv.Users().Add(m2User, m2Pass, cfg.Login.PasswordMinLength); err != nil {
		t.Fatal(err)
	}
	bindTestClientIP(t, srv)
	promoteTestAdmin(t, srv)
	return srv, root, dataDir
}

func TestT6InvalidSubfolderWebLayer(t *testing.T) {
	srv, _, _ := newStage1dServer(t)
	cookie := login(t, srv)
	csrf := csrfFor(t, srv, cookie)
	seedLayerSeal(t, srv, layerRelOf)

	rec := authedReq(t, srv, "/api/jfrog/plan", strings.NewReader(
		fmt.Sprintf(`{"path":%q}`, layerRelOf)), cookie, writeHeaders(cookie, csrf))
	if rec.Code != http.StatusOK {
		t.Fatalf("plan = %d: %s", rec.Code, rec.Body.String())
	}
	plan := decodeJSON(t, rec)
	byName := map[string]map[string]any{}
	for _, s := range plan["folders"].([]any) {
		m := s.(map[string]any)
		byName[m["name"].(string)] = m
	}
	bad := byName["bad name"]
	if bad == nil || bad["valid"] != false || !strings.Contains(bad["invalid_reason"].(string), "JFrog") {
		t.Fatalf("plan row for 'bad name' = %v, want invalid naming JFrog characters", bad)
	}
	cn := byName["中文组"]
	if cn == nil || cn["valid"] != true || cn["warn"] == nil || cn["warn"].(string) == "" {
		t.Fatalf("plan row for Chinese name = %v, want valid with warning", cn)
	}

	// Start force-feeding the invalid folder is refused, naming it.
	rec = authedReq(t, srv, "/api/jfrog/upload", strings.NewReader(
		fmt.Sprintf(`{"path":%q,"folders":["bad name"],"plan_digest":%q}`, layerRelOf, plan["plan_digest"])), cookie, writeHeaders(cookie, csrf))
	if rec.Code != http.StatusBadRequest || !strings.Contains(rec.Body.String(), "bad name") {
		t.Fatalf("start with invalid folder = %d: %s", rec.Code, rec.Body.String())
	}
}
