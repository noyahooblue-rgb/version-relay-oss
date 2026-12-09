package main

// Public-CI wiring for the comparisons against the previous release.
//
// The previous release's source and binaries live only in the
// private repository, so the public CI cannot build them. The
// comparisons against that release run locally on the private
// repository (quality/README.md, "Baseline comparison"). The public
// CI must say so explicitly in every run — a missing baseline must
// never turn into a silent pass, and no public job may reference a
// ref that only exists in the private repository.
//
// These are text checks on the workflow and script files (the same
// style as script_gate_test.go): they run on every platform, with
// CRLF normalized away.

import (
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
)

const baselineSkipText = "基线对比在私有仓本机跑"

func readRepoFile(t *testing.T, rel string) string {
	t.Helper()
	data, err := os.ReadFile(filepath.FromSlash(rel))
	if err != nil {
		t.Fatalf("read %s: %v", rel, err)
	}
	return strings.ReplaceAll(string(data), "\r\n", "\n")
}

// privateOnlyRef matches refs that exist only in the private
// repository (release tags before the public import).
var privateOnlyRef = regexp.MustCompile(`\bv0\.[0-8]\.\d+\b`)

func TestQualityGatesBaselineIsAnExplicitSkipRecord(t *testing.T) {
	wf := readRepoFile(t, ".github/workflows/quality-gates.yml")

	for i, ln := range strings.Split(wf, "\n") {
		code := ln
		if j := strings.Index(code, "#"); j >= 0 {
			code = code[:j]
		}
		if privateOnlyRef.MatchString(code) {
			t.Errorf("quality-gates.yml:%d references a private-only release ref: %s", i+1, strings.TrimSpace(ln))
		}
	}
	// A baseline row that is allowed to fail would pass silently.
	if strings.Contains(wf, "continue-on-error") {
		t.Error("quality-gates.yml must not contain continue-on-error: a failing baseline must not pass silently")
	}
	job := jobBlock(wf, "baseline-comparison")
	if job == "" {
		t.Fatal("quality-gates.yml has no baseline-comparison job recording the skip")
	}
	for _, want := range []string{baselineSkipText, "::warning", "GITHUB_STEP_SUMMARY", "quality/README.md"} {
		if !strings.Contains(job, want) {
			t.Errorf("baseline-comparison job must contain %q", want)
		}
	}
}

// jobBlock returns the text of one top-level job under `jobs:`
// (two-space indented key), or "" when the job does not exist.
func jobBlock(wf, name string) string {
	lines := strings.Split(wf, "\n")
	start := -1
	for i, ln := range lines {
		if start < 0 {
			if ln == "  "+name+":" {
				start = i
			}
			continue
		}
		if len(ln) > 2 && ln[:2] == "  " && ln[2] != ' ' && ln[2] != '#' {
			return strings.Join(lines[start:i], "\n")
		}
	}
	if start < 0 {
		return ""
	}
	return strings.Join(lines[start:], "\n")
}
