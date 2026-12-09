package upload

import (
	"crypto/sha256"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"version-relay/internal/store"
)

func shaOf(b []byte) string { return fmt.Sprintf("%x", sha256.Sum256(b)) }

func newMgr(t *testing.T) (*Manager, string, string) {
	t.Helper()
	root := t.TempDir()
	tmpDir := filepath.Join(t.TempDir(), "tmp")
	trashDir := filepath.Join(t.TempDir(), "trash")
	st, err := store.New(root)
	if err != nil {
		t.Fatal(err)
	}
	m, err := New(tmpDir, trashDir, st, NeverSealed{}, "SHA256SUMS.txt")
	if err != nil {
		t.Fatal(err)
	}
	// Release live sessions' .part handles before t.TempDir tries to
	// remove them — on Windows an open handle blocks the removal.
	// (Registered after the TempDir calls above, so LIFO cleanup
	// runs Close first.)
	t.Cleanup(m.Close)
	return m, root, trashDir
}

// uploadAll drives a full session: init + every chunk in order.
func uploadAll(t *testing.T, m *Manager, user, target string, content []byte, chunkSize int64) *Meta {
	t.Helper()
	meta, err := m.Init(user, target, int64(len(content)), shaOf(content), chunkSize, "")
	if err != nil {
		t.Fatal(err)
	}
	for i := 0; i < meta.TotalChunks; i++ {
		start := int64(i) * chunkSize
		end := start + chunkSize
		if end > int64(len(content)) {
			end = int64(len(content))
		}
		if _, err := m.Chunk(meta.ID, user, i, content[start:end]); err != nil {
			t.Fatalf("chunk %d: %v", i, err)
		}
	}
	return meta
}

func TestFullChainOutOfOrderAndResume(t *testing.T) {
	m, root, _ := newMgr(t)
	content := []byte("0123456789") // 10 bytes, chunks of 4 → 3 chunks
	target := "DEMO-演示项目/DEMO/正式版本/V1/app.bin"
	meta, err := m.Init("alice", target, int64(len(content)), shaOf(content), 4, "")
	if err != nil {
		t.Fatal(err)
	}
	if meta.TotalChunks != 3 {
		t.Fatalf("total chunks = %d", meta.TotalChunks)
	}
	// Out-of-order chunks are fine (WriteAt + bitmap).
	if _, err := m.Chunk(meta.ID, "alice", 2, content[8:10]); err != nil {
		t.Fatal(err)
	}
	if _, err := m.Chunk(meta.ID, "alice", 0, content[0:4]); err != nil {
		t.Fatal(err)
	}
	st, err := m.Status(meta.ID, "alice")
	if err != nil {
		t.Fatal(err)
	}
	if st.Bitmap != "101" || st.Received() != 2 {
		t.Fatalf("bitmap = %q received = %d", st.Bitmap, st.Received())
	}
	// Early complete is refused.
	if _, err := m.Complete(meta.ID, "alice", false); !errors.Is(err, ErrIncomplete) {
		t.Fatalf("early complete err = %v", err)
	}
	// Re-init with identical parameters resumes the same session.
	again, err := m.Init("alice", target, int64(len(content)), shaOf(content), 4, "")
	if err != nil {
		t.Fatal(err)
	}
	if again.ID != meta.ID || again.Bitmap != "101" {
		t.Fatalf("resume returned %+v", again)
	}
	if _, err := m.Chunk(meta.ID, "alice", 1, content[4:8]); err != nil {
		t.Fatal(err)
	}
	landed, err := m.Complete(meta.ID, "alice", false)
	if err != nil {
		t.Fatal(err)
	}
	if landed != target {
		t.Fatalf("landed = %q", landed)
	}
	got, err := os.ReadFile(filepath.Join(root, filepath.FromSlash(target)))
	if err != nil {
		t.Fatal(err)
	}
	if string(got) != string(content) {
		t.Fatalf("landed content = %q", got)
	}
	// Session is gone after landing.
	if _, err := m.Status(meta.ID, "alice"); !errors.Is(err, ErrSessionNotFound) {
		t.Fatalf("status after complete err = %v", err)
	}
}

// Close must release the .part handle without discarding the
// session: the same Manager resumes via its lazy reopen, and a
// fresh Manager over the same tmpDir recovers the session exactly
// like a service restart (the property Server.Close relies on).
func TestManagerCloseKeepsSessionsResumable(t *testing.T) {
	root := t.TempDir()
	tmpDir := filepath.Join(t.TempDir(), "tmp")
	trashDir := filepath.Join(t.TempDir(), "trash")
	st, err := store.New(root)
	if err != nil {
		t.Fatal(err)
	}
	m, err := New(tmpDir, trashDir, st, NeverSealed{}, "SHA256SUMS.txt")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(m.Close)

	content := []byte("0123456789")
	target := "DEMO-演示项目/DEMO/正式版本/V1/app.bin"
	meta, err := m.Init("alice", target, int64(len(content)), shaOf(content), 4, "")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := m.Chunk(meta.ID, "alice", 0, content[:4]); err != nil {
		t.Fatal(err)
	}
	m.Close()

	// Same manager: remaining chunks still land (handle reopened).
	for i := 1; i < meta.TotalChunks; i++ {
		start := int64(i) * 4
		end := start + 4
		if end > int64(len(content)) {
			end = int64(len(content))
		}
		if _, err := m.Chunk(meta.ID, "alice", i, content[start:end]); err != nil {
			t.Fatalf("chunk %d after Close: %v", i, err)
		}
	}
	m.Close()

	// Fresh manager (restart): the session is recovered with its
	// bitmap intact and can complete.
	m2, err := New(tmpDir, trashDir, st, NeverSealed{}, "SHA256SUMS.txt")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(m2.Close)
	st2, err := m2.Status(meta.ID, "alice")
	if err != nil {
		t.Fatal(err)
	}
	if st2.Received() != meta.TotalChunks {
		t.Fatalf("recovered bitmap received = %d, want %d", st2.Received(), meta.TotalChunks)
	}
	if _, err := m2.Complete(meta.ID, "alice", false); err != nil {
		t.Fatalf("complete after restart recovery: %v", err)
	}
	got, err := os.ReadFile(filepath.Join(root, filepath.FromSlash(target)))
	if err != nil {
		t.Fatal(err)
	}
	if string(got) != string(content) {
		t.Fatalf("landed content = %q", got)
	}
}

func TestInitValidation(t *testing.T) {
	m, _, _ := newMgr(t)
	if _, err := m.Init("alice", "a/b.txt", 1, "xyz", 4, ""); err == nil {
		t.Fatal("bad sha accepted")
	}
	if _, err := m.Init("alice", "a/SHA256SUMS.txt", 1, shaOf([]byte("x")), 4, ""); err == nil {
		t.Fatal("manifest-name target accepted")
	}
	if _, err := m.Init("alice", "../evil.txt", 1, shaOf([]byte("x")), 4, ""); err == nil {
		t.Fatal("traversal target accepted")
	}
	if _, err := m.Init("alice", "a/.hidden.txt", 1, shaOf([]byte("x")), 4, ""); err == nil {
		t.Fatal("hidden target accepted")
	}
	if _, err := m.Init("alice", "a/big.bin", 1<<62, shaOf([]byte("x")), 4, ""); !errors.Is(err, ErrInsufficient) {
		t.Fatalf("huge init err = %v, want 507 ErrInsufficient", err)
	}
}

func TestHashMismatchKeepsTemp(t *testing.T) {
	m, root, _ := newMgr(t)
	content := []byte("abcdefgh")
	meta, err := m.Init("alice", "v/f.bin", int64(len(content)), shaOf([]byte("XXXXXXXX")), 4, "")
	if err != nil {
		t.Fatal(err)
	}
	for i := 0; i < meta.TotalChunks; i++ {
		if _, err := m.Chunk(meta.ID, "alice", i, content[i*4:(i+1)*4]); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := m.Complete(meta.ID, "alice", false); !errors.Is(err, ErrHashMismatch) {
		t.Fatalf("complete err = %v", err)
	}
	if _, err := os.Stat(filepath.Join(root, "v", "f.bin")); !os.IsNotExist(err) {
		t.Fatal("mismatched file was landed")
	}
	if _, err := os.Stat(m.partPath(meta.ID)); err != nil {
		t.Fatal("temp file not kept after hash mismatch")
	}
	st, _ := m.Status(meta.ID, "alice")
	if st.State != "hash_mismatch" {
		t.Fatalf("state = %q", st.State)
	}
}

func TestConcurrentChunksSameSession(t *testing.T) {
	m, root, _ := newMgr(t)
	content := []byte(strings.Repeat("0123456789abcdef", 256)) // 4096 bytes
	meta, err := m.Init("alice", "v/big.bin", int64(len(content)), shaOf(content), 256, "")
	if err != nil {
		t.Fatal(err)
	}
	var wg sync.WaitGroup
	errs := make(chan error, meta.TotalChunks)
	for i := 0; i < meta.TotalChunks; i++ {
		wg.Add(1)
		go func(idx int) {
			defer wg.Done()
			start := int64(idx) * 256
			_, err := m.Chunk(meta.ID, "alice", idx, content[start:start+256])
			errs <- err
		}(i)
	}
	wg.Wait()
	close(errs)
	for err := range errs {
		if err != nil {
			t.Fatal(err)
		}
	}
	if _, err := m.Complete(meta.ID, "alice", false); err != nil {
		t.Fatal(err)
	}
	got, _ := os.ReadFile(filepath.Join(root, "v", "big.bin"))
	if shaOf(got) != shaOf(content) {
		t.Fatal("concurrent upload content corrupted")
	}
}

func TestOverwriteBackupToTrash(t *testing.T) {
	m, root, trashDir := newMgr(t)
	target := "v/rel.bin"
	meta1 := uploadAll(t, m, "alice", target, []byte("version-one"), 4)
	if _, err := m.Complete(meta1.ID, "alice", false); err != nil {
		t.Fatal(err)
	}
	meta2 := uploadAll(t, m, "alice", target, []byte("version-two!"), 4)
	if _, err := m.Complete(meta2.ID, "alice", false); !errors.Is(err, ErrTargetExists) {
		t.Fatalf("overwrite without confirm err = %v", err)
	}
	// The session survives the 409: confirming lands the new content
	// and the old bytes land in the trash area.
	if _, err := m.Complete(meta2.ID, "alice", true); err != nil {
		t.Fatal(err)
	}
	got, _ := os.ReadFile(filepath.Join(root, "v", "rel.bin"))
	if string(got) != "version-two!" {
		t.Fatalf("content = %q", got)
	}
	found := false
	filepath.Walk(trashDir, func(p string, info os.FileInfo, err error) error {
		if err == nil && !info.IsDir() {
			if b, err := os.ReadFile(p); err == nil && string(b) == "version-one" {
				found = true
			}
		}
		return nil
	})
	if !found {
		t.Fatal("old version not found in trash area")
	}
}

func TestOwnershipAndChunkSize(t *testing.T) {
	m, _, _ := newMgr(t)
	meta, err := m.Init("alice", "v/f.bin", 8, shaOf([]byte("abcdefgh")), 4, "")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := m.Status(meta.ID, "mallory"); !errors.Is(err, ErrSessionNotFound) {
		t.Fatalf("foreign status err = %v", err)
	}
	if _, err := m.Chunk(meta.ID, "mallory", 0, []byte("abcd")); !errors.Is(err, ErrSessionNotFound) {
		t.Fatalf("foreign chunk err = %v", err)
	}
	if _, err := m.Chunk(meta.ID, "alice", 0, []byte("abc")); err == nil {
		t.Fatal("short chunk accepted")
	}
	if _, err := m.Chunk(meta.ID, "alice", 5, []byte("abcd")); err == nil {
		t.Fatal("out-of-range chunk accepted")
	}
	if err := m.Abort(meta.ID, "alice"); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(m.partPath(meta.ID)); !os.IsNotExist(err) {
		t.Fatal("abort left the temp file behind")
	}
}

func TestCleanupExpiredAndOrphans(t *testing.T) {
	m, _, _ := newMgr(t)
	meta, err := m.Init("alice", "v/f.bin", 4, shaOf([]byte("abcd")), 4, "")
	if err != nil {
		t.Fatal(err)
	}
	orphan := filepath.Join(m.tmpDir, "deadbeefdeadbeefdeadbeefdeadbeef.part")
	if err := os.WriteFile(orphan, []byte("junk"), 0o644); err != nil {
		t.Fatal(err)
	}
	if removed := m.CleanupExpired(time.Now(), 24*time.Hour); removed != 0 {
		t.Fatalf("fresh entries removed = %d", removed)
	}
	// Age the orphan past the TTL: it goes, the live session stays.
	old := time.Now().Add(-48 * time.Hour)
	os.Chtimes(orphan, old, old)
	if removed := m.CleanupExpired(time.Now(), 24*time.Hour); removed != 1 {
		t.Fatalf("orphan cleanup removed = %d, want 1", removed)
	}
	if _, err := m.Status(meta.ID, "alice"); err != nil {
		t.Fatalf("live session hurt by orphan cleanup: %v", err)
	}
	// Past the TTL the session itself expires.
	if removed := m.CleanupExpired(time.Now().Add(25*time.Hour), 24*time.Hour); removed < 1 {
		t.Fatalf("expired session cleanup removed = %d, want >= 1", removed)
	}
	if _, err := m.Status(meta.ID, "alice"); !errors.Is(err, ErrSessionNotFound) {
		t.Fatalf("expired session status err = %v", err)
	}
}

func TestCaseCollisionRejected(t *testing.T) {
	m, root, _ := newMgr(t)
	if err := os.MkdirAll(filepath.Join(root, "DEMO-演示项目", "DEMO", "正式版本", "V1"), 0o755); err != nil {
		t.Fatal(err)
	}
	meta := uploadAll(t, m, "alice", "DEMO-演示项目/DEMO/正式版本/v1/app.bin", []byte("data"), 4)
	if _, err := m.Complete(meta.ID, "alice", false); !errors.Is(err, ErrConflict) {
		t.Fatalf("case-collision complete err = %v", err)
	}
}
