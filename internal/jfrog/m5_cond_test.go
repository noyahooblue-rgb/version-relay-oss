package jfrog

// M5 post-review C7②: when the remote answers a search
// with something that is not the expected JSON — an HTML error
// page on stdout with exit 0, or on stderr with exit 1 — the
// client must surface an ERROR so callers classify the folder
// 「失败（无法判定）」 with a readable reason. It must never
// mistake the page for an (empty) result set, and the raw page
// must not leak into the classification as if it were data.

import (
	"context"
	"encoding/json"
	"strings"
	"testing"
)

func TestM5C7SearchGarbageStdoutIsAnError(t *testing.T) {
	stubEnv(t)
	t.Setenv("JFROG_STUB_SEARCH_GARBAGE", "1")
	cli := &Client{Path: buildStub(t), HomeDir: t.TempDir()}
	got, err := cli.SearchPrefix(context.Background(), "repo/V1.2.0A/")
	if err == nil {
		t.Fatalf("SearchPrefix with HTML on stdout = %v files, nil error; want error", len(got))
	}
	if len(got) != 0 {
		t.Fatalf("garbage search returned %d files, want 0", len(got))
	}
}

// Derivation symmetry (found in the M5 condition check while
// staging C4/C7): R1 lets a PASSING recheck invalidate a task
// block, but a FAILING recheck after a successful upload was
// ignored — the folder kept deriving 已上传. Upload cleanly,
// diverge the remote, recheck: the folder must derive
// 需先清理远端 with the recheck's mismatch list.
func TestM5RecheckFailAfterUploadBlocks(t *testing.T) {
	fx := newFixture(t)
	task, _, err := startLayer(t, fx.mgr, "alice", "127.0.0.1", testLayerRel, LayerStartOptions{})
	if err != nil {
		t.Fatal(err)
	}
	waitTask(t, fx.mgr, task.ID, StateDone)
	if fs := statusOf(t, fx.mgr, testLayerRel, "V1.2.0A"); fs.Status != StatusUploaded {
		t.Fatalf("precondition: A status = %+v, want 已上传", fs)
	}
	// A third party replaces one remote file afterwards. The
	// surgery goes through the RAW map so the other file's object
	// seed keeps its real triple — only app.bin diverges.
	raw := stubFilesRaw(t, fx.stateEnv)
	raw["vr-test-repo/V1.2.0A/app.bin"], _ = json.Marshal(strings.Repeat("e", 64))
	stubWriteFilesRaw(t, fx.stateEnv, raw)
	rec, err := fx.mgr.Recheck("alice", testLayerRel, "V1.2.0A")
	if err != nil {
		t.Fatal(err)
	}
	if rec.Passed {
		t.Fatal("recheck passed against a diverged remote")
	}
	fs := statusOf(t, fx.mgr, testLayerRel, "V1.2.0A")
	if fs.Status != StatusBlocked {
		t.Fatalf("A status after failed recheck = %q, want %q", fs.Status, StatusBlocked)
	}
	// Recheck records carry folder-prefixed rels (the existing
	// cls.mismatches(folder) convention), unlike task sub-result
	// mismatches which are folder-relative.
	if fs.Blocked == nil || len(fs.Blocked.Mismatches) != 1 || fs.Blocked.Mismatches[0].Rel != "V1.2.0A/app.bin" {
		t.Fatalf("blocked info = %+v", fs.Blocked)
	}
	if _, summary := fx.mgr.FolderStatuses(testLayerRel); summary != "需处理" {
		t.Fatalf("layer summary = %q, want 需处理", summary)
	}
}

// C7② backstop: when the CLI fails and its output is an HTML
// error page, the error surfaced to the UI must carry the
// sanitized note, never the raw page.
func TestM5C7HTMLErrorOutputSanitized(t *testing.T) {
	stubEnv(t)
	t.Setenv("JFROG_STUB_SEARCH_HTML_ERR", "1")
	cli := &Client{Path: buildStub(t), HomeDir: t.TempDir()}
	_, err := cli.SearchPrefix(context.Background(), "vr-test-repo/V1.2.0A/")
	if err == nil {
		t.Fatal("search succeeded against an HTML-erroring stub")
	}
	if strings.Contains(err.Error(), "<html") || strings.Contains(err.Error(), "Service Unavailable") {
		t.Fatalf("raw HTML leaked into the error: %v", err)
	}
	if !strings.Contains(err.Error(), "未展示原文") {
		t.Fatalf("error lacks the sanitized note: %v", err)
	}
	// Genuine CLI text still passes through for diagnosis.
	if got := errorOutput("[Error] something textual"); got != "[Error] something textual" {
		t.Fatalf("text output mangled: %q", got)
	}
}

func TestM5C7SearchHTMLErrorIsAnError(t *testing.T) {
	stubEnv(t)
	t.Setenv("JFROG_STUB_SEARCH_HTML_ERR", "1")
	cli := &Client{Path: buildStub(t), HomeDir: t.TempDir()}
	got, err := cli.SearchPrefix(context.Background(), "repo/V1.2.0A/")
	if err == nil {
		t.Fatalf("SearchPrefix with HTML error = %v files, nil error; want error", len(got))
	}
	// The wrapped error may quote a bounded tail of the CLI
	// output for diagnosis, but the classification path treats
	// it as an opaque failure — assert the error exists and is
	// non-empty rather than pattern-matching its text.
	if strings.TrimSpace(err.Error()) == "" {
		t.Fatal("error text is empty")
	}
}

// Derivation boundary A (M5 incremental confirmation):
// a recheck that cannot determine the remote state — query
// failure, timeout, incomplete pagination — is 失败（无法判定）.
// It must NOT downgrade an uploaded folder to 需先清理远端：
// only a COMPLETE snapshot confirming inconsistency or extras
// may do that. Mechanically, Recheck returns an error and
// persists no record for the undetermined case, so derivation
// never sees it; this test pins both halves.
func TestM5RecheckQueryFailureKeepsUploaded(t *testing.T) {
	fx := newFixture(t)
	task, _, err := startLayer(t, fx.mgr, "alice", "127.0.0.1", testLayerRel, LayerStartOptions{})
	if err != nil {
		t.Fatal(err)
	}
	waitTask(t, fx.mgr, task.ID, StateDone)
	if fs := statusOf(t, fx.mgr, testLayerRel, "V1.2.0A"); fs.Status != StatusUploaded {
		t.Fatalf("precondition: A status = %+v, want 已上传", fs)
	}
	// Every search now fails (HTML error page from the stub):
	// the recheck cannot determine the remote state.
	t.Setenv("JFROG_STUB_SEARCH_GARBAGE", "1")
	if _, err := fx.mgr.Recheck("alice", testLayerRel, "V1.2.0A"); err == nil {
		t.Fatal("recheck against a failing remote = nil error, want a 无法判定 error")
	}
	fx.mgr.mu.Lock()
	rc := fx.mgr.rechecks[recheckKey(testLayerRel, "V1.2.0A")]
	fx.mgr.mu.Unlock()
	if rc != nil {
		t.Fatalf("undetermined recheck persisted a record: %+v", rc)
	}
	if fs := statusOf(t, fx.mgr, testLayerRel, "V1.2.0A"); fs.Status != StatusUploaded {
		t.Fatalf("A status after undetermined recheck = %q, want %q （无法判定不降级）", fs.Status, StatusUploaded)
	}
}

// Derivation boundary B (M5 incremental confirmation):
// the derivation compares TIMES — a failed recheck holds only
// until a newer successful upload sub-result supersedes it.
// Recheck fails (blocked) → the JFrog admin cleans the remote →
// a fresh upload task succeeds → the folder derives 已上传，
// not held down by the older failed recheck.
func TestM5RecheckFailThenReuploadRestoresUploaded(t *testing.T) {
	fx := newFixture(t)
	task, _, err := startLayer(t, fx.mgr, "alice", "127.0.0.1", testLayerRel, LayerStartOptions{})
	if err != nil {
		t.Fatal(err)
	}
	waitTask(t, fx.mgr, task.ID, StateDone)
	if fs := statusOf(t, fx.mgr, testLayerRel, "V1.2.0A"); fs.Status != StatusUploaded {
		t.Fatalf("precondition: A status = %+v, want 已上传", fs)
	}
	// Keep the uploaded state VERBATIM (object values with their
	// comparison triples) for the restore below.
	uploadedRaw := stubFilesRaw(t, fx.stateEnv)
	// Diverge the remote and recheck: blocked, as pinned by
	// TestM5RecheckFailAfterUploadBlocks. Raw surgery again:
	// only app.bin diverges.
	raw := stubFilesRaw(t, fx.stateEnv)
	raw["vr-test-repo/V1.2.0A/app.bin"], _ = json.Marshal(strings.Repeat("e", 64))
	stubWriteFilesRaw(t, fx.stateEnv, raw)
	rec, err := fx.mgr.Recheck("alice", testLayerRel, "V1.2.0A")
	if err != nil {
		t.Fatal(err)
	}
	if rec.Passed {
		t.Fatal("recheck passed against a diverged remote")
	}
	if fs := statusOf(t, fx.mgr, testLayerRel, "V1.2.0A"); fs.Status != StatusBlocked {
		t.Fatalf("precondition: A status after failed recheck = %q, want %q", fs.Status, StatusBlocked)
	}
	// The JFrog admin deletes the diverged file on the remote
	// (the platform itself never deletes remotely), restoring
	// exactly the state the first upload produced.
	stubWriteFilesRaw(t, fx.stateEnv, uploadedRaw)
	task2, _, err := startLayer(t, fx.mgr, "alice", "127.0.0.1", testLayerRel, LayerStartOptions{})
	if err != nil {
		t.Fatal(err)
	}
	waitTask(t, fx.mgr, task2.ID, StateDone)
	if fs := statusOf(t, fx.mgr, testLayerRel, "V1.2.0A"); fs.Status != StatusUploaded {
		t.Fatalf("A status after re-upload = %q, want %q — the older failed recheck must not hold it down", fs.Status, StatusUploaded)
	}
}
