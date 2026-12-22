package web

import (
	"os"
	"path/filepath"
	"testing"
)

// TestAuditSnapshotsAreAwaited: the snapshots taken after a seal used to
// run on a goroutine Close did not know about, so they could write into
// the data directory after the server had let go of it.
func TestAuditSnapshotsAreAwaited(t *testing.T) {
	srv, root, _ := newM2Server(t, "")
	blob := make([]byte, 16<<20)
	if err := os.WriteFile(filepath.Join(root, filepath.FromSlash(versionRel), "big.bin"), blob, 0o644); err != nil {
		t.Fatal(err)
	}
	srv.triggerSealedLayerDiffs(layerRelOf)
	srv.bgWG.Wait() // what Close waits for
	if !srv.diffs.HasLiveSnapshot(versionRel) {
		t.Fatal("the snapshot was still being taken when Close would have gone on")
	}

	srv.bgMu.Lock()
	srv.bgClosed = true
	srv.bgMu.Unlock()
	ran := make(chan struct{})
	srv.goBackground(func() { close(ran) })
	srv.bgWG.Wait()
	select {
	case <-ran:
		t.Error("work was started after Close began")
	default:
	}
}
