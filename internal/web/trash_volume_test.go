package web

import (
	"net/http"
	"os"
	"path/filepath"
	"testing"

	"version-relay/internal/config"
	"version-relay/internal/seal"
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
