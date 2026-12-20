package web

import (
	"bytes"
	"crypto/sha256"
	"fmt"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// pollSealTask waits for an async seal/verify task (§3.5) to finish.
func pollSealTask(t *testing.T, srv *Server, cookie *http.Cookie, csrf, id string) map[string]any {
	t.Helper()
	for i := 0; i < 400; i++ {
		rec := authedReq(t, srv, "/api/seal/status", strings.NewReader(
			fmt.Sprintf(`{"task_id":%q}`, id)), cookie, writeHeaders(cookie, csrf))
		if rec.Code != http.StatusOK {
			t.Fatalf("task status = %d: %s", rec.Code, rec.Body.String())
		}
		m := decodeJSON(t, rec)
		if m["state"] != "running" {
			return m
		}
		time.Sleep(25 * time.Millisecond)
	}
	t.Fatal("seal task did not finish in time")
	return nil
}

// sealLayerViaHTTP seals the TYPE LAYER at rel (plan-0.8.0 §9:
// /api/seal takes the layer path) and asserts the task succeeds.
func sealLayerViaHTTP(t *testing.T, srv *Server, cookie *http.Cookie, csrf, rel string) map[string]any {
	t.Helper()
	rec := authedReq(t, srv, "/api/seal", strings.NewReader(
		fmt.Sprintf(`{"path":%q}`, rel)), cookie, writeHeaders(cookie, csrf))
	if rec.Code != http.StatusAccepted {
		t.Fatalf("seal start = %d: %s", rec.Code, rec.Body.String())
	}
	done := pollSealTask(t, srv, cookie, csrf, decodeJSON(t, rec)["task_id"].(string))
	if done["state"] != "done" {
		t.Fatalf("seal task = %v", done)
	}
	return done
}

// layerRelOf is the demo version's governing type layer.
const layerRelOf = "DEMO-演示项目/DEMO-BATCH-001/正式版本"

func TestSealFullChainHTTP(t *testing.T) {
	srv, root, _ := newM2Server(t, "")
	promoteTestAdmin(t, srv) // P1c-3a: delete/restore entries are admin-only
	cookie := login(t, srv)
	csrf := csrfFor(t, srv, cookie)
	layerAbs := filepath.Join(root, filepath.FromSlash(layerRelOf))

	// Manifest before sealing: X-Sealed is the real state now (false).
	rec := doReq(t, srv, http.MethodGet, "/api/manifest?path="+url.QueryEscape(layerRelOf), nil, nil)
	if rec.Code != http.StatusOK || rec.Header().Get("X-Sealed") != "false" {
		t.Fatalf("pre-seal manifest: code=%d X-Sealed=%q", rec.Code, rec.Header().Get("X-Sealed"))
	}

	done := sealLayerViaHTTP(t, srv, cookie, csrf, layerRelOf)
	if done["file_count"].(float64) < 1 {
		t.Fatalf("seal task = %v", done)
	}

	// The on-disk TOTAL manifest lives at the layer root and
	// verifies with the real sha256sum (T7).
	cmd := exec.Command("sha256sum", "-c", "SHA256SUMS.txt")
	cmd.Dir = layerAbs
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("sha256sum -c: %v\n%s", err, out)
	}
	// The manifest endpoint serves the authenticated total manifest
	// at the layer path.
	rec = doReq(t, srv, http.MethodGet, "/api/manifest?path="+url.QueryEscape(layerRelOf), nil, nil)
	if rec.Code != http.StatusOK || rec.Header().Get("X-Sealed") != "true" {
		t.Fatalf("sealed manifest: code=%d X-Sealed=%q", rec.Code, rec.Header().Get("X-Sealed"))
	}
	diskManifest, _ := os.ReadFile(filepath.Join(layerAbs, "SHA256SUMS.txt"))
	if rec.Body.String() != string(diskManifest) {
		t.Fatal("manifest endpoint did not serve the stored total manifest")
	}
	// /api/seal/layer-status returns the full state set (§9).
	rec = authedReq(t, srv, "/api/seal/layer-status", strings.NewReader(
		fmt.Sprintf(`{"path":%q}`, layerRelOf)), cookie, writeHeaders(cookie, csrf))
	st := decodeJSON(t, rec)
	if st["state"] != "sealed" || st["frozen"] != true || st["manifest_sha256"] == "" {
		t.Fatalf("layer-status = %v", st)
	}
	// History kept the seal event (§3).
	rec = authedReq(t, srv, "/api/seal/history", strings.NewReader(
		fmt.Sprintf(`{"path":%q}`, layerRelOf)), cookie, writeHeaders(cookie, csrf))
	hist := decodeJSON(t, rec)["history"].([]any)
	if len(hist) != 1 || hist[0].(map[string]any)["action"] != "seal" {
		t.Fatalf("history = %v", hist)
	}
	// /api/list: the layer's own listing reports sealed + layer
	// state; the version's listing reports sealed via its layer.
	rec = doReq(t, srv, http.MethodGet, "/api/list?path="+url.QueryEscape(layerRelOf), nil, nil)
	lj := decodeJSON(t, rec)
	if lj["sealed"] != true || lj["layer_state"] != "sealed" {
		t.Fatalf("layer list = %s", rec.Body.String())
	}
	rec = doReq(t, srv, http.MethodGet, "/api/list?path="+url.QueryEscape(versionRel), nil, nil)
	if decodeJSON(t, rec)["sealed"] != true {
		t.Fatalf("version list not sealed: %s", rec.Body.String())
	}
	// The browse page shows the sealed banner (anonymous view too).
	rec = doReq(t, srv, http.MethodGet, "/browse/"+escaped(versionRel), nil, nil)
	if !strings.Contains(rec.Body.String(), "已封版") {
		t.Fatal("browse page lacks the sealed banner")
	}

	// Writes into the sealed layer are refused: at the version root
	// and in a subdirectory alike.
	initBody := `{"target":%q,"size":1,"sha256":%q}`
	sha := strings.Repeat("0", 64)
	for _, target := range []string{versionRel + "/新文件.bin", versionRel + "/子目录/新文件.bin"} {
		rec := authedReq(t, srv, "/api/upload/init", strings.NewReader(
			fmt.Sprintf(initBody, target, sha)), cookie, writeHeaders(cookie, csrf))
		if rec.Code != http.StatusForbidden {
			t.Fatalf("init into sealed %q = %d, want 403: %s", target, rec.Code, rec.Body.String())
		}
	}
	// Redesign v2 D7 (replaces the §3 / S5-2 refusal): a version under
	// a plainly sealed layer is deletable in one step — the prepare
	// answers a clear preview with a token and the reseal note; the
	// delete itself runs 删除解封 → 回收区 → 重封 (redesign_sealed_delete_test).
	rec = authedReq(t, srv, "/api/delete/prepare", strings.NewReader(
		fmt.Sprintf(`{"path":%q}`, versionRel)), cookie, writeHeaders(cookie, csrf))
	if rec.Code != http.StatusOK {
		t.Fatalf("delete prepare on sealed = %d, want 200 with preview: %s", rec.Code, rec.Body.String())
	}
	prep := decodeJSON(t, rec)
	pv, _ := prep["preview"].(map[string]any)
	if blockers, _ := pv["blockers"].([]any); len(blockers) != 0 || prep["token"] == nil || pv["reseal_note"] == nil {
		t.Fatalf("sealed-layer version prepare must be clear with a token and reseal note: %v", prep)
	}
	// Unseal is layer-scoped and demands the typed LAYER name.
	rec = authedReq(t, srv, "/api/unseal", strings.NewReader(
		fmt.Sprintf(`{"path":%q,"confirm_name":"写错的名字"}`, layerRelOf)), cookie, writeHeaders(cookie, csrf))
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("unseal with wrong name = %d, want 400", rec.Code)
	}
	rec = authedReq(t, srv, "/api/unseal", strings.NewReader(
		fmt.Sprintf(`{"path":%q,"confirm_name":"正式版本"}`, layerRelOf)), cookie, writeHeaders(cookie, csrf))
	if rec.Code != http.StatusOK {
		t.Fatalf("unseal = %d: %s", rec.Code, rec.Body.String())
	}
	// P1c (v1.5): the default unseal is an append window — the
	// existing version stays locked, a new version folder is writable.
	rec = authedReq(t, srv, "/api/upload/init", strings.NewReader(
		fmt.Sprintf(initBody, versionRel+"/解封后.bin", sha)), cookie, writeHeaders(cookie, csrf))
	if rec.Code != http.StatusForbidden {
		t.Fatalf("init into a locked version after append unseal = %d, want 403: %s", rec.Code, rec.Body.String())
	}
	rec = authedReq(t, srv, "/api/upload/init", strings.NewReader(
		fmt.Sprintf(initBody, layerRelOf+"/V9.9.9-DEMO/解封后.bin", sha)), cookie, writeHeaders(cookie, csrf))
	if rec.Code != http.StatusOK {
		t.Fatalf("init into a new version after unseal = %d: %s", rec.Code, rec.Body.String())
	}
}

func TestVerifyCatchesTamperHTTP(t *testing.T) {
	srv, root, _ := newM2Server(t, "")
	cookie := login(t, srv)
	csrf := csrfFor(t, srv, cookie)
	sealLayerViaHTTP(t, srv, cookie, csrf, layerRelOf)

	// Tamper: rewrite a sealed file's content and roll its mtime back
	// (the §6.5 attack — verify recomputes in full, so it must bite).
	target := filepath.Join(root, filepath.FromSlash(versionRel), "说明.txt")
	fi, _ := os.Stat(target)
	if err := os.Chmod(target, 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(target, []byte("被动过手脚的内容\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.Chtimes(target, fi.ModTime(), fi.ModTime()); err != nil {
		t.Fatal(err)
	}
	rec := authedReq(t, srv, "/api/verify", strings.NewReader(
		fmt.Sprintf(`{"path":%q}`, layerRelOf)), cookie, writeHeaders(cookie, csrf))
	if rec.Code != http.StatusAccepted {
		t.Fatalf("verify start = %d: %s", rec.Code, rec.Body.String())
	}
	done := pollSealTask(t, srv, cookie, csrf, decodeJSON(t, rec)["task_id"].(string))
	if done["state"] != "done" {
		t.Fatalf("verify task = %v", done)
	}
	diff := done["diff"].(map[string]any)
	if diff["ok"] == true {
		t.Fatalf("verify missed the tamper: %v", diff)
	}
	// Layer diffs carry folder-prefixed paths (§1.8).
	changed, _ := diff["changed"].([]any)
	if len(changed) != 1 || changed[0] != "V1.0.0-demo/说明.txt" {
		t.Fatalf("diff.changed = %v", diff["changed"])
	}
	// The failed verify moved the layer into 封版异常 (§3): unseal is
	// refused until a clean verify (or a whole-layer unseal via the
	// abnormal exit — here: restore the file, verify clean).
	rec = authedReq(t, srv, "/api/seal/layer-status", strings.NewReader(
		fmt.Sprintf(`{"path":%q}`, layerRelOf)), cookie, writeHeaders(cookie, csrf))
	if got := decodeJSON(t, rec)["state"]; got != "abnormal" {
		t.Fatalf("layer state after failed verify = %v, want abnormal", got)
	}
	if err := os.WriteFile(target, []byte("虚构\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	rec = authedReq(t, srv, "/api/verify", strings.NewReader(
		fmt.Sprintf(`{"path":%q}`, layerRelOf)), cookie, writeHeaders(cookie, csrf))
	done = pollSealTask(t, srv, cookie, csrf, decodeJSON(t, rec)["task_id"].(string))
	if done["state"] != "done" || done["diff"].(map[string]any)["ok"] != true {
		t.Fatalf("recovery verify = %v", done)
	}
	rec = authedReq(t, srv, "/api/seal/layer-status", strings.NewReader(
		fmt.Sprintf(`{"path":%q}`, layerRelOf)), cookie, writeHeaders(cookie, csrf))
	if got := decodeJSON(t, rec)["state"]; got != "sealed" {
		t.Fatalf("layer state after clean verify = %v, want sealed", got)
	}
}

func TestManifestTamperAlarmsHTTP(t *testing.T) {
	srv, root, _ := newM2Server(t, "")
	cookie := login(t, srv)
	csrf := csrfFor(t, srv, cookie)
	sealLayerViaHTTP(t, srv, cookie, csrf, layerRelOf)

	// Forge the TOTAL manifest body at the layer root: the endpoint
	// must refuse to serve it (its hash no longer matches the
	// service-private record, §6.2).
	mp := filepath.Join(root, filepath.FromSlash(layerRelOf), "SHA256SUMS.txt")
	body, _ := os.ReadFile(mp)
	forged := "0" + string(body[1:])
	if body[0] == '0' {
		forged = "1" + string(body[1:])
	}
	if err := os.WriteFile(mp, []byte(forged), 0o644); err != nil {
		t.Fatal(err)
	}
	rec := doReq(t, srv, http.MethodGet, "/api/manifest?path="+url.QueryEscape(layerRelOf), nil, nil)
	if rec.Code != http.StatusConflict {
		t.Fatalf("tampered manifest fetch = %d, want 409: %s", rec.Code, rec.Body.String())
	}
}

func TestDeleteFlowHTTP(t *testing.T) {
	srv, root, dataDir := newM2Server(t, "")
	promoteTestAdmin(t, srv) // P1c-3a: delete/restore entries are admin-only
	cookie := login(t, srv)
	csrf := csrfFor(t, srv, cookie)

	prepare := func() (string, int) {
		rec := authedReq(t, srv, "/api/delete/prepare", strings.NewReader(
			fmt.Sprintf(`{"path":%q}`, versionRel)), cookie, writeHeaders(cookie, csrf))
		if rec.Code != http.StatusOK {
			return "", rec.Code
		}
		return decodeJSON(t, rec)["token"].(string), rec.Code
	}
	// Delete without a token → 403.
	rec := authedReq(t, srv, "/api/delete", strings.NewReader(
		fmt.Sprintf(`{"path":%q,"token":"bogus","confirm_name":"V1.0.0-demo","reason":"DEMO 删除原因"}`, versionRel)),
		cookie, writeHeaders(cookie, csrf))
	if rec.Code != http.StatusForbidden {
		t.Fatalf("delete with bogus token = %d, want 403", rec.Code)
	}
	// Token but wrong typed name → 400 (and the token is burned).
	tok, _ := prepare()
	rec = authedReq(t, srv, "/api/delete", strings.NewReader(
		fmt.Sprintf(`{"path":%q,"token":%q,"confirm_name":"错名","reason":"DEMO 删除原因"}`, versionRel, tok)),
		cookie, writeHeaders(cookie, csrf))
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("delete with wrong name = %d, want 400", rec.Code)
	}
	rec = authedReq(t, srv, "/api/delete", strings.NewReader(
		fmt.Sprintf(`{"path":%q,"token":%q,"confirm_name":"V1.0.0-demo","reason":"DEMO 删除原因"}`, versionRel, tok)),
		cookie, writeHeaders(cookie, csrf))
	if rec.Code != http.StatusForbidden {
		t.Fatalf("delete replaying burned token = %d, want 403", rec.Code)
	}
	// The full flow: fresh token + correct name → trashed, not erased.
	tok, _ = prepare()
	rec = authedReq(t, srv, "/api/delete", strings.NewReader(
		fmt.Sprintf(`{"path":%q,"token":%q,"confirm_name":"V1.0.0-demo","reason":"DEMO 删除原因"}`, versionRel, tok)),
		cookie, writeHeaders(cookie, csrf))
	if rec.Code != http.StatusOK {
		t.Fatalf("delete = %d: %s", rec.Code, rec.Body.String())
	}
	if _, err := os.Stat(filepath.Join(root, filepath.FromSlash(versionRel))); !os.IsNotExist(err) {
		t.Fatal("version directory still in storage root after delete")
	}
	trashed, _ := filepath.Glob(filepath.Join(dataDir, "trash", "*-del",
		filepath.FromSlash(versionRel), "说明.txt"))
	if len(trashed) != 1 {
		t.Fatalf("deleted version not found in trash: %v", trashed)
	}
	// The audit log records the deletion with the username (§6.3).
	logs, _ := filepath.Glob(filepath.Join(dataDir, "logs", "audit-*.log"))
	logData, _ := os.ReadFile(logs[0])
	if !strings.Contains(string(logData), "删除版本") || !strings.Contains(string(logData), m2User) {
		t.Fatalf("audit log missing delete record:\n%s", logData)
	}
	// Prepare on a non-version path is a protocol-level refusal (§4.4.8).
	rec = authedReq(t, srv, "/api/delete/prepare", strings.NewReader(
		`{"path":"DEMO-演示项目/DEMO-BATCH-001/正式版本"}`), cookie, writeHeaders(cookie, csrf))
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("delete prepare on level-3 path = %d, want 400", rec.Code)
	}
}

func TestSealGuardsAndDepthHTTP(t *testing.T) {
	srv, _, _ := newM2Server(t, "")
	// Unauthenticated → 401.
	rec := doReq(t, srv, http.MethodPost, "/api/seal", strings.NewReader(
		fmt.Sprintf(`{"path":%q}`, versionRel)), map[string]string{"Origin": "http://example.com"})
	if rec.Code != http.StatusUnauthorized {
		t.Fatalf("anonymous seal = %d, want 401", rec.Code)
	}
	cookie := login(t, srv)
	csrf := csrfFor(t, srv, cookie)
	// Logged in but no CSRF token → 403.
	rec = authedReq(t, srv, "/api/seal", strings.NewReader(
		fmt.Sprintf(`{"path":%q}`, versionRel)), cookie, map[string]string{"Origin": "http://example.com"})
	if rec.Code != http.StatusForbidden {
		t.Fatalf("seal without CSRF = %d, want 403", rec.Code)
	}
	// Wrong depths are refused at the protocol level; the level-4
	// path hits the REMOVED 0.7.0 endpoint semantics (§7: 400 with
	// directions), and deeper paths are not layers either.
	for _, p := range []string{"DEMO-演示项目", versionRel, versionRel + "/子目录"} {
		rec = authedReq(t, srv, "/api/seal", strings.NewReader(
			fmt.Sprintf(`{"path":%q}`, p)), cookie, writeHeaders(cookie, csrf))
		if rec.Code != http.StatusBadRequest {
			t.Fatalf("seal %q = %d, want 400", p, rec.Code)
		}
	}
	// Unseal at the removed level-4 endpoint → 400 as well.
	rec = authedReq(t, srv, "/api/unseal", strings.NewReader(
		fmt.Sprintf(`{"path":%q,"confirm_name":"V1.0.0-demo"}`, versionRel)), cookie, writeHeaders(cookie, csrf))
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("unseal level-4 = %d, want 400", rec.Code)
	}
	// Verify on a never-sealed layer → 409.
	rec = authedReq(t, srv, "/api/verify", strings.NewReader(
		fmt.Sprintf(`{"path":%q}`, layerRelOf)), cookie, writeHeaders(cookie, csrf))
	if rec.Code != http.StatusConflict {
		t.Fatalf("verify unsealed = %d, want 409", rec.Code)
	}
	// The level-3 path IS the seal target now: 202 + task done.
	done := sealLayerViaHTTP(t, srv, cookie, csrf, layerRelOf)
	if done["file_count"].(float64) < 1 {
		t.Fatalf("layer seal task = %v", done)
	}
}

func TestUploadCompleteAfterSealRejected(t *testing.T) {
	srv, _, _ := newM2Server(t, "")
	cookie := login(t, srv)
	csrf := csrfFor(t, srv, cookie)
	// Open a session and deliver its chunk BEFORE sealing (TOCTOU:
	// complete must re-check and refuse, §4.2/§6.3).
	content := []byte("封版前开始传的文件")
	sha := fmt.Sprintf("%x", sha256.Sum256(content))
	target := versionRel + "/在途文件.bin"
	rec := authedReq(t, srv, "/api/upload/init", strings.NewReader(
		fmt.Sprintf(`{"target":%q,"size":%d,"sha256":%q}`, target, len(content), sha)),
		cookie, writeHeaders(cookie, csrf))
	if rec.Code != http.StatusOK {
		t.Fatalf("init = %d: %s", rec.Code, rec.Body.String())
	}
	id := decodeJSON(t, rec)["upload_id"].(string)
	rec = authedReq(t, srv, fmt.Sprintf("/api/upload/chunk?id=%s&index=0", id),
		bytes.NewReader(content), cookie, writeHeaders(cookie, csrf))
	if rec.Code != http.StatusOK {
		t.Fatalf("chunk = %d: %s", rec.Code, rec.Body.String())
	}
	sealLayerViaHTTP(t, srv, cookie, csrf, layerRelOf)
	rec = authedReq(t, srv, "/api/upload/complete", strings.NewReader(
		fmt.Sprintf(`{"upload_id":%q}`, id)), cookie, writeHeaders(cookie, csrf))
	if rec.Code != http.StatusForbidden {
		t.Fatalf("complete after seal = %d, want 403: %s", rec.Code, rec.Body.String())
	}
}

func TestHashEndpointUsesCache(t *testing.T) {
	srv, root, _ := newM2Server(t, "")
	rel := versionRel + "/说明.txt"
	get := func() string {
		rec := doReq(t, srv, http.MethodGet, "/api/hash?path="+url.QueryEscape(rel), nil, nil)
		if rec.Code != http.StatusOK {
			t.Fatalf("hash = %d: %s", rec.Code, rec.Body.String())
		}
		return strings.TrimSpace(rec.Body.String())
	}
	first := get()
	second := get()
	if first != second || first == "" {
		t.Fatalf("hash unstable: %q vs %q", first, second)
	}
	if hits, _ := srv.HashCache().Stats(); hits < 1 {
		t.Fatalf("cache hits = %d, want >= 1", hits)
	}
	// Edit the file: the next lookup must recompute, not serve stale.
	abs := filepath.Join(root, filepath.FromSlash(rel))
	if err := os.WriteFile(abs, []byte("改过的内容\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if third := get(); third == first {
		t.Fatal("hash endpoint served a stale cached hash after edit")
	}
}
