package upload

// M5 incremental confirmation (C6 follow-up): trash session
// folders are named "<YYYYMMDD-HHMMSS>-<tag>" — one-second
// resolution. Two deletions landing in the same second (a
// multi-batch delete loop, two quick deletions in a row) used to
// share ONE session folder, while the trash index maps a session
// to exactly one original path and restore removes the session
// folder once its item is back: the second item was stranded
// invisibly and then deleted un-restored. MoveToTrash now claims
// a unique session folder per call.

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestM5C6MoveToTrashSessionsUniquePerCall(t *testing.T) {
	root := t.TempDir()
	trashDir := filepath.Join(t.TempDir(), "trash")
	sessions := map[string]string{}
	for i := 0; i < 6; i++ {
		rel := fmt.Sprintf("项目/批次/file-%d.txt", i)
		src := filepath.Join(root, filepath.FromSlash(rel))
		if err := os.MkdirAll(filepath.Dir(src), 0o755); err != nil {
			t.Fatal(err)
		}
		content := fmt.Sprintf("content-%d", i)
		if err := os.WriteFile(src, []byte(content), 0o644); err != nil {
			t.Fatal(err)
		}
		dst, err := MoveToTrash(trashDir, src, rel, "del")
		if err != nil {
			t.Fatal(err)
		}
		relToTrash, err := filepath.Rel(trashDir, dst)
		if err != nil {
			t.Fatal(err)
		}
		sess := strings.Split(filepath.ToSlash(relToTrash), "/")[0]
		if prev, dup := sessions[sess]; dup {
			t.Fatalf("session %q shared by %q and %q — same-second deletes must not share a trash session", sess, prev, rel)
		}
		sessions[sess] = rel
		// The item landed inside its own session, content intact.
		got, err := os.ReadFile(dst)
		if err != nil {
			t.Fatal(err)
		}
		if string(got) != content {
			t.Fatalf("trashed content = %q, want %q", got, content)
		}
		// The session folder holds exactly this one item tree:
		// its only leaf file is the one just moved in.
		leaves := 0
		err = filepath.WalkDir(filepath.Join(trashDir, sess), func(p string, d os.DirEntry, err error) error {
			if err != nil {
				return err
			}
			if d.Type().IsRegular() {
				leaves++
			}
			return nil
		})
		if err != nil {
			t.Fatal(err)
		}
		if leaves != 1 {
			t.Fatalf("session %q holds %d files, want exactly 1 (its own item)", sess, leaves)
		}
		// The 15-char timestamp prefix every consumer parses is
		// intact even when a uniqueness suffix was appended.
		if len(sess) < 15 {
			t.Fatalf("session %q too short to carry the timestamp prefix", sess)
		}
		if _, err := time.ParseInLocation("20060102-150405", sess[:15], time.Local); err != nil {
			t.Fatalf("session %q lost its parseable timestamp prefix: %v", sess, err)
		}
	}
	if len(sessions) != 6 {
		t.Fatalf("got %d distinct sessions for 6 moves", len(sessions))
	}
}

// Retention cleanup vs. suffixed session names (rc1-prep
// check): CleanupTrash parses only the 15-char timestamp prefix
// and requires a "-" right after it, so a uniqueness suffix
// ("<ts>-del-2") must neither shield an expired session from
// cleanup nor endanger a fresh one.
func TestCleanupTrashHandlesSuffixedSessionNames(t *testing.T) {
	trashDir := t.TempDir()
	now := time.Now()
	old := now.Add(-30 * 24 * time.Hour).Format("20060102-150405")
	fresh := now.Format("20060102-150405")
	for _, name := range []string{old + "-del", old + "-del-2", old + "-del-3", fresh + "-del-2"} {
		dir := filepath.Join(trashDir, name, "x")
		if err := os.MkdirAll(dir, 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(dir, "f.txt"), []byte("x"), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	if n := CleanupTrash(trashDir, 7, now); n != 3 {
		t.Fatalf("CleanupTrash removed %d sessions, want 3 (all expired, suffixed or not)", n)
	}
	if _, err := os.Stat(filepath.Join(trashDir, fresh+"-del-2")); err != nil {
		t.Fatalf("fresh suffixed session must survive cleanup: %v", err)
	}
	for _, name := range []string{old + "-del", old + "-del-2", old + "-del-3"} {
		if _, err := os.Stat(filepath.Join(trashDir, name)); !os.IsNotExist(err) {
			t.Fatalf("expired session %q still present after cleanup", name)
		}
	}
}

// CleanupTrashSessions (0.8.2 backend walkthrough C-4) returns
// the NAMES of the sessions it removed, so the web layer can
// reconcile per-session metadata for exactly those sessions;
// CleanupTrash stays the count-only wrapper over it.
func TestCleanupTrashSessionsReturnsRemovedNames(t *testing.T) {
	trashDir := t.TempDir()
	now := time.Now()
	old := now.Add(-30 * 24 * time.Hour).Format("20060102-150405")
	fresh := now.Format("20060102-150405")
	want := map[string]bool{old + "-del": true, old + "-del-2": true}
	for name := range want {
		if err := os.MkdirAll(filepath.Join(trashDir, name), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.MkdirAll(filepath.Join(trashDir, fresh+"-del"), 0o755); err != nil {
		t.Fatal(err)
	}
	got := CleanupTrashSessions(trashDir, 7, now)
	if len(got) != len(want) {
		t.Fatalf("CleanupTrashSessions returned %v, want the 2 expired names", got)
	}
	for _, name := range got {
		if !want[name] {
			t.Fatalf("CleanupTrashSessions returned unexpected session %q (all: %v)", name, got)
		}
		if _, err := os.Stat(filepath.Join(trashDir, name)); !os.IsNotExist(err) {
			t.Fatalf("returned session %q was not physically removed", name)
		}
	}
	if _, err := os.Stat(filepath.Join(trashDir, fresh+"-del")); err != nil {
		t.Fatalf("fresh session must survive: %v", err)
	}
}
