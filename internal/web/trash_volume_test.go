package web

import (
	"encoding/json"
	"net/http"
	"os"
	"path/filepath"
	"testing"

	"version-relay/internal/config"
	"version-relay/internal/seal"
	"version-relay/internal/upload"
)

// 0.9.3: the trash on another volume than the storage root, for real.
func otherVolumeTrash(t *testing.T, srv *Server) {
	t.Helper()
	const shm = "/dev/shm"
	if _, err := os.Stat(shm); err != nil || config.SameVolume(shm, srv.cfg.Storage.Root) {
		t.Skip("no second volume here")
	}
	dir, err := os.MkdirTemp(shm, "vr-test-")
	if err != nil {
		t.Skip(err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(dir) })
	srv.trashDir = filepath.Join(dir, "trash")
}

func TestRestoreFromTrashOnAnotherVolume(t *testing.T) {
	w := newWinEnv(t, seal.UnsealAppend)
	otherVolumeTrash(t, w.srv)
	for _, v := range []string{w.v1, w.v3} { // locked in the window; new
		if rec := w.del(v); rec.Code != http.StatusOK {
			t.Fatalf("delete %s = %d %s", v, rec.Code, rec.Body.String())
		}
		if rec := w.restore(w.sessionOf(v)); rec.Code != http.StatusOK {
			t.Fatalf("restore %s = %d %s", v, rec.Code, rec.Body.String())
		}
		if !w.onDisk(v) {
			t.Fatalf("%s is not back", v)
		}
	}
	if !fileReadOnly(t, w.abs(w.v1+"/a.jar")) || w.read(w.v1+"/a.jar") != "DEMO-V1" {
		t.Fatal("the locked version must come back read-only and unchanged")
	}
	if left, _ := os.ReadDir(w.srv.trashDir); len(left) != 0 {
		t.Fatalf("trash not empty: %v", left)
	}
	if err := w.reseal(); err != nil {
		t.Fatal(err)
	}
}

// The only copy goes back at the start, and the books follow.
func TestSweepRestoresBooksTheVersion(t *testing.T) {
	w := newWinEnv(t, seal.UnsealAppend)
	before := w.srv.space.Used()
	if rec := w.del(w.v3); rec.Code != http.StatusOK {
		t.Fatalf("delete = %d", rec.Code)
	}
	sess := w.sessionOf(w.v3)
	src := filepath.Join(w.srv.trashDir, sess, filepath.FromSlash(w.v3))
	tmp := filepath.Join(w.srv.cfg.Storage.TmpDir, ".vr-restore-1")
	if err := os.MkdirAll(tmp, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Rename(src, filepath.Join(tmp, "item")); err != nil {
		t.Fatal(err)
	}
	note, _ := json.Marshal(upload.RestoreFrom{Src: src, Dst: w.abs(w.v3)})
	if err := os.WriteFile(filepath.Join(tmp, "restore.json"), note, 0o644); err != nil {
		t.Fatal(err)
	}
	w.srv.sweepRestores()
	if _, booked := w.srv.trashIdx.lookup(sess); booked || !w.onDisk(w.v3) || w.srv.space.Used() != before {
		t.Fatalf("booked=%v on disk=%v used=%d, want %d", booked, w.onDisk(w.v3), w.srv.space.Used(), before)
	}
}
