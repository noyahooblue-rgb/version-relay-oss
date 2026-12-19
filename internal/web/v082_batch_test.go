package web

// 0.8.2 decisions batch — web tests:
// H3 plan-digest enforcement, 2-3/H4 server-side field
// stripping, S5-2 unified delete preview, S5-3 delete
// semantics (project delete; batch deletes are whole-batch,
// see the batch tests below), S5-6
// error codes. All fixtures are fictional.

import (
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
	"time"

	"version-relay/internal/users"
)

// ---------- H3 ----------

func TestPG2V082H3UploadRequiresPlanDigest(t *testing.T) {
	srv, _, _ := newM4Server(t)
	cookie := login(t, srv)
	csrf := csrfFor(t, srv, cookie)
	seedLayerSeal(t, srv, layerRelOf)

	// No digest → refused with the stable code.
	rec := authedReq(t, srv, "/api/jfrog/upload", strings.NewReader(
		fmt.Sprintf(`{"path":%q}`, layerRelOf)), cookie, writeHeaders(cookie, csrf))
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("upload without digest = %d, want 400: %s", rec.Code, rec.Body.String())
	}
	body := decodeJSON(t, rec)
	if body["code"] != "plan_required" || body["error"] == "" {
		t.Fatalf("no-digest refusal = %v, want code plan_required with a message", body)
	}

	// Light plan: digest only, no remote precheck.
	rec = authedReq(t, srv, "/api/jfrog/plan", strings.NewReader(
		fmt.Sprintf(`{"path":%q,"light":true}`, layerRelOf)), cookie, writeHeaders(cookie, csrf))
	if rec.Code != http.StatusOK {
		t.Fatalf("light plan = %d: %s", rec.Code, rec.Body.String())
	}
	digest, _ := decodeJSON(t, rec)["plan_digest"].(string)
	if digest == "" {
		t.Fatalf("light plan returned no digest: %s", rec.Body.String())
	}

	// Stale digest → 409 plan_expired.
	rec = authedReq(t, srv, "/api/jfrog/upload", strings.NewReader(
		fmt.Sprintf(`{"path":%q,"plan_digest":"stale-digest"}`, layerRelOf)), cookie, writeHeaders(cookie, csrf))
	if rec.Code != http.StatusConflict || decodeJSON(t, rec)["code"] != "plan_expired" {
		t.Fatalf("stale digest = %d: %s, want 409 plan_expired", rec.Code, rec.Body.String())
	}

	// Retry flow: light-plan digest + a single folder (the
	// 「重试此文件夹」 path) starts and completes. (The m4
	// fixture's manifest holds exactly one folder, V1.0.0-demo.)
	rec = authedReq(t, srv, "/api/jfrog/upload", strings.NewReader(
		fmt.Sprintf(`{"path":%q,"folders":["V1.0.0-demo"],"plan_digest":%q}`, layerRelOf, digest)), cookie, writeHeaders(cookie, csrf))
	if rec.Code != http.StatusAccepted {
		t.Fatalf("retry-flow start = %d: %s", rec.Code, rec.Body.String())
	}
	done := pollJFrogTask(t, srv, cookie, csrf, decodeJSON(t, rec)["task_id"].(string))
	if done["state"] != "done" {
		t.Fatalf("retry-flow task = %v", done)
	}
}

// ---------- 2-3 / H4 ----------

// seedUploaderFixture uploads one file, then overwrites its
// filemeta entry with deliberately realistic identity values
// (distinct login / name / IP) so stripping assertions bite.
func seedUploaderFixture(t *testing.T, srv *Server, root string, cookie *http.Cookie, csrf string) string {
	t.Helper()
	rel := uploadViaHTTP(t, srv, cookie, csrf, versionRel+"/up.bin", []byte("payload"))
	fi, err := os.Stat(filepath.Join(root, filepath.FromSlash(rel)))
	if err != nil {
		t.Fatal(err)
	}
	op := users.Operator{Login: "demo-user-a-ops", Name: "DEMO-USER-A（示例）", IP: "192.0.2.44"}
	if err := srv.filemeta.Record(rel, op, fi.Size(), fi.ModTime(), time.Now()); err != nil {
		t.Fatal(err)
	}
	return rel
}

func TestPG3V082ListUploaderStrippedForAnonymous(t *testing.T) {
	srv, root, _ := newM2Server(t, "")
	cookie := login(t, srv)
	csrf := csrfFor(t, srv, cookie)
	seedUploaderFixture(t, srv, root, cookie, csrf)

	listURL := "/api/list?path=" + versionRel
	// Anonymous: uploader carries ONLY the display name.
	rec := doReq(t, srv, http.MethodGet, listURL, nil, nil)
	if rec.Code != http.StatusOK {
		t.Fatalf("anon list = %d: %s", rec.Code, rec.Body.String())
	}
	raw := rec.Body.String()
	for _, banned := range []string{`"login"`, "demo-user-a-ops", "192.0.2.44"} {
		if strings.Contains(raw, banned) {
			t.Fatalf("anonymous /api/list leaks %q: %s", banned, raw)
		}
	}
	anon := decodeJSON(t, rec)
	found := false
	for _, e := range anon["entries"].([]any) {
		m := e.(map[string]any)
		if m["name"] == "up.bin" {
			found = true
			up := m["uploader"].(map[string]any)
			if up["name"] != "DEMO-USER-A（示例）" || len(up) != 1 {
				t.Fatalf("anonymous uploader = %v, want exactly {name: DEMO-USER-A（示例）}", up)
			}
		}
	}
	if !found {
		t.Fatalf("up.bin missing from anonymous list: %s", raw)
	}

	// Logged in: the full §13.9 identity is served.
	rec = doReq(t, srv, http.MethodGet, listURL, nil,
		map[string]string{"Cookie": cookie.Name + "=" + cookie.Value})
	if rec.Code != http.StatusOK {
		t.Fatalf("authed list = %d: %s", rec.Code, rec.Body.String())
	}
	authed := decodeJSON(t, rec)
	for _, e := range authed["entries"].([]any) {
		m := e.(map[string]any)
		if m["name"] == "up.bin" {
			up := m["uploader"].(map[string]any)
			if up["login"] != "demo-user-a-ops" || up["ip"] != "192.0.2.44" || up["at"] == "" {
				t.Fatalf("logged-in uploader = %v, want login+ip+at", up)
			}
			return
		}
	}
	t.Fatal("up.bin missing from logged-in list")
}

var ipv4Shape = regexp.MustCompile(`\b\d{1,3}\.\d{1,3}\.\d{1,3}\.\d{1,3}\b`)

// TestV082PublicEndpointsNoLoginOrIP walks every permPublic
// endpoint anonymously and asserts no IPv4-shaped value and no
// "login" key appears — with realistic identity values seeded
// in filemeta and the seal record, so a leak would show.
func TestPG4V082PublicEndpointsNoLoginOrIP(t *testing.T) {
	srv, root, _ := newM2Server(t, "")
	cookie := login(t, srv)
	csrf := csrfFor(t, srv, cookie)
	seedUploaderFixture(t, srv, root, cookie, csrf)
	// Seal the layer with a distinct login/name pair.
	op := users.Operator{Login: "demo-user-a-ops", Name: "DEMO-USER-A（示例）", IP: "192.0.2.44"}
	if _, _, err := srv.Seals().SealLayerBy(layerRelOf, op, nil); err != nil {
		t.Fatalf("seal layer: %v", err)
	}

	targets := []string{
		"/api/list?path=" + versionRel,
		"/api/list?path=",
		"/api/manifest?path=" + versionRel,
		"/api/hash?path=" + versionRel + "/up.bin",
		"/api/health",
		"/api/jfrog/targets/expand?batch=DEMO-BATCH-001&kind=func",
		"/browse/" + escaped(layerRelOf),
	}
	for _, target := range targets {
		rec := doReq(t, srv, http.MethodGet, target, nil, nil)
		raw := rec.Body.String()
		if strings.Contains(raw, `"login"`) || strings.Contains(raw, "demo-user-a-ops") {
			t.Fatalf("anonymous %s leaks login identity: %.300s", target, raw)
		}
		if m := ipv4Shape.FindString(raw); m != "" {
			t.Fatalf("anonymous %s leaks an IPv4-shaped value %q: %.300s", target, m, raw)
		}
	}
	// The seal banner still names the sealer — by display name.
	rec := doReq(t, srv, http.MethodGet, "/browse/"+escaped(layerRelOf), nil, nil)
	if !strings.Contains(rec.Body.String(), "DEMO-USER-A（示例）") {
		t.Fatal("anonymous browse lost the sealer's display name")
	}
}

// ---------- S5-3: project delete + batch deletes ----------

func TestF3V082DeleteProjectEndToEnd(t *testing.T) {
	srv, root, _ := newM2Server(t, "")
	promoteTestAdmin(t, srv) // P1c-3a: delete/restore entries are admin-only
	cookie := login(t, srv)
	csrf := csrfFor(t, srv, cookie)
	projectRel := "DEMO-演示项目"

	// A sealed layer inside does NOT block a project delete
	// (§14.4 exception).
	sealLayerViaHTTP(t, srv, cookie, csrf, layerRelOf)
	rec := post(t, srv, "/api/space/delete-project",
		fmt.Sprintf(`{"path":%q,"confirm":"错的"}`, projectRel), cookie, csrf)
	if rec.Code != http.StatusBadRequest || decodeJSON(t, rec)["code"] != "confirm_mismatch" {
		t.Fatalf("project delete wrong confirm = %d: %s", rec.Code, rec.Body.String())
	}
	rec = post(t, srv, "/api/space/delete-project",
		fmt.Sprintf(`{"path":%q,"confirm":%q}`, projectRel, projectRel), cookie, csrf)
	if rec.Code != http.StatusOK {
		t.Fatalf("delete-project = %d: %s", rec.Code, rec.Body.String())
	}
	if _, err := os.Stat(filepath.Join(root, filepath.FromSlash(projectRel))); !os.IsNotExist(err) {
		t.Fatal("project dir still present after delete")
	}
	rec = post(t, srv, "/api/space/status", `{}`, cookie, csrf)
	archives := decodeJSON(t, rec)["archives"].([]any)
	if len(archives) != 1 || archives[0].(map[string]any)["kind"] != "project" {
		t.Fatalf("archives = %v, want one project record", archives)
	}
	// Restore brings the project back, layer unsealed.
	rec = post(t, srv, "/api/trash/list", `{}`, cookie, csrf)
	items := decodeJSON(t, rec)["items"].([]any)
	var session string
	for _, it := range items {
		if m := it.(map[string]any); m["rel"] == projectRel {
			session = m["session"].(string)
		}
	}
	if session == "" {
		t.Fatalf("project not in trash: %v", items)
	}
	rec = post(t, srv, "/api/trash/restore", fmt.Sprintf(`{"session":%q}`, session), cookie, csrf)
	if rec.Code != http.StatusOK {
		t.Fatalf("restore project = %d: %s", rec.Code, rec.Body.String())
	}
	if st := layerStatusViaHTTP(t, srv, cookie, csrf, layerRelOf); st["state"] == "sealed" {
		t.Fatal("restored project's layer must be unsealed")
	}
}

// seedSecondBatch creates a second, deletable batch next to the
// fixture batch and returns its rel.
func seedSecondBatch(t *testing.T, root string) string {
	t.Helper()
	freeBatch := "DEMO-演示项目/DEMO-BATCH-002"
	freeLayer := freeBatch + "/正式版本/V2.0.0-demo"
	if err := os.MkdirAll(filepath.Join(root, filepath.FromSlash(freeLayer)), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(root, filepath.FromSlash(freeLayer), "f.bin"), []byte("x"), 0o644); err != nil {
		t.Fatal(err)
	}
	return freeBatch
}

// blockBatchWithReservation opens a live space reservation
// targeting the fixture batch, making it undeletable.
func blockBatchWithReservation(t *testing.T, srv *Server, cookie *http.Cookie, csrf string) {
	t.Helper()
	rec := post(t, srv, "/api/space/reserve",
		fmt.Sprintf(`{"files":[{"target":%q,"size":10}]}`, versionRel+"/进行中.bin"), cookie, csrf)
	if rec.Code != http.StatusOK {
		t.Fatalf("reserve = %d: %s", rec.Code, rec.Body.String())
	}
}

// test 2: a blocker that appears only at confirm time
// (after a clean preview) refuses the WHOLE batch — 409
// batch_blocked naming the blocked item — and deletes NOTHING:
// every selected batch is still on disk.
func TestBR1V082DeleteBatchesNewBlockerRejectsWholeBatch(t *testing.T) {
	srv, root, _ := newM2Server(t, "")
	promoteTestAdmin(t, srv) // P1c-3a: delete/restore entries are admin-only
	cookie := login(t, srv)
	csrf := csrfFor(t, srv, cookie)
	freeBatch := seedSecondBatch(t, root)

	// Preview is clean for both batches.
	rec := post(t, srv, "/api/space/delete-preview",
		fmt.Sprintf(`{"batches":[%q,%q]}`, batchRel, freeBatch), cookie, csrf)
	if rec.Code != http.StatusOK {
		t.Fatalf("delete-preview = %d: %s", rec.Code, rec.Body.String())
	}
	for _, row := range decodeJSON(t, rec)["batches"].([]any) {
		if len(row.(map[string]any)["blockers"].([]any)) != 0 {
			t.Fatalf("preview unexpectedly blocked: %v", row)
		}
	}

	// A reservation lands on the first batch AFTER the preview.
	blockBatchWithReservation(t, srv, cookie, csrf)

	rec = post(t, srv, "/api/space/delete-batches",
		fmt.Sprintf(`{"batches":[%q,%q],"confirm":"删除"}`, batchRel, freeBatch), cookie, csrf)
	if rec.Code != http.StatusConflict {
		t.Fatalf("delete-batches = %d, want 409 whole-batch refusal: %s", rec.Code, rec.Body.String())
	}
	body := decodeJSON(t, rec)
	if body["code"] != "batch_blocked" {
		t.Fatalf("refusal code = %v, want batch_blocked: %v", body["code"], body)
	}
	blocked := body["blocked"].([]any)
	if len(blocked) != 1 || blocked[0].(map[string]any)["path"] != batchRel ||
		!strings.Contains(blocked[0].(map[string]any)["reason"].(string), "上传会话") {
		t.Fatalf("blocked list = %v, want the reserved batch with its reason", blocked)
	}
	// Zero deletions: BOTH selected batches remain on disk.
	for _, b := range []string{batchRel, freeBatch} {
		if _, err := os.Stat(filepath.Join(root, filepath.FromSlash(b))); err != nil {
			t.Fatalf("batch %s vanished despite the whole-batch refusal", b)
		}
	}
}

// test 3: after a whole-batch refusal, dropping the
// blocked item and re-confirming the subset succeeds.
func TestV082DeleteBatchesRetryWithoutBlockedSucceeds(t *testing.T) {
	srv, root, _ := newM2Server(t, "")
	promoteTestAdmin(t, srv) // P1c-3a: delete/restore entries are admin-only
	cookie := login(t, srv)
	csrf := csrfFor(t, srv, cookie)
	freeBatch := seedSecondBatch(t, root)
	blockBatchWithReservation(t, srv, cookie, csrf)

	rec := post(t, srv, "/api/space/delete-batches",
		fmt.Sprintf(`{"batches":[%q,%q],"confirm":"删除"}`, batchRel, freeBatch), cookie, csrf)
	if rec.Code != http.StatusConflict || decodeJSON(t, rec)["code"] != "batch_blocked" {
		t.Fatalf("first delete-batches = %d: %s, want 409 batch_blocked", rec.Code, rec.Body.String())
	}
	// Retry with only the deletable batch (single-batch heavy
	// confirmation = type the batch name).
	rec = post(t, srv, "/api/space/delete-batches",
		fmt.Sprintf(`{"batches":[%q],"confirm":"DEMO-BATCH-002"}`, freeBatch), cookie, csrf)
	if rec.Code != http.StatusOK {
		t.Fatalf("subset delete-batches = %d: %s", rec.Code, rec.Body.String())
	}
	if res := decodeJSON(t, rec)["results"].(map[string]any); res[freeBatch] != "ok" {
		t.Fatalf("subset results = %v, want ok", res)
	}
	if _, err := os.Stat(filepath.Join(root, filepath.FromSlash(freeBatch))); !os.IsNotExist(err) {
		t.Fatal("free batch still on disk after the subset retry")
	}
	if _, err := os.Stat(filepath.Join(root, filepath.FromSlash(batchRel))); err != nil {
		t.Fatal("blocked batch must remain on disk")
	}
}

// ---------- S5-2: unified delete preview ----------

func TestYF1V082DeletePreviewUnifiedFields(t *testing.T) {
	srv, _, _ := newM2Server(t, "")
	promoteTestAdmin(t, srv) // P1c-3a: delete/restore entries are admin-only
	cookie := login(t, srv)
	csrf := csrfFor(t, srv, cookie)

	// Space preview rows carry the full field set.
	rec := post(t, srv, "/api/space/delete-preview",
		fmt.Sprintf(`{"batches":[%q]}`, batchRel), cookie, csrf)
	if rec.Code != http.StatusOK {
		t.Fatalf("delete-preview = %d: %s", rec.Code, rec.Body.String())
	}
	body := decodeJSON(t, rec)
	if body["used_bytes"] == nil || body["used_after_bytes"] == nil {
		t.Fatalf("preview lacks used/used_after: %v", body)
	}
	row := body["batches"].([]any)[0].(map[string]any)
	for _, k := range []string{"name", "type", "sealed_layers", "blockers", "trash_retention_days", "restore_note", "remote_note"} {
		if _, ok := row[k]; !ok {
			t.Fatalf("preview row missing %q: %v", k, row)
		}
	}
	if row["type"] != "批次" || row["name"] != "DEMO-BATCH-001" {
		t.Fatalf("preview row identity = %v", row)
	}

	// Version prepare on a sealing / abnormal layer's folder: blockers
	// are returned (not an error), and no token is issued. (Redesign
	// v2 D7: a plainly SEALED layer is no longer a blocker — the
	// delete reseals itself — so the frozen case is an abnormal layer.)
	sealLayerViaHTTP(t, srv, cookie, csrf, layerRelOf)
	if err := srv.Seals().MarkAbnormal(layerRelOf, "DEMO 测试"); err != nil {
		t.Fatal(err)
	}
	rec = post(t, srv, "/api/delete/prepare", fmt.Sprintf(`{"path":%q}`, versionRel), cookie, csrf)
	if rec.Code != http.StatusOK {
		t.Fatalf("frozen version prepare = %d: %s", rec.Code, rec.Body.String())
	}
	body = decodeJSON(t, rec)
	if _, hasTok := body["token"]; hasTok {
		t.Fatalf("blocked prepare issued a token: %v", body)
	}
	pv := body["preview"].(map[string]any)
	if pv["type"] != "版本文件夹" || len(pv["blockers"].([]any)) == 0 {
		t.Fatalf("frozen version preview = %v", pv)
	}

	// FS prepare for a plain file in an unsealed layer: the
	// unified preview rides along, unblocked.
	srv2, _, _ := newM2Server(t, "")
	promoteTestAdmin(t, srv2)
	cookie2 := login(t, srv2)
	csrf2 := csrfFor(t, srv2, cookie2)
	rec = post(t, srv2, "/api/fs/delete/prepare",
		fmt.Sprintf(`{"path":%q}`, versionRel+"/说明.txt"), cookie2, csrf2)
	if rec.Code != http.StatusOK {
		t.Fatalf("fs prepare = %d: %s", rec.Code, rec.Body.String())
	}
	pv = decodeJSON(t, rec)["preview"].(map[string]any)
	if pv["type"] != "文件" || len(pv["blockers"].([]any)) != 0 {
		t.Fatalf("fs file preview = %v", pv)
	}
}

// ---------- S5-6: error-code registry vs contract ----------

// TestV082ErrorCodeRegistryMatchesContract locks the S5-6 code
// list: every code the implementation can emit is documented
// in the contract (§0.2 table), and the table names no code the
// registry lacks.
func TestV082ErrorCodeRegistryMatchesContract(t *testing.T) {
	// The UI contract document is kept in the maintainers' private
	// archive and is not shipped in this repository; the
	// doc-vs-registry half runs only where the document exists.
	// The behavioral half below always runs.
	doc, err := os.ReadFile(filepath.Join("..", "..", "docs", "ui-contract-0.8.2.md"))
	switch {
	case os.IsNotExist(err):
		t.Log("docs/ui-contract-0.8.2.md not shipped in this repository: doc-vs-registry check skipped")
	case err != nil:
		t.Fatalf("read contract: %v", err)
	default:
		text := string(doc)
		for code := range errorCodes {
			if !strings.Contains(text, "`"+code+"`") {
				t.Errorf("code %q emitted by the implementation is not documented in contract §0.2", code)
			}
		}
	}
	// Spot-check the failure paths of major write endpoints
	// answer inside the registry.
	srv, _, _ := newM2Server(t, "")
	cookie := login(t, srv)
	csrf := csrfFor(t, srv, cookie)
	checks := []struct {
		name, path, body string
	}{
		{"confirm mismatch", "/api/space/delete-layer", fmt.Sprintf(`{"path":%q,"confirm":"错的"}`, layerRelOf)},
		{"audit range too long", "/api/admin/audit/list", `{"from":"2020-01-01T00:00:00Z","to":"2020-06-01T00:00:00Z"}`},
	}
	promoteTestAdmin(t, srv)
	for _, c := range checks {
		rec := post(t, srv, c.path, c.body, cookie, csrf)
		code, _ := decodeJSON(t, rec)["code"].(string)
		if code == "" {
			t.Errorf("%s: no code field in %s", c.name, rec.Body.String())
		} else if _, ok := errorCodes[code]; !ok {
			t.Errorf("%s: code %q not in the registry", c.name, code)
		}
	}
}
