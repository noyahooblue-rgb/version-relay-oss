package jfrog

// M2 post-implementation review — mandatory additions:
//
//   - empty remote sha256 judged DIFFERENTLY on the two paths that
//     meet it: the precheck path treats it as an inconsistency and
//     intercepts the folder （需先清理远端）; the post-upload
//     verification path treats a PUT file whose remote hash reads
//     back empty as a folder FAILURE (0.7.0 口径： 远端哈希为空判
//     失败） — never verified, never extras, never an interception;
//   - pagination must not silently truncate when the server caps a
//     page below the requested size, and must refuse to judge when
//     the remote set changes mid-pagination;
//   - §5/§3 execution-time requirements pinned by name: the
//     execution precheck re-runs per folder and a folder that turns
//     bad there is intercepted into 部分完成； a folder one file
//     short of zero-transfer is resumed, not judged uploaded.

import (
	"context"
	"fmt"
	"strings"
	"testing"
)

// ---------- empty remote hash: precheck path intercepts ----------

func TestM2PrecheckEmptyRemoteShaBlocks(t *testing.T) {
	fx := newFixture(t)
	// Folder A exists remotely and matches the manifest EXCEPT one
	// file whose remote SHA-1 reads back EMPTY. Boundary rule 3
	// (§5, triple form since 0.8.1): an empty comparison
	// value is a difference → interception, even though every
	// other file is identical in all three values.
	emptySHA1 := fx.metaOf(t, "V1.2.0A/散装.txt")
	emptySHA1.SHA1 = ""
	stubSeedMeta(t, fx.stateEnv, map[string]stubMeta{
		"vr-test-repo/V1.2.0A/app.bin": fx.metaOf(t, "V1.2.0A/app.bin"),
		"vr-test-repo/V1.2.0A/散装.txt":  emptySHA1,
	})
	plan, err := fx.mgr.PlanLayer(testLayerRel)
	if err != nil {
		t.Fatal(err)
	}
	for _, f := range plan.Folders {
		if f.Name == "V1.2.0A" && f.Precheck != "blocked" {
			t.Fatalf("A display precheck with one empty remote sha = %q, want blocked", f.Precheck)
		}
	}
	task, _, err := startLayer(t, fx.mgr, "alice", "127.0.0.1", testLayerRel, LayerStartOptions{})
	if err != nil {
		t.Fatal(err)
	}
	done := waitTask(t, fx.mgr, task.ID, StatePartial)
	frA := folderResult(t, done, "V1.2.0A")
	if frA.Outcome != OutcomeBlocked {
		t.Fatalf("A outcome = %+v, want blocked （需先清理远端）", frA)
	}
	found := false
	for _, mm := range frA.Mismatches {
		if mm.Kind == "different" && strings.HasSuffix(mm.Rel, "散装.txt") {
			found = true
		}
	}
	if !found {
		t.Fatalf("A mismatches = %+v, want the empty-sha file listed as different", frA.Mismatches)
	}
	// B and C uploaded normally; A contributed no PUT at all.
	if got := stubUploads(t, fx.stateEnv); got != 2 {
		t.Fatalf("uploads = %d, want 2 (B + C only; A intercepted before any PUT)", got)
	}
}

// ---------- empty sha256: post-upload verify path fails ----------

func TestM2VerifyEmptyRemoteShaFails(t *testing.T) {
	fx := newFixture(t)
	// The stub reports an EMPTY SHA-1 for core.so in every search
	// result. Folder C's precheck sees an empty remote (the file is
	// not there yet), uploads, and the post-upload full snapshot
	// then shows the PUT file present but without a comparison
	// value. Per the §5/ 口径 (empty comparison value =
	// not consistent) the folder must end FAILED:
	// not verified-uploaded, not has-extras, not blocked.
	t.Setenv("JFROG_STUB_EMPTY_SHA", "core.so")
	task, _, err := startLayer(t, fx.mgr, "alice", "127.0.0.1", testLayerRel, LayerStartOptions{})
	if err != nil {
		t.Fatal(err)
	}
	done := waitTask(t, fx.mgr, task.ID, StatePartial)
	frC := folderResult(t, done, "V1.2.0C")
	if frC.Outcome != OutcomeFailed {
		t.Fatalf("C outcome = %+v, want failed (empty remote hash after PUT判失败）", frC)
	}
	if !strings.Contains(frC.Message, "核对") {
		t.Fatalf("C message = %q, want the post-upload verification wording", frC.Message)
	}
	if fs := statusOf(t, fx.mgr, testLayerRel, "V1.2.0C"); fs.Status != StatusFailedRetry {
		t.Fatalf("C status = %+v, want 失败（可重试）, never 已上传", fs)
	}
	// The other folders are unaffected.
	if fr := folderResult(t, done, "V1.2.0A"); fr.Outcome != OutcomeUploaded {
		t.Fatalf("A outcome = %+v", fr)
	}
}

// ---------- pagination: server cap below the requested page size ----------

func TestSearchPrefixServerCapBelowPageSize(t *testing.T) {
	stateFile := stubEnv(t)
	// The server never returns more than 50 items per page although
	// the client asks for SearchPageSize (200): every page is
	// "short", so a short-page stop rule would silently truncate at
	// 50. The client must still collect the full set.
	t.Setenv("JFROG_STUB_SEARCH_CAP", "50")
	files := map[string]string{}
	const total = 437
	for i := 0; i < total; i++ {
		files[fmt.Sprintf("repo/V1.2.0A/f%04d.bin", i)] = fmt.Sprintf("%064x", i+1)
	}
	stubSeed(t, stateFile, files)
	cli := &Client{Path: buildStub(t), HomeDir: t.TempDir()}
	got, err := cli.SearchPrefix(context.Background(), "repo/V1.2.0A/")
	if err != nil {
		t.Fatal(err)
	}
	if len(got) != total {
		t.Fatalf("SearchPrefix under a 50-item server cap returned %d files, want %d (no silent truncation)", len(got), total)
	}
	for i := 1; i < len(got); i++ {
		if got[i-1].Path >= got[i].Path {
			t.Fatalf("results not in deterministic path order at %d: %q >= %q", i, got[i-1].Path, got[i].Path)
		}
	}
}

// ---------- pagination: remote set changes mid-pagination ----------

func TestSearchPrefixRemoteGrowsMidPagination(t *testing.T) {
	stateFile := stubEnv(t)
	// 250 files = two client pages. From the second search call the
	// stub inserts one file that sorts BEFORE the first page: every
	// later offset shifts by one and the boundary file of page 1
	// resurfaces on page 2. The client must refuse to judge
	// （失败（无法判定）) instead of merging two remote states.
	t.Setenv("JFROG_STUB_SEARCH_GROW", "repo/V1.2.0A/aaa-inserted.bin")
	files := map[string]string{}
	for i := 0; i < 250; i++ {
		files[fmt.Sprintf("repo/V1.2.0A/f%04d.bin", i)] = fmt.Sprintf("%064x", i+1)
	}
	stubSeed(t, stateFile, files)
	cli := &Client{Path: buildStub(t), HomeDir: t.TempDir()}
	got, err := cli.SearchPrefix(context.Background(), "repo/V1.2.0A/")
	if err == nil {
		t.Fatalf("SearchPrefix merged a mid-pagination change into %d files, want an error", len(got))
	}
	if !strings.Contains(err.Error(), "分页期间远端发生变化") {
		t.Fatalf("error = %v, want the mid-pagination change verdict", err)
	}
}

// ---------- §5: execution precheck re-runs; turning bad intercepts ----------

func TestFB9M2ExecPrecheckTurnsBadBlocks(t *testing.T) {
	fx := newFixture(t)
	// The confirmation-panel precheck runs while the remote is
	// still clean: B shows uploadable.
	plan, err := fx.mgr.PlanLayer(testLayerRel)
	if err != nil {
		t.Fatal(err)
	}
	for _, f := range plan.Folders {
		if f.Name == "V1.2.0B" && f.Precheck != "empty" {
			t.Fatalf("B display precheck = %q, want empty (remote clean at plan time)", f.Precheck)
		}
	}
	// Dirt lands on B's target AFTER the panel was shown. Only the
	// execution precheck (§5 ②, redone per folder right before its
	// transfer) can catch this: B must be intercepted and counted
	// into 部分完成， while A and C proceed.
	stubSeed(t, fx.stateEnv, map[string]string{
		"vr-test-repo/V1.2.0B/说明.txt": strings.Repeat("f", 64),
	})
	task, _, err := startLayer(t, fx.mgr, "alice", "127.0.0.1", testLayerRel, LayerStartOptions{})
	if err != nil {
		t.Fatal(err)
	}
	done := waitTask(t, fx.mgr, task.ID, StatePartial)
	if fr := folderResult(t, done, "V1.2.0B"); fr.Outcome != OutcomeBlocked {
		t.Fatalf("B outcome = %+v, want blocked by the EXECUTION precheck", fr)
	}
	if fr := folderResult(t, done, "V1.2.0A"); fr.Outcome != OutcomeUploaded {
		t.Fatalf("A outcome = %+v", fr)
	}
	if fr := folderResult(t, done, "V1.2.0C"); fr.Outcome != OutcomeUploaded {
		t.Fatalf("C outcome = %+v", fr)
	}
	if !strings.Contains(done.Message, "部分完成") || !strings.Contains(done.Message, "1 个需先清理远端") {
		t.Fatalf("task message = %q, want 部分完成 counting the interception", done.Message)
	}
}

// ---------- §5/§10: one file short of zero-transfer → resume ----------

func TestM2ZeroTransferMissingFileResumes(t *testing.T) {
	fx := newFixture(t)
	hashes := layerManifestHashes(t, fx)
	// Folder A is remotely complete EXCEPT one file. It must NOT be
	// judged 已上传 on the near-miss: the missing file is resumed
	// (exactly one PUT for A) and only the post-upload full
	// snapshot comparison may then judge it uploaded (§10 checklist:
	// 远端缺一文件时不判已上传，转续传补齐后重新比对）.
	stubSeedMeta(t, fx.stateEnv, map[string]stubMeta{
		"vr-test-repo/V1.2.0A/app.bin": fx.metaOf(t, "V1.2.0A/app.bin"),
	})
	task, _, err := startLayer(t, fx.mgr, "alice", "127.0.0.1", testLayerRel, LayerStartOptions{})
	if err != nil {
		t.Fatal(err)
	}
	done := waitTask(t, fx.mgr, task.ID, StateDone)
	frA := folderResult(t, done, "V1.2.0A")
	if frA.Outcome != OutcomeUploaded || frA.Uploaded != 1 || frA.Skipped != 1 {
		t.Fatalf("A result = %+v, want uploaded via resume (1 PUT + 1 skipped)", frA)
	}
	if got := stubUploads(t, fx.stateEnv); got != 3 {
		t.Fatalf("uploads = %d, want 3 (A's missing file + B + C)", got)
	}
	remote := stubLoad(t, fx.stateEnv)
	for _, rel := range []string{"V1.2.0A/app.bin", "V1.2.0A/散装.txt"} {
		if remote["vr-test-repo/"+rel] != hashes[rel] {
			t.Fatalf("remote %s hash = %q, want manifest %q", rel, remote["vr-test-repo/"+rel], hashes[rel])
		}
	}
}
