package jfrog

// 0.8.1 hotfix tests: the stdout/
// stderr split, the ParseSearchOutput tolerance for log lines
// that reach stdout, and the failure reason/detail the web UI
// shows. The stub now emits the real CLI v1's [Info] chatter on
// stderr (see testdata/jfrogstub), so every pre-existing fixture
// test also exercises the split; the tests below pin the new
// behaviours by name.

import (
	"context"
	"fmt"
	"strings"
	"testing"
)

// The tolerance path: log lines ahead of the JSON are skipped —
// including the trap that "[Info]" itself begins with "[" and
// must not be mistaken for the array opener (that byte sequence
// is what broke parsing in the field).
func TestParseSearchOutputSkipsLeadingLogLines(t *testing.T) {
	out := "[Info] Searching artifacts...\n[Info] Found 2 artifacts.\n" +
		`[{"path":"r1/V1/a.txt","sha256":"aa"},{"path":"r1/V1/b.txt","sha256":"bb"}]`
	files, _, err := ParseSearchOutput(out, "r1")
	if err != nil {
		t.Fatal(err)
	}
	if len(files) != 2 || files[0].Path != "r1/V1/a.txt" || files[1].SHA256 != "bb" {
		t.Fatalf("files = %+v", files)
	}
	// Wrapped-object form after a [Warn] line.
	out = "[Warn] something deprecated\n{\"results\":[{\"path\":\"r1/V1/c.txt\",\"sha256\":\"cc\"}]}"
	files, _, err = ParseSearchOutput(out, "r1")
	if err != nil || len(files) != 1 || files[0].Path != "r1/V1/c.txt" {
		t.Fatalf("wrapped form: %v %+v", err, files)
	}
	// Pretty-printed array (opener on its own line) after logs.
	out = "[Info] Searching artifacts...\n[\n  {\"path\":\"r1/V1/d.txt\",\"sha256\":\"dd\"}\n]"
	files, _, err = ParseSearchOutput(out, "r1")
	if err != nil || len(files) != 1 || files[0].SHA256 != "dd" {
		t.Fatalf("pretty form: %v %+v", err, files)
	}
	// No JSON anywhere: still an error, never an empty result.
	if _, _, err = ParseSearchOutput("[Info] Searching artifacts...\n<not json>", "r1"); err == nil {
		t.Fatal("log lines + garbage parsed as a result set; want error")
	}
}

// The REAL CLI 1.39.7 output shape, measured against the actual
// binary (realcli_test.go): items carry the joined path plus
// sha1/md5 — there is NO sha256 field. The parser must take the
// path and leave the hash empty (classifyFolder then treats the
// entry as Different; see the plan §16 pending decision).
func TestParseSearchOutputRealCLIShape(t *testing.T) {
	out := `[
  {
    "path": "vrtest/V1.0/f0001.txt",
    "type": "file",
    "size": 1234,
    "created": "2026-01-01T00:00:00.000Z",
    "modified": "2026-01-01T00:00:00.000Z",
    "sha1": "5f1d74fbe35efb95b3950066fb8cc3577dbc075a",
    "md5": "366d7dbc82007f04197dc85d929b5183"
  }
]`
	files, _, err := ParseSearchOutput(out, "vrtest")
	if err != nil {
		t.Fatal(err)
	}
	if len(files) != 1 || files[0].Path != "vrtest/V1.0/f0001.txt" {
		t.Fatalf("files = %+v", files)
	}
	if files[0].SHA256 != "" {
		t.Fatalf("real CLI shape yielded a sha256 %q; the v1 output has none", files[0].SHA256)
	}
}

// End to end through the real client + stub: with the stub's
// [Info] lines on STDERR (its new default), a search just works.
func TestSearchPrefixIgnoresStderrInfoLines(t *testing.T) {
	stateFile := stubEnv(t)
	stubSeed(t, stateFile, map[string]string{
		"vr-test-repo/V1.2.0A/app.bin": strings.Repeat("a", 64),
		"vr-test-repo/V1.2.0A/说明.txt":  strings.Repeat("b", 64),
	})
	cli := &Client{Path: buildStub(t), HomeDir: t.TempDir()}
	files, err := cli.SearchPrefix(context.Background(), "vr-test-repo/V1.2.0A/")
	if err != nil {
		t.Fatal(err)
	}
	if len(files) != 2 {
		t.Fatalf("files = %+v, want 2", files)
	}
}

// The stdout-logs variant (JFROG_STUB_SEARCH_STDOUT_LOGS): the
// [Info] lines ride stdout ahead of the JSON and the client's
// tolerance path must still return the full set.
func TestSearchPrefixToleratesStdoutLogLines(t *testing.T) {
	stateFile := stubEnv(t)
	t.Setenv("JFROG_STUB_SEARCH_STDOUT_LOGS", "1")
	stubSeed(t, stateFile, map[string]string{
		"vr-test-repo/V1.2.0A/app.bin": strings.Repeat("a", 64),
	})
	cli := &Client{Path: buildStub(t), HomeDir: t.TempDir()}
	files, err := cli.SearchPrefix(context.Background(), "vr-test-repo/V1.2.0A/")
	if err != nil {
		t.Fatal(err)
	}
	// The stub's search output is the real CLI shape (0.8.1): no
	// sha256 anywhere; the legacy seed's sha256 string
	// surfaces as its synthesized SHA-1 prefix instead.
	if len(files) != 1 || files[0].SHA1 != strings.Repeat("a", 40) || files[0].SHA256 != "" {
		t.Fatalf("files = %+v", files)
	}
}

// A parse failure carries the raw output's tail for 「失败详情」,
// sanitized: an HTML error page becomes the fixed note, never
// raw markup.
func TestSearchErrorCarriesSanitizedTail(t *testing.T) {
	stubEnv(t)
	t.Setenv("JFROG_STUB_SEARCH_GARBAGE", "1")
	cli := &Client{Path: buildStub(t), HomeDir: t.TempDir()}
	_, err := cli.SearchPrefix(context.Background(), "vr-test-repo/V1.2.0A/")
	if err == nil {
		t.Fatal("garbage search succeeded")
	}
	tail := searchErrTail(err)
	if tail == "" {
		t.Fatalf("search error carries no detail tail: %v", err)
	}
	if strings.Contains(tail, "<html") || !strings.Contains(tail, "未展示原文") {
		t.Fatalf("tail not sanitized: %q", tail)
	}
}

// A CLI failure (exit != 0) quotes the STDERR tail in the error —
// the split must not lose the CLI's own explanation.
func TestRunFailureQuotesStderrTail(t *testing.T) {
	stubEnv(t)
	t.Setenv("JFROG_STUB_FAIL_SEARCH", "V1.2.0A")
	cli := &Client{Path: buildStub(t), HomeDir: t.TempDir()}
	_, err := cli.SearchPrefix(context.Background(), "vr-test-repo/V1.2.0A/")
	if err == nil {
		t.Fatal("failing search succeeded")
	}
	if !strings.Contains(err.Error(), "stub: search failed (injected)") {
		t.Fatalf("error lacks the stderr tail: %v", err)
	}
}

// Pagination must count folder items in the offset (0.8.1,
// measured on the real CLI): a folder item riding a page used
// to drift the offset by one, the next page repeated a file,
// and the duplicate guard called a healthy remote "changed
// mid-pagination". 205 flat files + a subfolder with 3 files =
// 209 items over two pages; all 208 files must come back once.
func TestSearchPrefixCountsFolderItemsInOffset(t *testing.T) {
	stateFile := stubEnv(t)
	seed := map[string]string{}
	for i := 0; i < 205; i++ {
		seed[fmt.Sprintf("vr-test-repo/V1.2.0A/f%03d.bin", i)] = strings.Repeat("a", 64)
	}
	for i := 0; i < 3; i++ {
		seed[fmt.Sprintf("vr-test-repo/V1.2.0A/sub/g%d.bin", i)] = strings.Repeat("b", 64)
	}
	stubSeed(t, stateFile, seed)
	cli := &Client{Path: buildStub(t), HomeDir: t.TempDir()}
	files, err := cli.SearchPrefix(context.Background(), "vr-test-repo/V1.2.0A/")
	if err != nil {
		t.Fatal(err)
	}
	if len(files) != 208 {
		t.Fatalf("files = %d, want 208", len(files))
	}
	seen := map[string]bool{}
	for _, f := range files {
		if seen[f.Path] {
			t.Fatalf("duplicate file in snapshot: %s", f.Path)
		}
		seen[f.Path] = true
	}
}

// Manager level: a precheck query failure lands as 无法判定 with
// the plain-language reason + detail on the sub-result, and the
// derived card exposes the same pair.
func TestFolderUndeterminedReasonDetailAndCard(t *testing.T) {
	fx := newFixture(t)
	t.Setenv("JFROG_STUB_FAIL_SEARCH", "V1.2.0A")
	task, _, err := startLayer(t, fx.mgr, "alice", "127.0.0.1", testLayerRel, LayerStartOptions{})
	if err != nil {
		t.Fatal(err)
	}
	waitTaskTerminal(t, fx.mgr, task.ID)
	got, found := fx.mgr.Get(task.ID)
	if !found {
		t.Fatal("task vanished")
	}
	fr := folderResult(t, got, "V1.2.0A")
	if fr.Outcome != OutcomeUndetermined {
		t.Fatalf("folder outcome = %q, want undetermined (%+v)", fr.Outcome, fr)
	}
	if fr.Reason != "远端查询失败：无法从 JFrog 取得远端文件清单" {
		t.Fatalf("folder reason = %q", fr.Reason)
	}
	if !strings.Contains(fr.Detail, "stub: search failed (injected)") {
		t.Fatalf("folder detail lacks the CLI tail: %q", fr.Detail)
	}
	fs := statusOf(t, fx.mgr, testLayerRel, "V1.2.0A")
	if fs.Status != StatusFailedRetry {
		t.Fatalf("card status = %q, want %q", fs.Status, StatusFailedRetry)
	}
	if fs.Failed == nil || fs.Failed.Reason != fr.Reason || fs.Failed.Detail != fr.Detail {
		t.Fatalf("card failed info = %+v, want reason/detail of %+v", fs.Failed, fr)
	}
	if fs.Failed.At.IsZero() {
		t.Fatal("card failed info has no time")
	}
}

// Manager level: an unparseable remote answer (HTML page, exit 0)
// classifies 无法判定 with the parse-specific reason and a
// sanitized detail.
func TestFolderGarbageReasonIsParseSentence(t *testing.T) {
	fx := newFixture(t)
	t.Setenv("JFROG_STUB_SEARCH_GARBAGE", "1")
	task, _, err := startLayer(t, fx.mgr, "alice", "127.0.0.1", testLayerRel, LayerStartOptions{})
	if err != nil {
		t.Fatal(err)
	}
	waitTaskTerminal(t, fx.mgr, task.ID)
	got, _ := fx.mgr.Get(task.ID)
	fr := folderResult(t, got, "V1.2.0A")
	if fr.Outcome != OutcomeUndetermined {
		t.Fatalf("folder outcome = %q, want undetermined (%+v)", fr.Outcome, fr)
	}
	if fr.Reason != "远端查询失败：JFrog 返回内容无法解析" {
		t.Fatalf("folder reason = %q", fr.Reason)
	}
	if strings.Contains(fr.Detail, "<html") || !strings.Contains(fr.Detail, "未展示原文") {
		t.Fatalf("folder detail not sanitized: %q", fr.Detail)
	}
}
