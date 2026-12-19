package web

// rc6 batch 2 acceptance (Atlas, PR #32): independent checks of the
// eight acceptance criteria beyond Claude's TestRC6B2* tests —
// JFrog read-only / unreachable (2), 只保留最新 across sub-versions
// (4), kill recovery at both journal points (5), trash release by a
// system admin and the 7-day boundary (6), publishing / 已上生产
// guards (7), and the UI conditions for 3/4/6. Criteria 1 and 5 run
// here on real Windows via windows-ci (8); criterion 1's sealed-layer
// happy path is TestRC6B2CleanSealedFeatureLayer.

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"testing"
	"time"

	"version-relay/internal/diffstore"
	"version-relay/internal/jfrog"
	"version-relay/internal/seal"
	"version-relay/internal/users"
)

func b2AcceptWaitTask(t *testing.T, srv *Server, taskID string) sealTask {
	t.Helper()
	deadline := time.Now().Add(30 * time.Second)
	for {
		tk, ok := srv.sealTasks.get(taskID)
		if !ok {
			t.Fatal("cleanup task vanished")
		}
		if tk.State != "running" {
			return *tk
		}
		if time.Now().After(deadline) {
			t.Fatalf("cleanup task still running: %+v", *tk)
		}
		time.Sleep(50 * time.Millisecond)
	}
}

func b2AcceptCleanup(t *testing.T, srv *Server, ck *http.Cookie, csrf, body string) sealTask {
	t.Helper()
	rec := doAuthPOST(t, srv, "/api/feature-cleanup", body, ck, csrf)
	if rec.Code != http.StatusAccepted {
		t.Fatalf("cleanup = %d %s, want 202", rec.Code, rec.Body.String())
	}
	var start struct {
		TaskID string `json:"task_id"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &start); err != nil || start.TaskID == "" {
		t.Fatalf("cleanup start = %s", rec.Body.String())
	}
	return b2AcceptWaitTask(t, srv, start.TaskID)
}

func b2AcceptAudit(t *testing.T, srv *Server) string {
	t.Helper()
	logs, _ := filepath.Glob(filepath.Join(srv.auditDir, "audit-*.log"))
	var b strings.Builder
	for _, p := range logs {
		raw, err := os.ReadFile(p)
		if err != nil {
			t.Fatal(err)
		}
		b.Write(raw)
	}
	return b.String()
}

func b2AcceptDigest(t *testing.T, srv *Server, layer, name string) string {
	t.Helper()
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

var (
	b2StubOnce sync.Once
	b2StubPath string
	b2StubErr  error
)

// b2AcceptStub builds the jfrog CLI stub (internal/jfrog/testdata)
// once; it counts uploads/searches in JFROG_STUB_STATE and has no
// delete verb at all.
func b2AcceptStub(t *testing.T) string {
	t.Helper()
	b2StubOnce.Do(func() {
		dir, err := os.MkdirTemp("", "jfrogstub-b2accept")
		if err != nil {
			b2StubErr = err
			return
		}
		name := "jfrog"
		if runtime.GOOS == "windows" {
			name += ".exe"
		}
		b2StubPath = filepath.Join(dir, name)
		goBin := "go"
		goroot := os.Getenv("GOROOT")
		if goroot == "" {
			if out, err := exec.Command("go", "env", "GOROOT").Output(); err == nil {
				goroot = strings.TrimSpace(string(out))
			}
		}
		if goroot != "" {
			cand := filepath.Join(goroot, "bin", "go")
			if runtime.GOOS == "windows" {
				cand += ".exe"
			}
			if _, err := os.Stat(cand); err == nil {
				goBin = cand
			}
		}
		cmd := exec.Command(goBin, "build", "-o", b2StubPath, "../jfrog/testdata/jfrogstub")
		cmd.Dir = "."
		if out, err := cmd.CombinedOutput(); err != nil {
			b2StubErr = err
			t.Logf("stub build output: %s", out)
		}
	})
	if b2StubErr != nil {
		t.Fatalf("build jfrog stub: %v", b2StubErr)
	}
	return b2StubPath
}

type b2StubState struct {
	Files    map[string]json.RawMessage `json:"files"`
	Uploads  int                        `json:"uploads"`
	Searches int                        `json:"searches"`
}

func b2AcceptStubState(t *testing.T, stateFile string) b2StubState {
	t.Helper()
	raw, err := os.ReadFile(stateFile)
	if err != nil {
		t.Fatal(err)
	}
	var st b2StubState
	if err := json.Unmarshal(raw, &st); err != nil {
		t.Fatal(err)
	}
	return st
}

// b2AcceptWireJFrog replaces the server's JFrog manager with one
// backed by the CLI stub and repo demo-repo. When seedTarget is set,
// a finished upload task for that target prefix is seeded first, so
// the folder counts as 本站上传 and the read-only search really runs.
func b2AcceptWireJFrog(t *testing.T, srv *Server, layer, seedFolder, seedTarget string) string {
	t.Helper()
	stateFile := filepath.Join(t.TempDir(), "stub-state.json")
	remote := map[string]string{}
	if seedTarget != "" {
		remote[seedTarget+"a.txt"] = strings.Repeat("a", 64)
	}
	raw, _ := json.Marshal(map[string]any{"files": remote, "uploads": 0, "searches": 0})
	if err := os.WriteFile(stateFile, raw, 0o644); err != nil {
		t.Fatal(err)
	}
	t.Setenv("JFROG_STUB_STATE", stateFile)

	tasksDir := filepath.Join(t.TempDir(), "jfrog-tasks")
	if seedTarget != "" {
		if err := os.MkdirAll(tasksDir, 0o755); err != nil {
			t.Fatal(err)
		}
		now := time.Now()
		seed := jfrog.Task{
			ID: "b2accept-seed", StructVersion: jfrog.TaskStructVersion,
			LayerRel: layer, Target: "demo-repo/",
			Folders: []jfrog.FolderResult{{
				Name: seedFolder, TargetPrefix: seedTarget,
				Outcome: jfrog.OutcomeUploaded, FinishedAt: now,
			}},
			User: m2User, State: jfrog.StateDone,
			CreatedAt: now, UpdatedAt: now, FinishedAt: now,
		}
		raw, _ := json.Marshal(seed)
		if err := os.WriteFile(filepath.Join(tasksDir, seed.ID+".json"), raw, 0o644); err != nil {
			t.Fatal(err)
		}
	}
	jm, err := jfrog.Open(tasksDir,
		&jfrog.Client{Path: b2AcceptStub(t), HomeDir: t.TempDir()},
		srv.seals, srv.store, "demo-repo",
		func(user, ip, action, path, result string) { srv.auditOp(user, ip, action, path, result) })
	if err != nil {
		t.Fatal(err)
	}
	jm.CheckNow(context.Background())
	srv.jfrog.Close()
	srv.jfrog = jm
	return stateFile
}

// Criterion 2: the JFrog stub records zero uploads (and the stub has
// no delete verb; the B7 gate separately proves no remote-delete
// path exists), the read-only search runs, the remote file stays,
// and an unreachable JFrog still lets the cleanup succeed with
// 远端未确认 in the audit.
func TestRC6B2AcceptJFrogReadOnlyAndUnreachable(t *testing.T) {
	for _, tc := range []struct {
		name      string
		failSrch  bool
		wantAudit string
	}{
		{"reachable", false, "全部保留"},
		{"unreachable", true, "远端未确认"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			srv, root, _ := newM2Server(t, "")
			layer := "DEMO-PROJ/DEMO-B62/功能版本"
			old := "DEMO-G-APP_V01.1Y_B62.03"
			cur := "DEMO-G-APP_V01.1Y_B62.04"
			rc6Ver(t, root, layer+"/"+old, "old")
			rc6Ver(t, root, layer+"/"+cur, "cur")
			if _, _, err := srv.Seals().SealLayer(layer, m2User); err != nil {
				t.Fatal(err)
			}
			target := "demo-repo/" + old + "/"
			stateFile := b2AcceptWireJFrog(t, srv, layer, old, target)
			if tc.failSrch {
				t.Setenv("JFROG_STUB_FAIL_SEARCH", old)
			}
			ck, csrf := managerSessionForTest(t, srv)
			task := b2AcceptCleanup(t, srv, ck, csrf,
				`{"layer":"`+layer+`","folders":["`+old+`"],"reason":"已被新功能版替代","confirm":"`+old+`"}`)
			if task.State != "done" || len(task.Cleaned) != 1 {
				t.Fatalf("task = %+v", task)
			}
			st := b2AcceptStubState(t, stateFile)
			if st.Uploads != 0 {
				t.Fatalf("JFrog stub recorded %d uploads, want 0 (no PUT/DELETE path)", st.Uploads)
			}
			if _, ok := st.Files[target+"a.txt"]; !ok {
				t.Fatal("remote file vanished from JFrog stub state")
			}
			if !tc.failSrch && st.Searches == 0 {
				t.Fatal("read-only JFrog search never ran for a published folder")
			}
			audit := b2AcceptAudit(t, srv)
			if !strings.Contains(audit, "只删中转站") || !strings.Contains(audit, tc.wantAudit) {
				t.Fatalf("audit lacks 只删中转站/%s:\n%s", tc.wantAudit, audit)
			}
		})
	}
}

// Criterion 4: 只保留最新功能版 keeps the newest of every
// sub-version; a wrong batch-name confirmation is 400 and moves
// nothing. Criterion 3/4/6 UI conditions are checked against the
// shipped JS: 清理 only from the cleanable map, the all-older button
// only when the list is non-empty, confirm text gates the OK
// button, and 立即释放空间 is admin-only.
func TestRC6B2AcceptAllOlderMultiSubVersion(t *testing.T) {
	srv, root, _ := newM2Server(t, "")
	layer := "DEMO-PROJ/DEMO-B62/功能版本"
	olds := []string{"DEMO-G-APP_V01.1Y_B62.03", "DEMO-G-APP_V01.1O_B62.01"}
	keeps := []string{"DEMO-G-APP_V01.1Y_B62.04", "DEMO-G-APP_V01.1O_B62.02", "DEMO-G-APP_V01.1M_B62.01"}
	for _, n := range append(append([]string{}, olds...), keeps...) {
		rc6Ver(t, root, layer+"/"+n, n)
	}
	if _, _, err := srv.Seals().SealLayer(layer, m2User); err != nil {
		t.Fatal(err)
	}
	digests := map[string]string{}
	for _, n := range keeps {
		digests[n] = b2AcceptDigest(t, srv, layer, n)
		if digests[n] == "" {
			t.Fatalf("keep %s not in seal record", n)
		}
	}
	ck, csrf := managerSessionForTest(t, srv)

	rec := doAuthPOST(t, srv, "/api/feature-cleanup/preview", `{"layer":"`+layer+`"}`, ck, csrf)
	if rec.Code != http.StatusOK {
		t.Fatalf("preview = %d %s", rec.Code, rec.Body.String())
	}
	for _, n := range olds {
		if !strings.Contains(rec.Body.String(), `"name":"`+n+`"`) {
			t.Fatalf("preview missing cleanable %s: %s", n, rec.Body.String())
		}
	}
	for _, n := range keeps {
		if strings.Contains(rec.Body.String(), `"name":"`+n+`"`) {
			t.Fatalf("preview offers newest %s for cleanup: %s", n, rec.Body.String())
		}
	}

	rec = doAuthPOST(t, srv, "/api/feature-cleanup",
		`{"layer":"`+layer+`","all_older":true,"reason":"x","confirm":"DEMO-WRONG"}`, ck, csrf)
	if rec.Code != http.StatusBadRequest || rc6B2Code(rec.Body.String()) != "confirm_mismatch" {
		t.Fatalf("wrong batch confirm = %d %s, want 400 confirm_mismatch", rec.Code, rec.Body.String())
	}
	for _, n := range olds {
		if _, err := os.Stat(filepath.Join(root, filepath.FromSlash(layer+"/"+n))); err != nil {
			t.Fatalf("wrong confirm moved %s: %v", n, err)
		}
	}

	task := b2AcceptCleanup(t, srv, ck, csrf,
		`{"layer":"`+layer+`","all_older":true,"reason":"已被新功能版替代","confirm":"DEMO-B62"}`)
	if task.State != "done" || len(task.Cleaned) != len(olds) {
		t.Fatalf("task = %+v", task)
	}
	for _, n := range olds {
		if _, err := os.Stat(filepath.Join(root, filepath.FromSlash(layer+"/"+n))); !os.IsNotExist(err) {
			t.Fatalf("old %s still on disk", n)
		}
	}
	for _, n := range keeps {
		if _, err := os.Stat(filepath.Join(root, filepath.FromSlash(layer+"/"+n))); err != nil {
			t.Fatalf("newest %s was cleaned: %v", n, err)
		}
		if got := b2AcceptDigest(t, srv, layer, n); got != digests[n] {
			t.Fatalf("digest of %s changed %s -> %s", n, digests[n], got)
		}
	}
	lr := srv.Seals().LayerRecordOf(layer)
	if lr == nil || lr.State != seal.StateSealed || lr.Guard != nil {
		t.Fatalf("layer not resealed cleanly: %+v", lr)
	}

	jfrogJS, err := os.ReadFile(filepath.Join("..", "..", "web", "static", "jfrog.js"))
	if err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{
		"cleanable[fs.name]", "data-fclean", "只保留最新功能版",
		"cleanList.length", "requireText: target", "okBtn.disabled",
		"JFrog 上的文件保留", "保留 7 天",
	} {
		if !strings.Contains(string(jfrogJS), want) {
			t.Errorf("jfrog.js lacks %q", want)
		}
	}
	spaceJS, err := os.ReadFile(filepath.Join("..", "..", "web", "static", "space.js"))
	if err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{"立即释放空间", "data-release", "if (!rb || !isAdmin) return"} {
		if !strings.Contains(string(spaceJS), want) {
			t.Errorf("space.js lacks %q", want)
		}
	}
}

// Criterion 5 (kill recovery): a journal left at either kill point —
// after the delete-unseal but before the move, or after the move but
// before the reseal — is finished by the startup recovery: the
// layer ends sealed with no guard, the folder is either in place or
// in the trash with an index entry, and the newer digest is intact.
func TestRC6B2AcceptKillRecovery(t *testing.T) {
	for _, tc := range []struct {
		name    string
		inTrash bool
	}{
		{"killed after unseal, folder in place", false},
		{"killed after move, folder in trash", true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			srv, root, _ := newM2Server(t, "")
			layer := "DEMO-PROJ/DEMO-B62/功能版本"
			old := "DEMO-G-APP_V01.1Y_B62.03"
			cur := "DEMO-G-APP_V01.1Y_B62.04"
			rc6Ver(t, root, layer+"/"+old, "old")
			rc6Ver(t, root, layer+"/"+cur, "cur")
			if _, _, err := srv.Seals().SealLayer(layer, m2User); err != nil {
				t.Fatal(err)
			}
			before := b2AcceptDigest(t, srv, layer, cur)
			op := users.Operator{Login: m2User, IP: "192.0.2.1"}
			if err := srv.Seals().UnsealLayerMode(layer, op, seal.UnsealDelete, old); err != nil {
				t.Fatal(err)
			}
			j := &featureCleanupJournal{
				Layer: layer, Folder: old, WasSealed: true,
				Reason: "已被新功能版替代", Op: op, At: time.Now(),
			}
			if tc.inTrash {
				abs := filepath.Join(root, filepath.FromSlash(layer+"/"+old))
				session, _, err := srv.moveFeatureToTrash(abs, layer+"/"+old, func(string) error { return nil })
				if err != nil {
					t.Fatal(err)
				}
				j.Session = session
			}
			if err := srv.saveCleanupJournal(j); err != nil {
				t.Fatal(err)
			}

			srv.recoverFeatureCleanups()

			lr := srv.Seals().LayerRecordOf(layer)
			if lr == nil || lr.State != seal.StateSealed || lr.Guard != nil {
				t.Fatalf("layer left half-unsealed after recovery: %+v", lr)
			}
			if got := b2AcceptDigest(t, srv, layer, cur); got != before {
				t.Fatalf("newer digest changed %s -> %s", before, got)
			}
			oldAbs := filepath.Join(root, filepath.FromSlash(layer+"/"+old))
			if tc.inTrash {
				if _, err := os.Stat(oldAbs); !os.IsNotExist(err) {
					t.Fatal("folder back in place after trash recovery")
				}
				if _, ok := srv.trashIdx.lookup(j.Session); !ok {
					t.Fatal("trash index entry not restored by recovery")
				}
				if _, err := os.Stat(filepath.Join(srv.trashDir, j.Session,
					filepath.FromSlash(layer+"/"+old), "a.txt")); err != nil {
					t.Fatalf("folder not in trash: %v", err)
				}
			} else {
				if _, err := os.Stat(filepath.Join(oldAbs, "a.txt")); err != nil {
					t.Fatalf("folder lost by recovery: %v", err)
				}
			}
			if js, _ := filepath.Glob(filepath.Join(srv.cleanupJournalDir(), "*.json")); len(js) != 0 {
				t.Fatalf("journal left behind: %v", js)
			}
			audit := b2AcceptAudit(t, srv)
			if !strings.Contains(audit, "启动恢复") || !strings.Contains(audit, "已重封") {
				t.Fatalf("audit lacks recovery record:\n%s", audit)
			}
		})
	}
}

// Criterion 6: a system admin frees one cleaned item at once (wrong
// confirmation 400, right one 200 and the session is physically
// gone); the retention boundary keeps the item at 6d23h and purges
// it after 7 days. (Version-admin 403 is covered by
// TestRC6B2RefusesFormalAndReleaseNeedsAdmin.)
func TestRC6B2AcceptTrashReleaseAndRetentionBoundary(t *testing.T) {
	srv, root, _ := newM2Server(t, "")
	layer := "DEMO-PROJ/DEMO-B62/功能版本"
	old := "DEMO-G-APP_V01.1Y_B62.03"
	cur := "DEMO-G-APP_V01.1Y_B62.04"
	rc6Ver(t, root, layer+"/"+old, "old")
	rc6Ver(t, root, layer+"/"+cur, "cur")
	ck, csrf := managerSessionForTest(t, srv)
	task := b2AcceptCleanup(t, srv, ck, csrf,
		`{"layer":"`+layer+`","folders":["`+old+`"],"reason":"已被新功能版替代","confirm":"`+old+`"}`)
	if task.State != "done" {
		t.Fatalf("task = %+v", task)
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
	now := time.Now()
	if n := srv.purgeFeatureCleanupTrash(now.Add(6*24*time.Hour + 23*time.Hour)); n != 0 {
		t.Fatalf("purged %d at 6d23h, want 0", n)
	}
	if _, err := os.Stat(filepath.Join(srv.trashDir, sess)); err != nil {
		t.Fatalf("session gone before 7 days: %v", err)
	}

	ack, acsrf := loginAdminForTest(t, srv)
	rec := doAuthPOST(t, srv, "/api/trash/release",
		`{"session":"`+sess+`","confirm":"wrong"}`, ack, acsrf)
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("release wrong confirm = %d %s, want 400", rec.Code, rec.Body.String())
	}
	rec = doAuthPOST(t, srv, "/api/trash/release",
		`{"session":"`+sess+`","confirm":"`+old+`"}`, ack, acsrf)
	if rec.Code != http.StatusOK {
		t.Fatalf("admin release = %d %s, want 200", rec.Code, rec.Body.String())
	}
	if _, err := os.Stat(filepath.Join(srv.trashDir, sess)); !os.IsNotExist(err) {
		t.Fatal("released session still on disk")
	}
	if audit := b2AcceptAudit(t, srv); !strings.Contains(audit, "立即释放空间") {
		t.Fatalf("audit lacks release record:\n%s", audit)
	}

	// A second cleaned item proves the post-7-day purge.
	old2 := "DEMO-G-APP_V01.1Y_B62.02"
	rc6Ver(t, root, layer+"/"+old2, "older")
	task = b2AcceptCleanup(t, srv, ck, csrf,
		`{"layer":"`+layer+`","folders":["`+old2+`"],"reason":"已被新功能版替代","confirm":"`+old2+`"}`)
	if task.State != "done" {
		t.Fatalf("task2 = %+v", task)
	}
	if n := srv.purgeFeatureCleanupTrash(time.Now().Add(7*24*time.Hour + 2*time.Hour)); n != 1 {
		t.Fatalf("purged %d after 7 days, want 1", n)
	}
}

// Criterion 7: a 功能版本 cannot carry the 已上生产 mark at all
// (rc6 B1 refuses it, so the cleanup guard is defence in depth),
// and while the layer is publishing a cleanup is refused with the
// folder left in place.
func TestRC6B2AcceptPublishingAndProductionGuards(t *testing.T) {
	srv, root, _ := newM2Server(t, "")
	layer := "DEMO-PROJ/DEMO-B62/功能版本"
	old := "DEMO-G-APP_V01.1Y_B62.03"
	cur := "DEMO-G-APP_V01.1Y_B62.04"
	rc6Ver(t, root, layer+"/"+old, "old")
	rc6Ver(t, root, layer+"/"+cur, "cur")
	if _, _, err := srv.Seals().SealLayer(layer, m2User); err != nil {
		t.Fatal(err)
	}

	snap, err := srv.DiffStore().CaptureFolder(layer+"/"+old,
		filepath.Join(root, filepath.FromSlash(layer+"/"+old)), "seal")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := srv.DiffStore().SetProduction(snap.Meta.ID, true, m2User); !errors.Is(err, diffstore.ErrFeatureProduction) {
		t.Fatalf("marking a 功能版本 已上生产 = %v, want ErrFeatureProduction", err)
	}
	if srv.DiffStore().ProductionFor(layer + "/" + old) {
		t.Fatal("功能版本 reports 已上生产")
	}

	b2AcceptWireJFrog(t, srv, layer, "", "")
	srv.jfrog.SpecUpload = false
	t.Setenv("JFROG_STUB_UPLOAD_DELAY_MS", "4000")
	ck, csrf := managerSessionForTest(t, srv)
	op := users.Operator{Login: m2User, IP: "192.0.2.1"}
	if _, _, err := srv.jfrog.StartOneClickPublish(op, "192.0.2.1", layer, nil); err != nil {
		t.Fatal(err)
	}
	rec := doAuthPOST(t, srv, "/api/feature-cleanup",
		`{"layer":"`+layer+`","folders":["`+old+`"],"reason":"x","confirm":"`+old+`"}`, ck, csrf)
	if rec.Code == http.StatusAccepted {
		var start struct {
			TaskID string `json:"task_id"`
		}
		_ = json.Unmarshal(rec.Body.Bytes(), &start)
		task := b2AcceptWaitTask(t, srv, start.TaskID)
		if task.State == "done" || len(task.Cleaned) != 0 {
			t.Fatalf("cleanup during publishing succeeded: %+v", task)
		}
		if !strings.Contains(task.Error, "发布") && !strings.Contains(task.Error, "上传任务") {
			t.Fatalf("refusal reason does not name publishing: %q", task.Error)
		}
	} else if rec.Code != http.StatusConflict {
		t.Fatalf("cleanup during publishing = %d %s, want 202-then-failed or 409", rec.Code, rec.Body.String())
	}
	if _, err := os.Stat(filepath.Join(root, filepath.FromSlash(layer+"/"+old), "a.txt")); err != nil {
		t.Fatalf("folder moved during publishing: %v", err)
	}

	deadline := time.Now().Add(90 * time.Second)
	for {
		p, ok := srv.jfrog.LatestPipelineForLayer(layer)
		if !ok || p.State != jfrog.PublishStatePublishing {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("publish pipeline stuck: %+v", p)
		}
		time.Sleep(200 * time.Millisecond)
	}
}
