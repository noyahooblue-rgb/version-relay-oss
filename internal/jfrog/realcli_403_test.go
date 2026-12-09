package jfrog

// C1 (walkthrough, condition for the 0.8.2
// release): the PUT-403 detection (uploadRejected403) keys on
// the explicit phrase "403 Forbidden". Until this file existed,
// the only evidence for that phrase was the in-repo STUB's
// output shape. These tests pin the REAL JFrog CLI 1.39.7
// output for a refused PUT:
//
//   - The fake Artifactory (realcli_test.go, forbidPUT mode)
//     answers every PUT with 403
//     {"errors":[{"status":403,"message":"Forbidden"}]} — the
//     refusal shape of a deploy-forbidden account.
//   - The real binary, driven through this package's own Client
//     (which pins JFROG_CLI_LOG_LEVEL=ERROR as in production),
//     returns stdout = the JSON failure summary
//     {"status":"failure","totals":{"success":0,"failure":1}}
//     and fails with the STDERR tail:
//     "[Error] [Thread N] Artifactory response: 403 Forbidden"
//     — the phrase comes from the HTTP status line the CLI
//     prints, NOT from the response body, so it is stable
//     across 403 body wordings. The detection therefore holds
//     for the real shape unchanged.
//
// TestGoldenUpload403Replay replays the recorded golden
// (testdata/rt-upload-403-real-cli.golden.txt) through
// uploadRejected403 in every test run — no real binary needed.
// TestRealCLI403GoldenReplay re-records against the real
// binary when VR_REAL_JFROG is set (and rewrites the golden
// when VR_RECORD_403_GOLDEN=1), so a future CLI whose 403
// output drifts from the golden fails loudly here.

import (
	"context"
	"errors"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
)

const golden403Name = "rt-upload-403-real-cli.golden.txt"

// golden403Src is the fictional source path stored in the
// golden; the recorded run's real temp path is normalized to
// it, and the replay passes it as srcAbs.
const golden403Src = "/tmp/vr-real-403/probe.txt"

var reThreadNum = regexp.MustCompile(`\[Thread \d+\]`)

func normalize403Text(s, realSrc string) string {
	s = reThreadNum.ReplaceAllString(s, "[Thread N]")
	if realSrc != "" {
		s = strings.ReplaceAll(s, realSrc, golden403Src)
	}
	return s
}

// format403Golden renders the (stdout, error) pair exactly as
// uploadOne hands them to uploadRejected403, in golden form.
func format403Golden(out, errText string) string {
	var b strings.Builder
	b.WriteString("# rt upload answered 403 — REAL JFrog CLI 1.39.7 output,\n")
	b.WriteString("# recorded by TestRealCLI403GoldenReplay (C1, walkthrough\n")
	b.WriteString("# condition): fake Artifactory PUT -> 403\n")
	b.WriteString("# {\"errors\":[{\"status\":403,\"message\":\"Forbidden\"}]}, driven\n")
	b.WriteString("# through this package's Client (JFROG_CLI_LOG_LEVEL=ERROR, as\n")
	b.WriteString("# in production). The pair below is exactly what uploadOne\n")
	b.WriteString("# passes to uploadRejected403, thread number normalized to N.\n")
	b.WriteString("=== stdout ===\n")
	b.WriteString(out)
	b.WriteString("\n=== error ===\n")
	b.WriteString(errText)
	b.WriteString("\n=== src ===\n")
	b.WriteString(golden403Src)
	b.WriteString("\n")
	return b.String()
}

func parse403Golden(t *testing.T, text string) (out, errText, src string) {
	t.Helper()
	// A Windows checkout with core.autocrlf hands this file
	// back with CRLF endings; the section markers below are
	// matched line-wise after splitting on "\n", so a trailing
	// "\r" would make every "=== x ===" line unrecognizable
	// and all three sections come out empty (CI).
	// Normalize first so the parse never depends on the
	// checkout's line-ending settings. (.gitattributes also
	// pins the golden files to eol=lf; this is the second
	// line of defense.)
	text = strings.ReplaceAll(text, "\r\n", "\n")
	sections := map[string]string{}
	name := ""
	var body []string
	flush := func() {
		if name != "" {
			sections[name] = strings.Join(body, "\n")
		}
		body = nil
	}
	for _, line := range strings.Split(text, "\n") {
		if strings.HasPrefix(line, "=== ") && strings.HasSuffix(line, " ===") {
			flush()
			name = strings.TrimSuffix(strings.TrimPrefix(line, "=== "), " ===")
			continue
		}
		if name == "" {
			continue // header comments
		}
		body = append(body, line)
	}
	flush()
	out, errText, src = sections["stdout"], sections["error"], sections["src"]
	if out == "" || errText == "" || src == "" {
		t.Fatalf("golden %s: missing sections (stdout %d, error %d, src %d bytes)",
			golden403Name, len(out), len(errText), len(src))
	}
	return out, errText, src
}

// TestGoldenUpload403Replay is the standing C1 evidence check:
// the recorded REAL-CLI 403 output, replayed through the
// production detection, must be judged a PUT 403.
func TestGoldenUpload403Replay(t *testing.T) {
	text := readGolden(t, golden403Name)
	out, errText, src := parse403Golden(t, text)
	if !strings.Contains(errText, "403 Forbidden") {
		t.Fatalf("golden error text lacks the recorded real-CLI phrase:\n%s", errText)
	}
	// CI regression guard: the same golden with CRLF
	// endings (what a Windows core.autocrlf checkout produces)
	// must parse into exactly the same three sections. Build
	// the CRLF variant from the LF-normalized text so the
	// guard itself is correct even if the checkout already
	// delivered CRLF.
	crlf := strings.ReplaceAll(strings.ReplaceAll(text, "\r\n", "\n"), "\n", "\r\n")
	out2, errText2, src2 := parse403Golden(t, crlf)
	if out2 != out || errText2 != errText || src2 != src {
		t.Fatalf("CRLF golden parsed differently from LF golden:\nstdout %q vs %q\nerror %q vs %q\nsrc %q vs %q",
			out2, out, errText2, errText, src2, src)
	}
	fx := newFixture(t)
	if !fx.mgr.uploadRejected403(out, errors.New(errText), src) {
		t.Fatalf("real-CLI 403 golden NOT judged a PUT 403 by uploadRejected403:\nstdout:\n%s\nerror:\n%s", out, errText)
	}
}

// TestRealCLI403GoldenReplay drives the real binary against
// the 403 fake, checks the fresh capture still matches the
// committed golden, and replays the RAW capture through the
// detection. Skipped unless VR_REAL_JFROG names the binary.
func TestRealCLI403GoldenReplay(t *testing.T) {
	bin := os.Getenv("VR_REAL_JFROG")
	if bin == "" {
		t.Skip("VR_REAL_JFROG not set — real-binary 403 recording skipped (see file header)")
	}
	t.Setenv("NO_PROXY", "127.0.0.1,localhost")
	t.Setenv("no_proxy", "127.0.0.1,localhost")

	fake := newRealFake()
	fake.forbidPUT = true
	srv := httptest.NewServer(fake.handler())
	defer srv.Close()

	home := t.TempDir()
	cfg := exec.Command(bin, "rt", "config",
		"--url="+srv.URL+"/artifactory/",
		"--user=probe", "--password=probe", "--interactive=false")
	cfg.Env = append(os.Environ(), "JFROG_CLI_HOME_DIR="+home)
	if cout, err := cfg.CombinedOutput(); err != nil {
		t.Fatalf("rt config against fake: %v\n%s", err, cout)
	}

	cli := &Client{Path: bin, HomeDir: home}
	dir := t.TempDir()
	src := filepath.Join(dir, "probe.txt")
	if err := os.WriteFile(src, []byte("real-cli 403 probe payload\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	out, upErr := cli.Upload(context.Background(), src, "vrtest/V9.9/probe.txt", dir)
	if upErr == nil {
		t.Fatalf("Upload against the 403 fake succeeded, want failure (stdout %q)", out)
	}

	// Replay the RAW capture first: the production detection
	// must judge the real binary's own words a PUT 403.
	fx := newFixture(t)
	if !fx.mgr.uploadRejected403(out, upErr, src) {
		t.Fatalf("real-CLI 403 capture NOT judged a PUT 403:\nstdout:\n%s\nerror:\n%v", out, upErr)
	}

	got := format403Golden(normalize403Text(out, src), normalize403Text(upErr.Error(), src))
	goldenPath := filepath.Join("testdata", golden403Name)
	if os.Getenv("VR_RECORD_403_GOLDEN") == "1" {
		if err := os.WriteFile(goldenPath, []byte(got), 0o644); err != nil {
			t.Fatal(err)
		}
		t.Logf("recorded %s", goldenPath)
		return
	}
	want, err := os.ReadFile(goldenPath)
	if err != nil {
		t.Fatal(err)
	}
	// Same CRLF concern as parse403Golden (CI): compare
	// against the LF-normalized golden, not the raw checkout
	// bytes.
	if got != strings.ReplaceAll(string(want), "\r\n", "\n") {
		t.Fatalf("real-CLI 403 output drifted from the golden:\n--- got ---\n%s\n--- golden ---\n%s", got, want)
	}
}
