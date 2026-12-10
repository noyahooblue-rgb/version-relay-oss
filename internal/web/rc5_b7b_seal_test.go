package web

import (
	"bytes"
	"testing"

	"version-relay/internal/seal"
)

// rc5 §11.1 + §11.2: files uploaded through the browser are sealed
// from the digests streamed during the upload, without reading them.
func TestRC5B7bSealAfterUploadReadsNothing(t *testing.T) {
	srv, _, _ := newM2Server(t, "")
	ck := login(t, srv)
	csrf := csrfFor(t, srv, ck)
	for i, name := range []string{"demo-app.jar", "demo-config.xml"} {
		uploadViaHTTP(t, srv, ck, csrf, layerRelOf+"/DEMO-G-APP_V01.1Y_B71.01/"+name, bytes.Repeat([]byte{byte('a' + i)}, 200000))
	}
	// The fixture's own version folder was copied in, not uploaded:
	// it is read once (2 files). The uploaded ones must not be read.
	before := seal.ContentReads()
	sealLayerViaHTTP(t, srv, ck, csrf, layerRelOf)
	if got := seal.ContentReads() - before; got != 1 {
		t.Fatalf("seal read %d files, want 1 (only the copied-in 说明.txt)", got)
	}
}
