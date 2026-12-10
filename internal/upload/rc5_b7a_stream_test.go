package upload

// rc5 batch 7a (design-rc5-field-fixes §11.1): chunks that arrive in
// order are hashed while they are written, so Complete does not read
// the file again; anything else (out of order, a chunk sent twice, a
// restart) falls back to reading it once more. The digest triple goes
// to the hash sink for the seal, prechecks and JFrog to reuse.

import (
	"crypto/md5"
	"crypto/sha1"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"time"
	"testing"
)

func b7Content(n int) []byte {
	b := make([]byte, n)
	for i := range b {
		b[i] = byte(i*31 + i/1000)
	}
	return b
}

// b7CountRereads counts full-file hash passes made by Complete.
func b7CountRereads(t *testing.T) *int {
	t.Helper()
	n := new(int)
	orig := rereadHash
	rereadHash = func(p string) (string, error) {
		*n++
		return orig(p)
	}
	t.Cleanup(func() { rereadHash = orig })
	return n
}

type b7Sink struct {
	rel, abs string
	h        Digests
	calls    int
}

func (s *b7Sink) put(rel, abs string, h Digests) { s.rel, s.abs, s.h = rel, abs, h; s.calls++ }

// b7SameFile compares paths by identity: on Windows the temp root
// can come back in short (8.3) or long form.
func b7SameFile(a, b string) bool {
	fa, err1 := os.Stat(a)
	fb, err2 := os.Stat(b)
	return err1 == nil && err2 == nil && os.SameFile(fa, fb)
}

func TestRC5B7aInOrderNoReread(t *testing.T) {
	m, root, _ := newMgr(t)
	sink := &b7Sink{}
	m.SetHashSink(sink.put)
	rereads := b7CountRereads(t)
	content := b7Content(10_000)
	target := "DEMO-演示项目/DEMO/正式版本/V1/demo-app.jar"
	meta := uploadAll(t, m, "alice", target, content, 4096)
	if _, err := m.Complete(meta.ID, "alice", false); err != nil {
		t.Fatal(err)
	}
	if *rereads != 0 {
		t.Fatalf("in-order upload read the file again %d time(s)", *rereads)
	}
	want := Digests{SHA256: shaOf(content), SHA1: fmt.Sprintf("%x", sha1.Sum(content)), MD5: fmt.Sprintf("%x", md5.Sum(content))}
	if sink.calls != 1 || sink.h != want || sink.rel != target || !b7SameFile(sink.abs, filepath.Join(root, filepath.FromSlash(target))) {
		t.Fatalf("hash sink got %+v (%d calls), want %+v for %s", sink, sink.calls, want, target)
	}
}

func TestRC5B7aEmptyFileNoReread(t *testing.T) {
	m, _, _ := newMgr(t)
	rereads := b7CountRereads(t)
	meta := uploadAll(t, m, "alice", "DEMO-演示项目/DEMO/正式版本/V1/empty.txt", nil, 4096)
	if _, err := m.Complete(meta.ID, "alice", false); err != nil {
		t.Fatal(err)
	}
	if *rereads != 0 {
		t.Fatalf("empty upload read the file again %d time(s)", *rereads)
	}
}

// A wrong byte sent in order is caught by the streamed digest itself.
func TestRC5B7aInOrderMismatchCaught(t *testing.T) {
	m, _, _ := newMgr(t)
	rereads := b7CountRereads(t)
	content := b7Content(9000)
	meta, err := m.Init("alice", "DEMO-演示项目/DEMO/正式版本/V1/bad.bin", int64(len(content)), shaOf(content), 4096, "")
	if err != nil {
		t.Fatal(err)
	}
	bad := append([]byte(nil), content...)
	bad[5000] ^= 1
	for i := 0; i < meta.TotalChunks; i++ {
		end := min((i+1)*4096, len(bad))
		if _, err := m.Chunk(meta.ID, "alice", i, bad[i*4096:end]); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := m.Complete(meta.ID, "alice", false); !errors.Is(err, ErrHashMismatch) {
		t.Fatalf("Complete = %v, want hash mismatch", err)
	}
	if *rereads != 0 {
		t.Fatalf("read again %d time(s)", *rereads)
	}
}

// Out of order, a chunk sent twice, or a restart: the streamed digest
// is dropped and Complete reads the file once, as before.
func TestRC5B7aFallbackReread(t *testing.T) {
	content := b7Content(12_000)
	cases := map[string]func(t *testing.T, m *Manager, id string) *Manager{
		"out of order": func(t *testing.T, m *Manager, id string) *Manager {
			for _, i := range []int{1, 0, 2} {
				if _, err := m.Chunk(id, "alice", i, content[i*4096:min((i+1)*4096, len(content))]); err != nil {
					t.Fatal(err)
				}
			}
			return m
		},
		"chunk sent twice": func(t *testing.T, m *Manager, id string) *Manager {
			for _, i := range []int{0, 1, 1, 2} {
				if _, err := m.Chunk(id, "alice", i, content[i*4096:min((i+1)*4096, len(content))]); err != nil {
					t.Fatal(err)
				}
			}
			return m
		},
		"restart mid-upload": func(t *testing.T, m *Manager, id string) *Manager {
			if _, err := m.Chunk(id, "alice", 0, content[:4096]); err != nil {
				t.Fatal(err)
			}
			m.Close()
			m2, err := New(m.tmpDir, m.trashDir, m.st, NeverSealed{}, "SHA256SUMS.txt")
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(m2.Close)
			for _, i := range []int{1, 2} {
				if _, err := m2.Chunk(id, "alice", i, content[i*4096:min((i+1)*4096, len(content))]); err != nil {
					t.Fatal(err)
				}
			}
			return m2
		},
	}
	for name, run := range cases {
		t.Run(name, func(t *testing.T) {
			m, _, _ := newMgr(t)
			sink := &b7Sink{}
			rereads := b7CountRereads(t)
			meta, err := m.Init("alice", "DEMO-演示项目/DEMO/正式版本/V1/f.bin", int64(len(content)), shaOf(content), 4096, "")
			if err != nil {
				t.Fatal(err)
			}
			m = run(t, m, meta.ID)
			m.SetHashSink(sink.put)
			if _, err := m.Complete(meta.ID, "alice", false); err != nil {
				t.Fatal(err)
			}
			if *rereads != 1 {
				t.Fatalf("Complete read the file %d time(s), want 1", *rereads)
			}
			if sink.calls != 1 || sink.h.SHA256 != shaOf(content) {
				t.Fatalf("hash sink %+v", sink)
			}
		})
	}
}

// P2-1: Init error paths (e.g. OpenFile / Truncate / saveMeta failure)
// must not leak the background streamHash goroutine.
func TestRC5B7aInitErrorNoGoroutineLeak(t *testing.T) {
	m, _, _ := newMgr(t)
	// Point tmpDir to a subpath under an existing regular file so Init
	// fails deterministically under Linux (including root) and Windows.
	blocker := filepath.Join(t.TempDir(), "not-a-dir")
	if err := os.WriteFile(blocker, []byte("x"), 0o644); err != nil {
		t.Fatal(err)
	}
	m.tmpDir = filepath.Join(blocker, "sub")
	runtime.GC()
	time.Sleep(10 * time.Millisecond)
	before := runtime.NumGoroutine()
	const attempts = 20
	for i := 0; i < attempts; i++ {
		_, err := m.Init("alice", fmt.Sprintf("DEMO-演示项目/DEMO/正式版本/V1/fail-%d.bin", i), 1024, shaOf([]byte("x")), 4096, "")
		if err == nil {
			t.Fatalf("attempt %d: expected Init error when tmpDir is under a regular file", i)
		}
	}
	runtime.GC()
	time.Sleep(20 * time.Millisecond)
	after := runtime.NumGoroutine()
	if leaked := after - before; leaked >= attempts/2 {
		t.Fatalf("Init error leaked goroutines: before=%d after=%d (+%d for %d failed Inits)", before, after, leaked, attempts)
	}
}
