package web

import (
	"bytes"
	"compress/gzip"
	"io"
	"io/fs"
	"net/http"
	"net/http/httptest"
	"testing"

	webassets "version-relay/web"
)

func staticGet(h http.Handler, p string, hdr map[string]string) *httptest.ResponseRecorder {
	r := httptest.NewRequest(http.MethodGet, p, nil)
	for k, v := range hdr {
		r.Header.Set(k, v)
	}
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, r)
	return rec
}

// TestAuditStaticRevisitTransfersNothing: every embedded file is served
// whole and correct, compressed when asked for, and a second visit gets
// 304 without a body.
func TestAuditStaticRevisitTransfersNothing(t *testing.T) {
	srv, _ := auditSealedServer(t, 1)
	h := srv.Handler()
	sub, _ := fs.Sub(webassets.FS, "static")
	var raw, sent, again int
	err := fs.WalkDir(sub, ".", func(p string, d fs.DirEntry, err error) error {
		if err != nil || d.IsDir() {
			return err
		}
		want, _ := fs.ReadFile(sub, p)
		plain := staticGet(h, "/static/"+p, nil)
		if plain.Code != 200 || !bytes.Equal(plain.Body.Bytes(), want) || plain.Header().Get("Content-Encoding") != "" {
			t.Errorf("%s: plain answer wrong (%d)", p, plain.Code)
		}
		z := staticGet(h, "/static/"+p, map[string]string{"Accept-Encoding": "gzip, deflate"})
		got := z.Body.Bytes()
		raw, sent = raw+len(want), sent+len(got)
		if z.Header().Get("Content-Encoding") == "gzip" {
			zr, err := gzip.NewReader(bytes.NewReader(got))
			if err != nil {
				t.Fatal(err)
			}
			got, _ = io.ReadAll(zr)
		}
		if !bytes.Equal(got, want) {
			t.Errorf("%s: compressed answer differs", p)
		}
		tag := z.Header().Get("ETag")
		if tag == "" || tag == plain.Header().Get("ETag") && z.Header().Get("Content-Encoding") != "" {
			t.Errorf("%s: ETag %q", p, tag)
		}
		re := staticGet(h, "/static/"+p, map[string]string{"Accept-Encoding": "gzip, deflate", "If-None-Match": tag})
		if re.Code != http.StatusNotModified {
			t.Errorf("%s: revisit = %d", p, re.Code)
		}
		again += re.Body.Len()
		// The tag of an older program version does not match.
		if old := staticGet(h, "/static/"+p, map[string]string{"If-None-Match": `"0123"`}); old.Code != 200 {
			t.Errorf("%s: outdated tag = %d", p, old.Code)
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	if again != 0 || sent > raw/2 {
		t.Errorf("raw %d, first visit %d, revisit %d bytes", raw, sent, again)
	}
	for _, p := range []string{"/static/", "/static/dist/", "/static/nope.js", "/static/../templates/login.html"} {
		if rec := staticGet(h, p, nil); rec.Code == 200 {
			t.Errorf("%s = 200", p)
		}
	}
	if rec := staticGet(h, "/static/app.js", map[string]string{"Accept-Encoding": "gzip;q=0"}); rec.Header().Get("Content-Encoding") != "" {
		t.Error("gzip sent although refused")
	}
	if rec := staticGet(h, "/static/app.js", map[string]string{"Accept-Encoding": "gzip", "Range": "bytes=0-9"}); rec.Code != 206 || rec.Body.Len() != 10 || rec.Header().Get("Content-Encoding") != "" {
		t.Errorf("range: %d, %d bytes", rec.Code, rec.Body.Len())
	}
}
