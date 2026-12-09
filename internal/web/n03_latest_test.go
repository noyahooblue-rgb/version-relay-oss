package web

// N-03(b) at the HTTP boundary: the latest
// endpoint carries upload_completion once the layer is
// 全部已上传 — completer = the uploading task's initiator,
// display name + login for logged-in readers — and omits the
// field before completion.

import (
	"fmt"
	"net/http"
	"strings"
	"testing"
)

func TestN03LatestUploadCompletion(t *testing.T) {
	srv, _, _ := newM4Server(t)
	if err := srv.Users().SetDisplayName(m2User, "上传员甲（示例）"); err != nil {
		t.Fatal(err)
	}
	cookie := login(t, srv)
	csrf := csrfFor(t, srv, cookie)
	seedLayerSeal(t, srv, layerRelOf)

	latest := func() map[string]any {
		rec := authedReq(t, srv, "/api/jfrog/latest", strings.NewReader(
			fmt.Sprintf(`{"path":%q}`, layerRelOf)), cookie, writeHeaders(cookie, csrf))
		if rec.Code != http.StatusOK {
			t.Fatalf("latest = %d: %s", rec.Code, rec.Body.String())
		}
		return decodeJSON(t, rec)
	}
	if _, present := latest()["upload_completion"]; present {
		t.Fatal("upload_completion present before any upload")
	}

	rec := authedReq(t, srv, "/api/jfrog/plan", strings.NewReader(
		fmt.Sprintf(`{"path":%q}`, layerRelOf)), cookie, writeHeaders(cookie, csrf))
	if rec.Code != http.StatusOK {
		t.Fatalf("plan = %d: %s", rec.Code, rec.Body.String())
	}
	plan := decodeJSON(t, rec)
	body := fmt.Sprintf(`{"path":%q,"folders":["V1.0.0-demo"],"plan_digest":%q}`, layerRelOf, plan["plan_digest"])
	rec = authedReq(t, srv, "/api/jfrog/upload", strings.NewReader(body), cookie, writeHeaders(cookie, csrf))
	if rec.Code != http.StatusAccepted {
		t.Fatalf("upload = %d: %s", rec.Code, rec.Body.String())
	}
	if done := pollJFrogTask(t, srv, cookie, csrf, decodeJSON(t, rec)["task_id"].(string)); done["state"] != "done" {
		t.Fatalf("task = %v", done)
	}

	comp, ok := latest()["upload_completion"].(map[string]any)
	if !ok {
		t.Fatalf("upload_completion missing after the layer completed: %v", latest())
	}
	if comp["completer_name"] != "上传员甲（示例）" || comp["completer_login"] != m2User {
		t.Fatalf("completer = %v, want 上传员甲（示例）/%s", comp, m2User)
	}
	if comp["initiator_count"].(float64) != 1 {
		t.Fatalf("initiator_count = %v, want 1", comp["initiator_count"])
	}
	names, _ := comp["initiator_names"].([]any)
	if len(names) != 1 || names[0] != "上传员甲（示例）" {
		t.Fatalf("initiator_names = %v, want [上传员甲（示例）]", names)
	}
}
