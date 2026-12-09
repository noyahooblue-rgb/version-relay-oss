package main

// M4 script gate (plan-0.8.0 §8, incremental-confirmation R3):
// the backup script's HTTP calls converge on ONE shell function,
// and that function whitelists its methods. This test is the CI
// half of the gate — a pure text scan, so it runs on every
// platform including Windows CI: outside the http_req function
// body the HTTP client's name must not appear anywhere in the
// script (code or comments), and inside it there must be exactly
// one invocation behind an explicit GET/HEAD/PUT whitelist with a
// rejecting fall-through arm. The behavioral half (the function
// actually refusing a deletion-shaped method at runtime) lives in
// the bash harness, scripts/tests/run_tests.sh.
//
// The scan normalizes CRLF to LF before parsing: a Windows
// checkout may carry CRLF line endings (the repo's .gitattributes
// pins *.sh to LF, but the gate judges the script's structure,
// not its checkout encoding, so it must not depend on it).

import (
	"os"
	"strings"
	"testing"
)

func TestM4ScriptCurlConvergedOnSingleFunction(t *testing.T) {
	data, err := os.ReadFile("scripts/upload_version.sh")
	if err != nil {
		t.Fatalf("read script: %v", err)
	}
	checkScriptConvergence(t, string(data))
}

// TestM4ScriptGateToleratesCRLFCheckout feeds the same script
// with CRLF line endings through the gate: the verdict must be
// identical to the LF checkout's. (Regression test for the
// Windows CI failure, where a CRLF checkout left a trailing
// "\r" on the closing-brace line and the parser reported the
// http_req body as never closing.)
func TestM4ScriptGateToleratesCRLFCheckout(t *testing.T) {
	data, err := os.ReadFile("scripts/upload_version.sh")
	if err != nil {
		t.Fatalf("read script: %v", err)
	}
	crlf := strings.ReplaceAll(strings.ReplaceAll(string(data), "\r\n", "\n"), "\n", "\r\n")
	checkScriptConvergence(t, crlf)
}

func checkScriptConvergence(t *testing.T, raw string) {
	t.Helper()
	lines := strings.Split(strings.ReplaceAll(raw, "\r\n", "\n"), "\n")

	start, end := -1, -1
	for i, ln := range lines {
		if strings.HasPrefix(ln, "http_req() {") {
			if start >= 0 {
				t.Fatalf("http_req defined twice (lines %d and %d)", start+1, i+1)
			}
			start = i
			continue
		}
		if start >= 0 && end < 0 && ln == "}" {
			end = i
		}
	}
	if start < 0 {
		t.Fatal("http_req function not found in scripts/upload_version.sh")
	}
	if end < 0 {
		t.Fatal("http_req function body never closes")
	}

	// Outside the function: the client binary's name (any case)
	// must not appear at all — a second call site, a helper alias
	// or even a comment pointing at one would break the structural
	// guarantee that every request funnels through the whitelist.
	for i, ln := range lines {
		if i >= start && i <= end {
			continue
		}
		if strings.Contains(strings.ToLower(ln), "curl") {
			t.Errorf("line %d mentions the HTTP client outside http_req: %s", i+1, ln)
		}
	}

	body := strings.Join(lines[start:end+1], "\n")
	if !strings.Contains(body, "GET|HEAD|PUT") {
		t.Error("http_req does not carry the explicit GET|HEAD|PUT method whitelist")
	}
	if !strings.Contains(body, "*)") || !strings.Contains(body, "exit") {
		t.Error("http_req lacks a rejecting fall-through arm for non-whitelisted methods")
	}
	invocations := 0
	for _, ln := range lines[start : end+1] {
		trimmed := strings.TrimSpace(ln)
		if strings.HasPrefix(trimmed, "curl ") || strings.HasPrefix(trimmed, "curl\t") {
			invocations++
		}
	}
	if invocations != 1 {
		t.Errorf("http_req contains %d client invocations, want exactly 1", invocations)
	}
}
