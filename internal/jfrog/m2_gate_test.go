package jfrog

// Wrapper-gate + pagination tests (plan-0.8.0 §5 boundary rule 2,
// §9/§10 deletion-gate group, B7 first guarantee).

import (
	"context"
	"fmt"
	"strings"
	"testing"
)

func TestGateWhitelistAcceptsUsedForms(t *testing.T) {
	ok := [][]string{
		{"--version"},
		{"rt", "ping"},
		{"rt", "ping", "--server-id=x"},
		{"rt", "config", "show"},
		{"rt", "config", "show", "some-server"},
		{"rt", "search", "repo/V1/*", "--limit=200", "--offset=0"},
		{"rt", "upload", "/abs/file.bin", "repo/V1/file.bin"},
	}
	for _, args := range ok {
		if err := ValidateRTArgs(args); err != nil {
			t.Errorf("ValidateRTArgs(%v) = %v, want nil", args, err)
		}
	}
}

func TestGateRejectsDeletionForms(t *testing.T) {
	bad := [][]string{
		{"rt", "del", "repo/V1/"},
		{"rt", "mv", "repo/V1/a", "repo/V1/b"},
		{"rt", "delete", "repo/V1/"},
		{"rt", "upload", "src", "tgt", "--sync-deletes"},
		{"rt", "upload", "src", "tgt", "--sync-deletes=true"},
		{"rt", "curl", "-X", "DELETE", "/api/storage/repo/V1"},
		{"rt", "curl", "-XDELETE", "/api/storage/repo/V1"},
		{"rt", "curl", "--request", "DELETE", "/api/storage/repo/V1"},
		{"rt", "curl", "--request=DELETE", "/api/storage/repo/V1"},
		{"rt", "config"},                     // config without show
		{"rt", "config", "add"},              // config mutation form
		{"rt", "search", "repo/*", "DELETE"}, // standalone method token
		{"config", "show"},                   // missing rt
		{"rt"},                               // no subcommand
		{"--version", "--extra"},             // version takes no extras
		{"rt", "upload", "src"},              // (passes gate shape-wise? no: subcommand ok, args unchecked) — see note below
	}
	for _, args := range bad[:len(bad)-1] {
		if err := ValidateRTArgs(args); err == nil {
			t.Errorf("ValidateRTArgs(%v) = nil, want rejection", args)
		}
	}
	// Note on the last case: the gate polices the subcommand/method
	// surface, not per-subcommand arity (the CLI itself reports
	// usage errors); a bare "rt upload src" is shape-legal here.
	if err := ValidateRTArgs(bad[len(bad)-1]); err != nil {
		t.Errorf("ValidateRTArgs(rt upload src) = %v, want nil (arity is the CLI's business)", err)
	}
	// Variable-spliced subcommand: the validator sees the final
	// argv, so a subcommand assembled from a variable is judged by
	// its value, exactly like a literal.
	sub := "del"
	if err := ValidateRTArgs([]string{"rt", sub, "repo/V1/"}); err == nil {
		t.Error("spliced subcommand \"del\" was not rejected")
	}
}

func TestGateHTTPMethodWhitelist(t *testing.T) {
	for _, m := range []string{"GET", "HEAD", "PUT", "get", "head", "put"} {
		if err := CheckArtifactoryMethod(m); err != nil {
			t.Errorf("CheckArtifactoryMethod(%q) = %v, want nil", m, err)
		}
	}
	for _, m := range []string{"DELETE", "POST", "PATCH", "delete"} {
		if err := CheckArtifactoryMethod(m); err == nil {
			t.Errorf("CheckArtifactoryMethod(%q) = nil, want rejection", m)
		}
	}
}

func TestGateRunsBeforeExec(t *testing.T) {
	// A refused argv must never reach the executable: point the
	// client at a path that does not exist — if exec were attempted
	// the error would be about the missing file, not the gate.
	cli := &Client{Path: "/nonexistent/jfrog", HomeDir: t.TempDir()}
	_, err := cli.run(context.Background(), "", "rt", "del", "repo/V1/")
	if err == nil || !strings.Contains(err.Error(), "封装层拒绝") {
		t.Fatalf("run(rt del) error = %v, want gate rejection", err)
	}
}

// TestSearchPrefixPagination seeds more remote files than two full
// pages and requires the paged search to return every one of them
// (§5: completeness by pagination behaviour, never by count==limit).
func TestSearchPrefixPagination(t *testing.T) {
	stateFile := stubEnv(t)
	files := map[string]string{}
	const total = 2*SearchPageSize + 37
	for i := 0; i < total; i++ {
		files[fmt.Sprintf("repo/V1.2.0A/f%04d.bin", i)] = fmt.Sprintf("%064x", i+1)
	}
	// A neighbour folder whose name extends the prefix segment:
	// its files ride along in the raw result and are the CALLER's
	// segment-boundary problem (§5 rule 4), not the search's.
	files["repo/V1.2.0AB/zz.bin"] = strings.Repeat("a", 64)
	stubSeed(t, stateFile, files)

	cli := &Client{Path: buildStub(t), HomeDir: t.TempDir()}
	got, err := cli.SearchPrefix(context.Background(), "repo/V1.2.0A")
	if err != nil {
		t.Fatal(err)
	}
	// Pattern is prefix + "*": V1.2.0AB matches the raw pattern too.
	if len(got) != total+1 {
		t.Fatalf("SearchPrefix returned %d files, want %d", len(got), total+1)
	}
	seen := map[string]bool{}
	for _, rf := range got {
		if seen[rf.Path] {
			t.Fatalf("duplicate path across pages: %s", rf.Path)
		}
		seen[rf.Path] = true
	}
}

// TestSearchPrefixFailureIsAnError: a failing search surfaces as an
// error (callers判「失败（无法判定）」), never as an empty result.
func TestSearchPrefixFailureIsAnError(t *testing.T) {
	stubEnv(t)
	t.Setenv("JFROG_STUB_FAIL_SEARCH", "V1.2.0A")
	cli := &Client{Path: buildStub(t), HomeDir: t.TempDir()}
	got, err := cli.SearchPrefix(context.Background(), "repo/V1.2.0A/")
	if err == nil {
		t.Fatalf("SearchPrefix with injected failure = %v files, nil error; want error", len(got))
	}
}
