package web

import (
	"os"
	"path/filepath"
	"testing"
	"time"

	"version-relay/internal/users"
)

// Redesign D6: a trash session flagged for manual review (a cross-disk
// move that could not be fully rolled back, or a re-seal that could not
// move the item back) holds the only copy of partially moved data. The
// retention purge must never remove it on its own; only a person
// (restore / empty) may.
func TestRedesignD6RetentionKeepsSessionsNeedingReview(t *testing.T) {
	srv, _, _ := newM2Server(t, "")
	now := time.Now()
	old := now.Add(-400 * 24 * time.Hour)
	review := old.Format("20060102-150405") + "-del"
	normal := old.Add(time.Second).Format("20060102-150405") + "-del"
	for _, name := range []string{review, normal} {
		if err := os.MkdirAll(filepath.Join(srv.trashDir, name, "x"), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	srv.trashIdx.recordReplace(review, versionRel, trashNoteMoveRollbackFailed, users.Operator{})
	srv.trashIdx.record(normal, versionRel, users.Operator{Login: "op1", Name: "操作员甲"})

	if n := srv.purgeTrashRetention(now); n != 1 {
		t.Fatalf("purge removed %d sessions, want 1 (only the normal expired one)", n)
	}
	if _, err := os.Stat(filepath.Join(srv.trashDir, review)); err != nil {
		t.Fatalf("session needing manual review was purged: %v", err)
	}
	if _, ok := srv.trashIdx.lookup(review); !ok {
		t.Fatal("index entry of the review session was forgotten")
	}
	if _, err := os.Stat(filepath.Join(srv.trashDir, normal)); !os.IsNotExist(err) {
		t.Fatalf("normal expired session still present: %v", err)
	}
}
