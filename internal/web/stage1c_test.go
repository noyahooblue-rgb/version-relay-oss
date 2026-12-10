package web

// Stage 1c web tests, re-based on plan-0.8.0 M2: the JFrog flow
// acts on the TYPE LAYER (plan §9 shapes), the plan_digest drift
// refusal is a 409 over HTTP, and a non-terminal layer task
// protects the version folders under it (delete / layer unseal).

import (
	"encoding/json"
	"fmt"
	"net/http"
	"os"
	"strings"
	"testing"
)

// seedStubRemote writes the stub's state file directly (the web
// fixture points JFROG_STUB_STATE at a per-server temp file).
func seedStubRemote(t *testing.T, files map[string]string) {
	t.Helper()
	data, _ := json.Marshal(map[string]any{"files": files, "uploads": 0})
	if err := os.WriteFile(os.Getenv("JFROG_STUB_STATE"), data, 0o644); err != nil {
		t.Fatal(err)
	}
}

func TestStage1cPlanAndLatestShape(t *testing.T) {
	srv, _, _ := newM4Server(t)
	cookie := login(t, srv)
	csrf := csrfFor(t, srv, cookie)
	seedLayerSeal(t, srv, layerRelOf)

	rec := authedReq(t, srv, "/api/jfrog/plan", strings.NewReader(
		fmt.Sprintf(`{"path":%q}`, layerRelOf)), cookie, writeHeaders(cookie, csrf))
	if rec.Code != http.StatusOK {
		t.Fatalf("plan = %d: %s", rec.Code, rec.Body.String())
	}
	plan := decodeJSON(t, rec)
	if plan["plan_digest"] == "" || plan["base_prefix"] != "vr-test-repo/" || plan["template"] != "vr-test-repo/" {
		t.Fatalf("plan head = %v", plan)
	}
	folders, ok := plan["folders"].([]any)
	if !ok || len(folders) != 1 {
		t.Fatalf("plan folders = %v", plan["folders"])
	}
	first := folders[0].(map[string]any)
	if first["name"] != "V1.0.0-demo" || first["target_prefix"] != "vr-test-repo/V1.0.0-demo/" || first["valid"] != true {
		t.Fatalf("plan folder[0] = %v", first)
	}
	if first["precheck"] != "empty" {
		t.Fatalf("plan folder precheck = %v, want empty (remote untouched)", first["precheck"])
	}
	if plan["root_file_count"].(float64) != 0 {
		t.Fatalf("root count = %v", plan["root_file_count"])
	}

	// Upload with the plan digest + explicit folder selection works.
	body := fmt.Sprintf(`{"path":%q,"folders":["V1.0.0-demo"],"plan_digest":%q}`, layerRelOf, plan["plan_digest"])
	rec = authedReq(t, srv, "/api/jfrog/upload", strings.NewReader(body), cookie, writeHeaders(cookie, csrf))
	if rec.Code != http.StatusAccepted {
		t.Fatalf("upload with digest = %d: %s", rec.Code, rec.Body.String())
	}
	done := pollJFrogTask(t, srv, cookie, csrf, decodeJSON(t, rec)["task_id"].(string))
	if done["state"] != "done" {
		t.Fatalf("task = %v", done)
	}
	// Latest carries the §4 derived folder statuses + layer summary.
	rec = authedReq(t, srv, "/api/jfrog/latest", strings.NewReader(
		fmt.Sprintf(`{"path":%q}`, layerRelOf)), cookie, writeHeaders(cookie, csrf))
	latest := decodeJSON(t, rec)
	rows, ok := latest["folder_status"].([]any)
	if !ok || len(rows) != 1 {
		t.Fatalf("folder_status = %v", latest["folder_status"])
	}
	row0 := rows[0].(map[string]any)
	// 0.8.4: the wire row carries status_key /
	// status_text only — the legacy status field is dropped.
	if row0["name"] != "V1.0.0-demo" || row0["status_key"] != "uploaded" || row0["status_text"] != "已上传" || row0["last_user"] != m2User {
		t.Fatalf("status row = %v", row0)
	}
	if _, legacy := row0["status"]; legacy {
		t.Fatalf("status row still carries the dropped legacy status field: %v", row0)
	}
	if latest["layer_summary"] != "全部已上传" {
		t.Fatalf("layer_summary = %v", latest["layer_summary"])
	}
}

// T25 over HTTP: plan, then a settings change, then Start with the
// stale digest → 409 and no task.
func TestT25PlanDigestDriftHTTP(t *testing.T) {
	srv, _, _ := newM4Server(t)
	cookie := login(t, srv)
	csrf := csrfFor(t, srv, cookie)
	seedLayerSeal(t, srv, layerRelOf)

	rec := authedReq(t, srv, "/api/jfrog/plan", strings.NewReader(
		fmt.Sprintf(`{"path":%q}`, layerRelOf)), cookie, writeHeaders(cookie, csrf))
	plan := decodeJSON(t, rec)
	digest := plan["plan_digest"].(string)

	ts := srv.JFrog().Targets()
	cur, err := ts.Get()
	if err != nil {
		t.Fatal(err)
	}
	next := cur
	next.Default = "vr-test-repo/{批次}/"
	if _, _, err := ts.Save(next, cur.Revision, "bob", "test"); err != nil {
		t.Fatal(err)
	}
	body := fmt.Sprintf(`{"path":%q,"plan_digest":%q}`, layerRelOf, digest)
	rec = authedReq(t, srv, "/api/jfrog/upload", strings.NewReader(body), cookie, writeHeaders(cookie, csrf))
	if rec.Code != http.StatusConflict {
		t.Fatalf("stale digest upload = %d, want 409: %s", rec.Code, rec.Body.String())
	}
	if !strings.Contains(rec.Body.String(), "计划已过期") {
		t.Fatalf("stale digest body = %s", rec.Body.String())
	}
	rec = authedReq(t, srv, "/api/jfrog/latest", strings.NewReader(
		fmt.Sprintf(`{"path":%q}`, layerRelOf)), cookie, writeHeaders(cookie, csrf))
	if decodeJSON(t, rec)["task"] != nil {
		t.Fatal("a task was created despite the stale digest")
	}
}

// T27 (0.8.0 M2 口径）: while a layer task is non-terminal, deleting
// a version folder under it and unsealing the layer are refused
// naming the task state; after the task terminates, both work.
func TestT27NonTerminalTaskProtectsVersion(t *testing.T) {
	srv, _, _ := newM4Server(t)
	promoteTestAdmin(t, srv) // P1c-3a: delete/restore entries are admin-only
	cookie := login(t, srv)
	csrf := csrfFor(t, srv, cookie)
	seedLayerSeal(t, srv, layerRelOf)

	// Slow the stub so the task is mid-flight while we probe.
	t.Setenv("JFROG_STUB_UPLOAD_DELAY_MS", "900")
	rec := authedReq(t, srv, "/api/jfrog/upload", strings.NewReader(
		fmt.Sprintf(`{"path":%q,"plan_digest":%q}`, layerRelOf, jfrogDigest(t, srv, layerRelOf))), cookie, writeHeaders(cookie, csrf))
	if rec.Code != http.StatusAccepted {
		t.Fatalf("upload start = %d: %s", rec.Code, rec.Body.String())
	}
	taskID := decodeJSON(t, rec)["task_id"].(string)

	assertProtected := func(name, target, body string) {
		t.Helper()
		rec := authedReq(t, srv, target, strings.NewReader(body), cookie, writeHeaders(cookie, csrf))
		if rec.Code != http.StatusConflict || !strings.Contains(rec.Body.String(), "JFrog 上传任务") {
			t.Fatalf("%s during active task = %d: %s, want 409 naming the task", name, rec.Code, rec.Body.String())
		}
	}
	// (0.8.2, S5-2 /: delete PREPARE answers
	// the preview with the blocker listed and no token, rather
	// than the old 409; the delete itself stays protected.)
	rec = authedReq(t, srv, "/api/delete/prepare", strings.NewReader(
		fmt.Sprintf(`{"path":%q}`, versionRel)), cookie, writeHeaders(cookie, csrf))
	if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), "JFrog 上传任务") {
		t.Fatalf("删除 prepare during active task = %d: %s, want 200 preview naming the task blocker", rec.Code, rec.Body.String())
	}
	if _, hasTok := decodeJSON(t, rec)["token"]; hasTok {
		t.Fatal("blocked delete prepare issued a token")
	}
	assertProtected("解封", "/api/unseal", fmt.Sprintf(`{"path":%q}`, layerRelOf))

	done := pollJFrogTask(t, srv, cookie, csrf, taskID)
	if done["state"] != "done" {
		t.Fatalf("task = %v", done)
	}

	// Both operations are usable again: unseal the layer, then the
	// delete prepare for the folder passes its guards.
	rec = authedReq(t, srv, "/api/unseal", strings.NewReader(
		fmt.Sprintf(`{"path":%q,"confirm_name":"正式版本"}`, layerRelOf)), cookie, writeHeaders(cookie, csrf))
	if rec.Code != http.StatusOK {
		t.Fatalf("unseal after terminal = %d: %s", rec.Code, rec.Body.String())
	}
	rec = authedReq(t, srv, "/api/delete/prepare", strings.NewReader(
		fmt.Sprintf(`{"path":%q}`, versionRel)), cookie, writeHeaders(cookie, csrf))
	if rec.Code != http.StatusOK {
		t.Fatalf("delete prepare after terminal = %d: %s", rec.Code, rec.Body.String())
	}
}
