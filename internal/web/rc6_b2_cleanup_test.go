package web

// rc6 batch 2: 清理旧功能版 — a version admin cleans an old 功能版本 of
// a sealed layer: it goes to the trash (fclean session), the layer is
// resealed with the newer version's digest unchanged; the newest and
// any 正式版本 are refused; a system admin frees an item at once.

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"version-relay/internal/seal"
	"version-relay/internal/users"
)

func managerSessionForTest(t *testing.T, srv *Server) (*http.Cookie, string) {
	t.Helper()
	ck := login(t, srv)
	req := httptest.NewRequest(http.MethodGet, "/browse/", nil)
	req.AddCookie(ck)
	rec, ok := srv.currentSession(req)
	if !ok || rec == nil {
		t.Fatal("no session")
	}
	return ck, rec.CSRFToken
}

func rc6B2Code(body string) string {
	var e struct {
		Code string `json:"code"`
	}
	_ = json.Unmarshal([]byte(body), &e)
	return e.Code
}

func TestRC6B2CleanSealedFeatureLayer(t *testing.T) {
	srv, root, _ := newM2Server(t, "")
	layer := "DEMO-PROJ/DEMO-B62/功能版本"
	old := "DEMO-G-APP_V01.1Y_B62.03"
	cur := "DEMO-G-APP_V01.1Y_B62.04"
	rc6Ver(t, root, layer+"/"+old, "old")
	rc6Ver(t, root, layer+"/"+cur, "cur")
	if _, _, err := srv.Seals().SealLayer(layer, m2User); err != nil {
		t.Fatal(err)
	}
	digestOf := func(name string) string {
		lr := srv.Seals().LayerRecordOf(layer)
		if lr == nil {
			t.Fatal("no layer record")
		}
		for _, f := range lr.Folders {
			if f.Name == name {
				return f.Digest
			}
		}
		return ""
	}
	before := digestOf(cur)
	if before == "" {
		t.Fatal("newer version not in seal record")
	}
	ck, csrf := managerSessionForTest(t, srv)

	rec := doAuthPOST(t, srv, "/api/feature-cleanup/preview", `{"layer":"`+layer+`"}`, ck, csrf)
	if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), old) || strings.Contains(rec.Body.String(), `"name":"`+cur+`"`) {
		t.Fatalf("preview = %d %s", rec.Code, rec.Body.String())
	}
	rec = doAuthPOST(t, srv, "/api/feature-cleanup", `{"layer":"`+layer+`","folders":["`+cur+`"],"reason":"x","confirm":"`+cur+`"}`, ck, csrf)
	if rec.Code != http.StatusConflict || rc6B2Code(rec.Body.String()) != "not_cleanable" {
		t.Fatalf("clean newest = %d %s, want 409 not_cleanable", rec.Code, rec.Body.String())
	}
	rec = doAuthPOST(t, srv, "/api/feature-cleanup", `{"layer":"`+layer+`","folders":["`+old+`"],"reason":"x","confirm":"wrong"}`, ck, csrf)
	if rec.Code < 400 || rec.Code >= 500 {
		t.Fatalf("confirm mismatch = %d %s, want 4xx", rec.Code, rec.Body.String())
	}
	rec = doAuthPOST(t, srv, "/api/feature-cleanup", `{"layer":"`+layer+`","folders":["`+old+`"],"reason":"","confirm":"`+old+`"}`, ck, csrf)
	if rec.Code < 400 || rec.Code >= 500 {
		t.Fatalf("empty reason = %d %s, want 4xx", rec.Code, rec.Body.String())
	}

	rec = doAuthPOST(t, srv, "/api/feature-cleanup", `{"layer":"`+layer+`","all_older":true,"reason":"已被新功能版替代","confirm":"DEMO-B62"}`, ck, csrf)
	if rec.Code != http.StatusAccepted {
		t.Fatalf("cleanup = %d %s", rec.Code, rec.Body.String())
	}
	var start struct {
		TaskID string `json:"task_id"`
	}
	_ = json.Unmarshal(rec.Body.Bytes(), &start)
	deadline := time.Now().Add(20 * time.Second)
	var task sealTask
	for {
		t2, ok := srv.sealTasks.get(start.TaskID)
		if !ok {
			t.Fatal("task vanished")
		}
		task = *t2
		if task.State != "running" || time.Now().After(deadline) {
			break
		}
		time.Sleep(50 * time.Millisecond)
	}
	if task.State != "done" || len(task.Cleaned) != 1 || task.Cleaned[0] != old {
		t.Fatalf("task = %+v", task)
	}
	if _, err := os.Stat(filepath.Join(root, filepath.FromSlash(layer+"/"+old))); !os.IsNotExist(err) {
		t.Fatal("old 功能版本 still on disk")
	}
	lr := srv.Seals().LayerRecordOf(layer)
	if lr == nil || lr.State != "sealed" || lr.Guard != nil {
		t.Fatalf("layer not resealed cleanly: %+v", lr)
	}
	if after := digestOf(cur); after != before {
		t.Fatalf("newer version digest changed %s -> %s", before, after)
	}
	if digestOf(old) != "" {
		t.Fatal("cleaned version still in seal record")
	}
	ents, _ := os.ReadDir(srv.trashDir)
	var sess string
	for _, e := range ents {
		if isFeatureCleanupSession(e.Name()) {
			sess = e.Name()
		}
	}
	if sess == "" {
		t.Fatal("no fclean trash session")
	}
	if _, err := os.Stat(filepath.Join(srv.cfg.Storage.DataDir, "feature-cleanup")); err == nil {
		if js, _ := filepath.Glob(filepath.Join(srv.cfg.Storage.DataDir, "feature-cleanup", "*.json")); len(js) != 0 {
			t.Fatalf("journal left behind: %v", js)
		}
	}

	// The site-wide retention never takes a 清理旧功能版 item early.
	srv.cfg.Storage.TrashRetentionDays = 1
	if n := srv.purgeTrashRetention(time.Now().Add(3 * 24 * time.Hour)); n != 0 {
		t.Fatalf("site-wide retention purged %d fclean item(s)", n)
	}
	// 7-day retention: not before, gone after.
	if n := srv.purgeFeatureCleanupTrash(time.Now().Add(6 * 24 * time.Hour)); n != 0 {
		t.Fatalf("purged %d before 7 days", n)
	}
	if n := srv.purgeFeatureCleanupTrash(time.Now().Add(8 * 24 * time.Hour)); n != 1 {
		t.Fatalf("purged %d after 7 days, want 1", n)
	}
}

func TestRC6B2RefusesFormalAndReleaseNeedsAdmin(t *testing.T) {
	srv, root, _ := newM2Server(t, "")
	formal := "DEMO-PROJ/DEMO-B62/正式版本"
	rc6Ver(t, root, formal+"/DEMO-G-APP_V01.1Y_B62", "a")
	rc6Ver(t, root, formal+"/DEMO-G-APP_V01.1Y_B63", "b")
	ck, csrf := managerSessionForTest(t, srv)
	rec := doAuthPOST(t, srv, "/api/feature-cleanup", `{"layer":"`+formal+`","all_older":true,"reason":"x","confirm":"DEMO-B62"}`, ck, csrf)
	if rec.Code != http.StatusConflict || rc6B2Code(rec.Body.String()) != "not_feature" {
		t.Fatalf("formal = %d %s, want 409 not_feature", rec.Code, rec.Body.String())
	}
	rec = doAuthPOST(t, srv, "/api/trash/release", `{"session":"x","confirm":"x"}`, ck, csrf)
	if rec.Code != http.StatusForbidden {
		t.Fatalf("release by version admin = %d, want 403", rec.Code)
	}
}

// A kill between the move into the trash and the booking: start-up
// recovery books the item and reseals the layer.
func TestRC6B2RecoverAfterMoveBeforeBooking(t *testing.T) {
	srv, root, _ := newM2Server(t, "")
	layer := "DEMO-PROJ/DEMO-B64/功能版本"
	old := "DEMO-G-APP_V01.1Y_B64.03"
	rc6Ver(t, root, layer+"/"+old, "old")
	rc6Ver(t, root, layer+"/DEMO-G-APP_V01.1Y_B64.04", "cur")
	if _, _, err := srv.Seals().SealLayer(layer, m2User); err != nil {
		t.Fatal(err)
	}
	op := users.Operator{Login: m2User}
	if err := srv.Seals().UnsealLayerMode(layer, op, seal.UnsealDelete, old); err != nil {
		t.Fatal(err)
	}
	verRel := layer + "/" + old
	j := &featureCleanupJournal{Layer: layer, Folder: old, WasSealed: true, Reason: "x", Op: op, At: time.Now(), Size: 3}
	abs := filepath.Join(root, filepath.FromSlash(verRel))
	session, _, err := srv.moveFeatureToTrash(abs, verRel, func(sess string) error {
		j.Session = sess
		return srv.saveCleanupJournal(j)
	})
	if err != nil {
		t.Fatal(err)
	}
	srv.recoverFeatureCleanups()
	if _, ok := srv.trashIdx.lookup(session); !ok {
		t.Fatal("recovery did not book the trash item")
	}
	lr := srv.Seals().LayerRecordOf(layer)
	if lr == nil || lr.State != "sealed" || lr.Guard != nil {
		t.Fatalf("layer not resealed by recovery: %+v", lr)
	}
	if js, _ := filepath.Glob(filepath.Join(srv.cleanupJournalDir(), "*.json")); len(js) != 0 {
		t.Fatalf("journal left behind: %v", js)
	}
}
