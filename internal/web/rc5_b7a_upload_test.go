package web

import (
	"bytes"
	"os"
	"path/filepath"
	"testing"
)

// rc5 §11.1: a browser upload leaves its digests in the hash cache, so
// the JFrog precheck / seal of that file does not read it again.
func TestRC5B7aUploadFillsHashCache(t *testing.T) {
	srv, root, _ := newM2Server(t, "")
	ck := login(t, srv)
	csrf := csrfFor(t, srv, ck)
	content := bytes.Repeat([]byte("DEMO-b7a "), 300000)
	target := versionRel + "/demo-app.jar"
	uploadViaHTTP(t, srv, ck, csrf, target, content)
	abs := filepath.Join(root, filepath.FromSlash(target))
	if fi, err := os.Stat(abs); err != nil || fi.Size() != int64(len(content)) {
		t.Fatalf("landed file: %v", err)
	}
	h0, m0 := srv.HashCache().Stats()
	h, err := srv.HashCache().Hashes(abs, target)
	if err != nil {
		t.Fatal(err)
	}
	h1, m1 := srv.HashCache().Stats()
	if h1 != h0+1 || m1 != m0 || h.SHA1 == "" || h.MD5 == "" {
		t.Fatalf("hash cache after upload: hits %d->%d misses %d->%d, %+v", h0, h1, m0, m1, h)
	}
}
