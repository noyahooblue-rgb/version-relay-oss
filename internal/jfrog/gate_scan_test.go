package jfrog

// B7 second gate (plan-0.8.0 §9): a repository-wide scan proving
// the deletion surface does not exist outside this wrapper package.
// The structured gate (gate.go, asserted in m2_gate_test.go) makes
// the wrapper refuse bad calls; this scan makes sure no OTHER code
// grows a remote-deletion path or calls the jfrog CLI / Artifactory
// HTTP directly. It runs under `go test ./...`, i.e. in local runs
// and in Windows CI alike — that IS the CI rule's enforcement.
//
// The scan's own token list lives here and in gate.go (assertion
// files); both are allowlisted below, as is the stub CLI double
// (a test fixture whose whole job is receiving wrapper calls).

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// forbiddenOutsideWrapper are byte patterns that must not appear in
// any Go source outside internal/jfrog (and outside the allowlist).
// They are scoped to the JFROG domain on purpose: the platform's own
// local deletes (trash moves, `sc.exe delete` for the Windows
// service) are legitimate features and must not trip this gate —
// what must never exist outside the wrapper is a JFROG REMOTE
// deletion or a direct JFrog CLI / Artifactory call.
var forbiddenOutsideWrapper = []string{
	`rt del`,            // CLI delete subcommand (string form)
	`--sync-deletes`,    // CLI delete-sync flag
	`http.MethodDelete`, // net/http DELETE
	`"DELETE"`,          // raw HTTP DELETE method string
	`artifactory/api`,   // direct Artifactory HTTP paths
	`"jfrog.exe"`,       // the CLI binary as an argv literal
}

var scanAllowlist = map[string]bool{
	"internal/jfrog/testdata/jfrogstub/main.go": true, // test double
}

func TestB7RepoScanNoDeletionOutsideWrapper(t *testing.T) {
	root := filepath.Join("..", "..")
	var violations []string
	err := filepath.WalkDir(root, func(path string, d os.DirEntry, err error) error {
		if err != nil {
			return err
		}
		rel, rerr := filepath.Rel(root, path)
		if rerr != nil {
			rel = path
		}
		rel = filepath.ToSlash(rel)
		if d.IsDir() {
			switch d.Name() {
			case ".git", "node_modules":
				return filepath.SkipDir
			}
			return nil
		}
		if !strings.HasSuffix(rel, ".go") {
			return nil
		}
		// Everything inside the wrapper package is governed by the
		// structured gate instead.
		if strings.HasPrefix(rel, "internal/jfrog/") {
			return nil
		}
		if scanAllowlist[rel] {
			return nil
		}
		data, rerr := os.ReadFile(path)
		if rerr != nil {
			return rerr
		}
		src := string(data)
		for _, tok := range forbiddenOutsideWrapper {
			if strings.Contains(src, tok) {
				violations = append(violations, rel+" contains forbidden token "+tok)
			}
		}
		// Direct CLI invocation through the configured path: the
		// CLI path setting (config jfrog.cli_path, surfaced as
		// CLIPath) may only be CONSUMED by the wrapper — any other
		// package that both reads it and execs is driving the CLI
		// itself. Same for the wrapper's CLI-home env contract.
		if strings.Contains(src, "exec.Command") &&
			(strings.Contains(src, "JFROG_CLI_HOME_DIR") || strings.Contains(src, "CLIPath")) {
			violations = append(violations, rel+" appears to drive the jfrog CLI via exec.Command")
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	if len(violations) > 0 {
		t.Fatalf("B7 repo scan violations:\n%s", strings.Join(violations, "\n"))
	}
}

// TestB7WrapperItselfHasNoDeletePath asserts the same for the
// wrapper package's NON-test sources: the gate's blacklist strings
// necessarily appear in gate.go (as data) and in test assertions,
// but no production file may build a delete-shaped argv or method.
func TestB7WrapperItselfHasNoDeletePath(t *testing.T) {
	entries, err := os.ReadDir(".")
	if err != nil {
		t.Fatal(err)
	}
	for _, e := range entries {
		name := e.Name()
		if e.IsDir() || !strings.HasSuffix(name, ".go") || strings.HasSuffix(name, "_test.go") {
			continue
		}
		if name == "gate.go" {
			continue // the gate DEFINES the blacklist as data
		}
		data, err := os.ReadFile(name)
		if err != nil {
			t.Fatal(err)
		}
		src := string(data)
		for _, tok := range []string{`"del"`, `--sync-deletes`, `http.MethodDelete`, `"DELETE"`} {
			if strings.Contains(src, tok) {
				t.Fatalf("%s contains forbidden token %s outside the gate definitions", name, tok)
			}
		}
	}
}
