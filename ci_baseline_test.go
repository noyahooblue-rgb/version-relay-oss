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
	"os/exec"
	"path/filepath"
	"regexp"
	"runtime"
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

func TestArtifactorySpeedBaselineModes(t *testing.T) {
	sh := readRepoFile(t, "quality/artifactory-speed.sh")
	wf := readRepoFile(t, ".github/workflows/quality-gates.yml")
	gb := jobBlock(wf, "artifactory-speed")
	if !strings.Contains(gb, "GB_BASELINE: skip") {
		t.Error("artifactory-speed job must run with GB_BASELINE: skip in the public CI")
	}

	// The 1.2x red line stays on all three timed comparisons.
	if n := strings.Count(sh, "t>b*1.2"); n != 3 {
		t.Errorf("expected the 1.2x red line on 3 comparisons, found %d", n)
	}
	// A worktree that cannot be created must fail, not be skipped.
	if regexp.MustCompile(`worktree add[^\n]*\|\|\s*true`).MatchString(sh) {
		t.Error("artifactory-speed.sh swallows a failed `git worktree add`")
	}
	for _, want := range []string{`GB_BASELINE`, baselineSkipText, "::warning", "baseline-skip.md"} {
		if !strings.Contains(sh, want) {
			t.Errorf("artifactory-speed.sh must contain %q", want)
		}
	}
	// Refs are validated before anything touches the machine.
	check := strings.Index(sh, "rev-parse --verify")
	firstSudo := strings.Index(sh, "sudo ")
	if check < 0 || firstSudo < 0 || check > firstSudo {
		t.Fatal("artifactory-speed.sh must validate the refs (git rev-parse --verify) before its first sudo")
	}

	if runtime.GOOS == "windows" {
		t.Skip("behavioral half needs a POSIX shell; the text half above ran")
	}
	bash, err := exec.LookPath("bash")
	if err != nil {
		t.Skip("bash not found")
	}
	// Behavioral half: an unknown baseline ref fails before any
	// sudo/docker call (both are stubbed to record that they ran).
	stub := t.TempDir()
	marker := filepath.Join(stub, "ran")
	for _, name := range []string{"sudo", "docker"} {
		body := "#!/bin/sh\necho " + name + " >> '" + marker + "'\nexit 0\n"
		if err := os.WriteFile(filepath.Join(stub, name), []byte(body), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	cmd := exec.Command(bash, "quality/artifactory-speed.sh")
	cmd.Env = append(os.Environ(),
		"PATH="+stub+string(os.PathListSeparator)+os.Getenv("PATH"),
		"GB_BASELINE=compare", "BASE_REF=refs/heads/no-such-baseline-ref", "TARGET_REF=HEAD",
		"SPEED_OUT="+t.TempDir())
	out, err := cmd.CombinedOutput()
	if err == nil {
		t.Fatalf("unknown baseline ref must fail, got success:\n%s", out)
	}
	if !strings.Contains(string(out), "baseline ref") {
		t.Errorf("failure must name the baseline ref problem:\n%s", out)
	}
	if _, err := os.Stat(marker); err == nil {
		ran, _ := os.ReadFile(marker)
		t.Errorf("sudo/docker ran before the ref check failed: %s", ran)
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

// encodedRun matches three or more percent-encoded bytes in a row:
// a hand-encoded non-ASCII path segment. Fixture names change; a
// URL written out by hand does not follow them (that is how the
// Windows exe smoke ended up requesting a folder that no longer
// existed). Workflows must build such URLs from the fixture path.
var encodedRun = regexp.MustCompile(`(?:%[0-9A-Fa-f]{2}){3,}`)

func TestWindowsSmokeURLsAreDerivedFromTheFixturePath(t *testing.T) {
	wf := readRepoFile(t, ".github/workflows/windows-ci.yml")
	for i, ln := range strings.Split(wf, "\n") {
		if encodedRun.MatchString(ln) {
			t.Errorf("windows-ci.yml:%d contains a hand-encoded URL segment", i+1)
		}
	}
	step := stepBlock(wf, "Exe smoke")
	if step == "" {
		t.Fatal("windows-ci.yml has no Exe smoke step")
	}
	for _, want := range []string{"[uri]::EscapeDataString", "$fixtureRel", "/dl/$relUrl/app.bin", "/zip/$relUrl"} {
		if !strings.Contains(step, want) {
			t.Errorf("Exe smoke must derive its URLs from the fixture path: missing %q", want)
		}
	}
}

// stepBlock returns one workflow step (from its "- name:" line to
// the next step at the same indentation) whose name starts with
// prefix, or "".
func stepBlock(wf, prefix string) string {
	lines := strings.Split(wf, "\n")
	for i, ln := range lines {
		trimmed := strings.TrimLeft(ln, " ")
		if !strings.HasPrefix(trimmed, "- name: "+prefix) {
			continue
		}
		indent := len(ln) - len(trimmed)
		for j := i + 1; j < len(lines); j++ {
			l := lines[j]
			tl := strings.TrimLeft(l, " ")
			if tl != "" && len(l)-len(tl) <= indent && (strings.HasPrefix(tl, "- ") || len(l)-len(tl) < indent) {
				return strings.Join(lines[i:j], "\n")
			}
		}
		return strings.Join(lines[i:], "\n")
	}
	return ""
}

// No public workflow may build from a ref that exists only in the
// private repository. The Windows upgrade/rollback smoke installs an
// "old" exe first; in the public CI that exe is built from the
// candidate tree with a distinct injected version, and the
// upgrade from the previous field release runs locally (README).
func TestNoWorkflowBuildsFromAPrivateOnlyRef(t *testing.T) {
	files, err := filepath.Glob(filepath.Join(".github", "workflows", "*.yml"))
	if err != nil || len(files) == 0 {
		t.Fatalf("no workflows found: %v", err)
	}
	for _, f := range files {
		wf := readRepoFile(t, filepath.ToSlash(f))
		for i, ln := range strings.Split(wf, "\n") {
			code := ln
			if j := strings.Index(code, "#"); j >= 0 {
				code = code[:j]
			}
			if privateOnlyRef.MatchString(code) {
				t.Errorf("%s:%d references a private-only release ref: %s", filepath.ToSlash(f), i+1, strings.TrimSpace(ln))
			}
		}
	}
	up := stepBlock(readRepoFile(t, ".github/workflows/windows-ci.yml"), "Upgrade & rollback")
	if up == "" {
		t.Fatal("windows-ci.yml has no upgrade & rollback step")
	}
	for _, want := range []string{"$oldVer", "$newVer", "-X main.Version=$oldVer", baselineSkipText} {
		if !strings.Contains(up, want) {
			t.Errorf("upgrade & rollback step must contain %q", want)
		}
	}
}
