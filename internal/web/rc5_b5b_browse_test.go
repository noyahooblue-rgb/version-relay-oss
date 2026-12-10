package web

import (
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// rc5 batch 5b (design-rc5-field-fixes §17): browsing a sealed layer no
// longer walks the whole layer on every page; write events, the
// manifest file and the reconcile still invalidate it, and verify
// always recomputes.

func b5bSealed(t *testing.T) (*Server, string) {
	t.Helper()
	srv, root, _ := newM2Server(t, "")
	ck := login(t, srv)
	csrf := csrfFor(t, srv, ck)
	sealLayerViaHTTP(t, srv, ck, csrf, layerRelOf)
	return srv, root
}

func b5bPage(t *testing.T, srv *Server, rel string) string {
	t.Helper()
	segs := strings.Split(rel, "/")
	for i := range segs {
		segs[i] = url.PathEscape(segs[i])
	}
	rec := doAuthGET(t, srv, "/browse/"+strings.Join(segs, "/")+"/", nil, "")
	if rec.Code != 200 {
		t.Fatalf("GET /browse/%s = %d", rel, rec.Code)
	}
	return rec.Body.String()
}

func TestRC5B5bSealedBrowseNoWalk(t *testing.T) {
	srv, _ := b5bSealed(t)
	_ = b5bPage(t, srv, layerRelOf)
	_ = b5bPage(t, srv, versionRel)
	w0 := srv.seals.LayerWalks()
	for i := 0; i < 10; i++ {
		_ = b5bPage(t, srv, layerRelOf)
		_ = b5bPage(t, srv, versionRel)
	}
	if w := srv.seals.LayerWalks() - w0; w != 0 {
		t.Fatalf("20 page views of a sealed layer walked it %d times, want 0", w)
	}
}

func TestRC5B5bManifestChangeSeenWithoutEvent(t *testing.T) {
	srv, root := b5bSealed(t)
	_ = b5bPage(t, srv, layerRelOf)
	man := filepath.Join(root, filepath.FromSlash(layerRelOf), srv.seals.ManifestName())
	_ = os.Chmod(man, 0o644)
	if err := os.WriteFile(man, []byte("0000  forged\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(b5bPage(t, srv, layerRelOf), "banner-seal-tampered") {
		t.Fatal("rewritten manifest not reported on the next page view")
	}
}

func b5bTouchVersion(t *testing.T, root string) {
	t.Helper()
	dir := filepath.Join(root, filepath.FromSlash(versionRel))
	_ = os.Chmod(dir, 0o755)
	if err := os.WriteFile(filepath.Join(dir, "手工拷入.txt"), []byte("demo\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	future := time.Now().Add(5 * time.Second)
	_ = os.Chtimes(dir, future, future)
}

func TestRC5B5bWriteEventInvalidates(t *testing.T) {
	srv, root := b5bSealed(t)
	_ = b5bPage(t, srv, layerRelOf)
	b5bTouchVersion(t, root)
	srv.searchDirty(versionRel)
	if !strings.Contains(b5bPage(t, srv, layerRelOf), "banner-seal-stale") {
		t.Fatal("layer changed under a write event still shown as sealed and intact")
	}
}

func TestRC5B5bReconcileInvalidates(t *testing.T) {
	srv, root := b5bSealed(t)
	srv.refreshSearchIndex(true)
	_ = b5bPage(t, srv, layerRelOf)
	b5bTouchVersion(t, root)
	srv.reconcileSearch()
	if !strings.Contains(b5bPage(t, srv, layerRelOf), "banner-seal-stale") {
		t.Fatal("hand change in a sealed layer not seen after the reconcile")
	}
}
