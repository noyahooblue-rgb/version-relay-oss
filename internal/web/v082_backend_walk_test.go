package web

// 0.8.2 backend walkthrough conditions batch (walkthrough
// of the seal-progress + defect-fix batches, conditional pass):
//   - C-1: seal/verify result fields are published inside the
//     registry lock via finishWith — a finished task copy must
//     never be observable half-published (counts set, Warnings
//     still nil). The race itself lives in a microsecond window
//     -race cannot reliably hit; this test pins the OBSERVABLE
//     invariant and exercises the concurrent paths under -race.
//   - C-4: the retention purge must reconcile the trash index
//     (items / notes / deleters) for every session it removes,
//     like the manual empty path always did.
//   - Suggestion 1: the avatar initial is the display name's
//     first rune, trimmed and uppercased (ASCII).
// Follow-up check (conditional pass → N items):
//   - N-1: /api/seal/status is readable by any logged-in
//     account, not just the seal's initiator (B-1's landing
//     page depends on it) — pinned by a cross-account test.
//   - N-9: the purge test also asserts file-meta + space
//     archive cleanup, and a call-site test pins the verify
//     goroutine's Diff publication (not just the primitive).

import (
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"version-relay/internal/filemeta"
	"version-relay/internal/space"
	"version-relay/internal/users"
)

func TestV082TaskRegistryFinishWithPublishesAtomically(t *testing.T) {
	for iter := 0; iter < 60; iter++ {
		reg := newTaskRegistry()
		task, ok := reg.startOp("seal", "DEMO-演示项目/演示批/功能版本", users.Operator{Login: "op"})
		if !ok {
			t.Fatal("startOp refused a fresh registry")
		}
		done := make(chan struct{})
		var wg sync.WaitGroup
		for r := 0; r < 3; r++ {
			wg.Add(1)
			go func() {
				defer wg.Done()
				for {
					select {
					case <-done:
						return
					default:
					}
					if c, ok := reg.get(task.ID); ok && c.State == "done" {
						if c.FileCount != 3 || c.FolderCount != 1 || len(c.Warnings) != 2 {
							t.Errorf("torn finished copy: file_count=%d folder_count=%d warnings=%v",
								c.FileCount, c.FolderCount, c.Warnings)
							return
						}
					}
					_, _ = reg.runningCopy("DEMO-演示项目/演示批/功能版本")
				}
			}()
		}
		reg.setProgress(task, 1, 3)
		reg.finishWith(task, nil, func(ft *sealTask) {
			ft.FileCount = 3
			ft.FolderCount = 1
			ft.TotalSize = 99
			ft.Warnings = []string{"警告一", "警告二"}
		})
		close(done)
		wg.Wait()
		c, ok := reg.get(task.ID)
		if !ok || c.State != "done" || c.FileCount != 3 || c.FolderCount != 1 ||
			c.TotalSize != 99 || len(c.Warnings) != 2 {
			t.Fatalf("iter %d: finished copy = %+v ok=%v", iter, c, ok)
		}
	}
}

func TestV082PurgeTrashRetentionForgetsMetadata(t *testing.T) {
	srv, _, _ := newM2Server(t, "")
	now := time.Now()
	oldName := now.Add(-30*24*time.Hour).Format("20060102-150405") + "-del"
	freshName := now.Format("20060102-150405") + "-del"
	op := users.Operator{Login: "op1", Name: "操作员甲", IP: "192.0.2.9"}
	metaRel := versionRel + "/doc.txt"
	for _, name := range []string{oldName, freshName} {
		if err := os.MkdirAll(filepath.Join(srv.trashDir, name), 0o755); err != nil {
			t.Fatal(err)
		}
		// recordReplace fills all three index tables (items,
		// notes, deleters) for the session.
		srv.trashIdx.recordReplace(name, versionRel+"/doc.txt", "由 操作员甲 替换", op)
		// N-9 (walkthrough): the purge must also clear
		// the session's file-meta trash entries and its space
		// archive record — set both up so the assertions below
		// can prove they are gone (expired) / intact (fresh).
		if err := srv.filemeta.Record(metaRel, op, 3, now, now); err != nil {
			t.Fatal(err)
		}
		if err := srv.filemeta.ToTrash(name, metaRel); err != nil {
			t.Fatal(err)
		}
		if err := srv.space.AddArchive(space.Archive{
			Kind: "layer", Rel: layerRelOf, TrashSession: name,
			DeletedBy: op, DeletedAt: now,
		}); err != nil {
			t.Fatal(err)
		}
	}
	if n := srv.purgeTrashRetention(now); n != 1 {
		t.Fatalf("purgeTrashRetention removed %d sessions, want 1 (only the expired one)", n)
	}
	if _, err := os.Stat(filepath.Join(srv.trashDir, oldName)); !os.IsNotExist(err) {
		t.Fatalf("expired session dir still present after purge: %v", err)
	}
	if _, ok := srv.trashIdx.lookup(oldName); ok {
		t.Fatal("C-4: purged session still has a trash-index item entry")
	}
	if _, ok := srv.trashIdx.note(oldName); ok {
		t.Fatal("C-4: purged session still has a trash-index note entry")
	}
	if _, ok := srv.trashIdx.deleter(oldName); ok {
		t.Fatal("C-4: purged session still has a trash-index deleter entry")
	}
	// N-9: file-meta trash entries and the space archive record
	// of the purged session are gone too.
	if _, ok := srv.filemeta.Get(filemeta.TrashKey(oldName, metaRel)); ok {
		t.Fatal("N-9: purged session still has a file-meta trash entry")
	}
	for _, a := range srv.space.Archives() {
		if a.TrashSession == oldName {
			t.Fatal("N-9: purged session still has a space archive record")
		}
	}
	// The fresh session is untouched, directory and metadata alike.
	if _, err := os.Stat(filepath.Join(srv.trashDir, freshName)); err != nil {
		t.Fatalf("fresh session dir removed by purge: %v", err)
	}
	if _, ok := srv.trashIdx.lookup(freshName); !ok {
		t.Fatal("fresh session lost its trash-index item entry")
	}
	if _, ok := srv.trashIdx.deleter(freshName); !ok {
		t.Fatal("fresh session lost its trash-index deleter entry")
	}
	if _, ok := srv.filemeta.Get(filemeta.TrashKey(freshName, metaRel)); !ok {
		t.Fatal("N-9: fresh session lost its file-meta trash entry")
	}
	freshArchived := false
	for _, a := range srv.space.Archives() {
		if a.TrashSession == freshName {
			freshArchived = true
		}
	}
	if !freshArchived {
		t.Fatal("N-9: fresh session lost its space archive record")
	}
}

func TestV082AvatarInitialTrimmedUppercased(t *testing.T) {
	srv, _, _ := newM2Server(t, "")
	// Leading/trailing spaces + lowercase ASCII first letter:
	// the prototype's avatar shows a single uppercase letter.
	if err := srv.Users().SetDisplayName(m2User, " alice "); err != nil {
		t.Fatal(err)
	}
	cookie := login(t, srv)
	html := getPageHTML(t, srv, "/browse/", cookie)
	if !strings.Contains(html, `<span class="avatar" aria-hidden="true">A</span>`) {
		t.Fatalf("avatar initial is not the trimmed, uppercased first rune of the display name")
	}
}

// sealPost is the shared JSON POST helper for the two tests
// below: it fails the test on any non-200/202 answer.
func sealPost(t *testing.T, srv *Server, target, body string, ck *http.Cookie, csrf string) map[string]any {
	t.Helper()
	rec := authedReq(t, srv, target, strings.NewReader(body), ck, writeHeaders(ck, csrf))
	if rec.Code != http.StatusOK && rec.Code != http.StatusAccepted {
		t.Fatalf("POST %s = %d: %s", target, rec.Code, rec.Body.String())
	}
	return decodeJSON(t, rec)
}

func sealWaitDone(t *testing.T, srv *Server, taskID string, ck *http.Cookie, csrf string) map[string]any {
	t.Helper()
	deadline := time.Now().Add(60 * time.Second)
	for {
		st := sealPost(t, srv, "/api/seal/status", fmt.Sprintf(`{"task_id":%q}`, taskID), ck, csrf)
		switch st["state"] {
		case "done":
			return st
		case "failed":
			t.Fatalf("task %s failed: %v", taskID, st)
		}
		if time.Now().After(deadline) {
			t.Fatalf("task %s never finished; last status = %v", taskID, st)
		}
		time.Sleep(50 * time.Millisecond)
	}
}

// N-1 (walkthrough, the release-gating answer): B-1's
// landing page belongs to whoever opens the layer mid-seal, not
// to the seal's initiator — /api/seal/status must be readable by
// ANY logged-in account. The route is permUser (routes.go) and
// handleSealStatus never compares the caller with the task's
// initiator; this test pins that behavior with a second account
// reading another account's task, running and finished.
func TestV082SealStatusReadableByOtherAccount(t *testing.T) {
	srv, _, _ := newM2Server(t, "")
	const watcher, watcherPass = "watcher1", "Watcher-2026"
	if err := srv.Users().Add(watcher, watcherPass, srv.cfg.Login.PasswordMinLength); err != nil {
		t.Fatal(err)
	}
	// A fresh account needs an IP binding before it can log in
	// (§13.3); the /24 covers the test client IP and may legally
	// overlap uploader1's single-IP binding (b1 pattern).
	if _, err := srv.Users().SetAllowedIPs(watcher, []users.IPBinding{{Value: "192.0.2.0/24"}}); err != nil {
		t.Fatal(err)
	}
	cookie := login(t, srv)
	csrf := csrfFor(t, srv, cookie)
	started := sealPost(t, srv, "/api/seal", fmt.Sprintf(`{"path":%q}`, layerRelOf), cookie, csrf)
	taskID, _ := started["task_id"].(string)
	if taskID == "" {
		t.Fatalf("seal start = %v", started)
	}

	watcherCookie := loginAs(t, srv, watcher, watcherPass)
	watcherCSRF := csrfFor(t, srv, watcherCookie)
	rec := authedReq(t, srv, "/api/seal/status", strings.NewReader(
		fmt.Sprintf(`{"task_id":%q}`, taskID)), watcherCookie, writeHeaders(watcherCookie, watcherCSRF))
	if rec.Code != http.StatusOK {
		t.Fatalf("N-1: other account's seal/status = %d: %s", rec.Code, rec.Body.String())
	}
	st := decodeJSON(t, rec)
	if st["task_id"] != taskID {
		t.Fatalf("N-1: other account read task %v, want %q", st["task_id"], taskID)
	}

	sealWaitDone(t, srv, taskID, cookie, csrf)
	rec = authedReq(t, srv, "/api/seal/status", strings.NewReader(
		fmt.Sprintf(`{"task_id":%q}`, taskID)), watcherCookie, writeHeaders(watcherCookie, watcherCSRF))
	if rec.Code != http.StatusOK {
		t.Fatalf("N-1: other account's finished seal/status = %d: %s", rec.Code, rec.Body.String())
	}
	if fin := decodeJSON(t, rec); fin["state"] != "done" {
		t.Fatalf("N-1: other account sees finished state %v, want done", fin["state"])
	}
}

// N-9 (walkthrough): the registry atomicity test pins
// the finishWith PRIMITIVE; this pins the verify CALL SITE — a
// verify task driven over HTTP must finish carrying its Diff
// (the C-1 fix moved the goroutine's Diff assignment into the
// locked fill closure; a future lock-free assignment at the
// call site would pass the primitive test but fail this one).
// The seal call site is pinned the same way by
// TestV082SealProgressOverHTTP (final file_count/folder_count).
func TestV082VerifyTaskPublishesDiff(t *testing.T) {
	srv, _, _ := newM2Server(t, "")
	cookie := login(t, srv)
	csrf := csrfFor(t, srv, cookie)
	started := sealPost(t, srv, "/api/seal", fmt.Sprintf(`{"path":%q}`, layerRelOf), cookie, csrf)
	sealID, _ := started["task_id"].(string)
	if sealID == "" {
		t.Fatalf("seal start = %v", started)
	}
	sealWaitDone(t, srv, sealID, cookie, csrf)

	v := sealPost(t, srv, "/api/verify", fmt.Sprintf(`{"path":%q}`, layerRelOf), cookie, csrf)
	vid, _ := v["task_id"].(string)
	if vid == "" {
		t.Fatalf("verify start = %v", v)
	}
	final := sealWaitDone(t, srv, vid, cookie, csrf)
	diff, ok := final["diff"].(map[string]any)
	if !ok {
		t.Fatalf("finished verify task carries no diff (C-1 call site): %v", final)
	}
	if diff["ok"] != true {
		t.Fatalf("verify diff not ok on an untouched sealed layer: %v", diff)
	}
}
