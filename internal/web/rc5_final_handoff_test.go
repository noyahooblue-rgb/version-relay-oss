package web

// Atlas acceptance test for rc5 final-review P2-2 (qm7zsdrk #472):
// a read-only handoff file must not leave a read-only orphan in
// staging. The post-rename re-check branch is defense-in-depth (the
// pre-check refuses the same conditions first), so this covers the
// reachable paths: successful claim of a 0444 file (staged copy is
// writable/deletable, incl. on Windows) and a 422 refusal leaving
// nothing in staging.

import (
	"net/http"
	"os"
	"path/filepath"
	"testing"
)

func stagingFiles(t *testing.T, root string) []string {
	t.Helper()
	var out []string
	_ = filepath.Walk(root, func(p string, fi os.FileInfo, err error) error {
		if err == nil && fi.Mode().IsRegular() && filepath.Base(p) == "app.jar" {
			out = append(out, p)
		}
		return nil
	})
	return out
}

func TestFinalHandoffReadOnlyNoOrphan(t *testing.T) {
	e := newP1bEnv(t, true)
	tok := e.token("demo-bot", `"ingest","read"`)
	target := p1aLayer + "/DEMO-ABC-V1.2.6-20260101"
	sid := e.session(tok, target, "app.jar", "DEMO-PAYLOAD")

	// 422 refusal (hard link, read-only): nothing lands in staging.
	src := e.put("hl/app.jar", "DEMO-PAYLOAD")
	if err := os.Link(src, filepath.Join(e.handoff, "hl", "second.jar")); err == nil {
		if code, c := e.claim(tok, sid, "app.jar", "hl/app.jar"); code != http.StatusUnprocessableEntity {
			t.Fatalf("hard-linked claim = %d %s, want 422", code, c)
		}
		if got := stagingFiles(t, e.dataDir); len(got) != 0 {
			t.Fatalf("staging orphans after 422: %v", got)
		}
	}

	// Successful claim of a read-only file: staged copy must be
	// deletable (Windows read-only delete is the P2-2 failure mode).
	e.put("ok/app.jar", "DEMO-PAYLOAD")
	if code, c := e.claim(tok, sid, "app.jar", "ok/app.jar"); code != http.StatusOK {
		t.Fatalf("claim = %d %s", code, c)
	}
	staged := stagingFiles(t, e.dataDir)
	if len(staged) != 1 {
		t.Fatalf("staged files = %v, want 1", staged)
	}
	if err := os.Remove(staged[0]); err != nil {
		t.Fatalf("staged read-only orphan cannot be removed: %v", err)
	}
}
