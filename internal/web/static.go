package web

import (
	"bytes"
	"compress/gzip"
	"crypto/sha256"
	"encoding/hex"
	"io/fs"
	"net/http"
	"path"
	"strings"
	"time"
)

// staticHandler serves the embedded web/static tree. The files only
// change with the program, but every page visit used to download all of
// them again: embedded files have no modification time, so the standard
// file server sends no validator. Here every file carries the digest of
// its content as its ETag and "no-cache", which means: keep it, ask
// before use. An unchanged file costs a 304 without a body, and after an
// upgrade the next visit gets the new file — there is no stale window
// and no version in the addresses.
//
// Text files are sent gzipped (compressed once, at start).
type staticHandler struct{ files map[string]*staticFile }

type staticFile struct {
	ctype    string
	raw, gz  []byte // gz is nil when compressing does not pay
	etag     string
	etagGzip string
}

// staticTypes: not mime.TypeByExtension, which on Windows reads the
// registry, where other software may have re-registered ".js".
var staticTypes = map[string]string{
	".js": "text/javascript; charset=utf-8", ".css": "text/css; charset=utf-8",
	".html": "text/html; charset=utf-8", ".json": "application/json", ".map": "application/json",
	".txt": "text/plain; charset=utf-8", ".svg": "image/svg+xml", ".wasm": "application/wasm",
	".png": "image/png", ".ico": "image/x-icon", ".woff2": "font/woff2",
}

func newStaticHandler(fsys fs.FS) (*staticHandler, error) {
	h := &staticHandler{files: map[string]*staticFile{}}
	err := fs.WalkDir(fsys, ".", func(p string, d fs.DirEntry, err error) error {
		if err != nil || d.IsDir() {
			return err
		}
		raw, err := fs.ReadFile(fsys, p)
		if err != nil {
			return err
		}
		sum := sha256.Sum256(raw)
		tag := hex.EncodeToString(sum[:16])
		f := &staticFile{raw: raw, ctype: staticTypes[path.Ext(p)], etag: `"` + tag + `"`, etagGzip: `"` + tag + `-gz"`}
		if f.ctype == "" {
			f.ctype = http.DetectContentType(raw)
		}
		var buf bytes.Buffer
		zw, err := gzip.NewWriterLevel(&buf, gzip.BestCompression)
		if err != nil {
			return err
		}
		if _, err := zw.Write(raw); err != nil {
			return err
		}
		if err := zw.Close(); err != nil {
			return err
		}
		if buf.Len() < len(raw)*9/10 {
			f.gz = buf.Bytes()
		}
		h.files[p] = f
		return nil
	})
	return h, err
}

func (h *staticHandler) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	f := h.files[strings.TrimPrefix(r.URL.Path, "/")]
	if f == nil {
		http.NotFound(w, r)
		return
	}
	hd := w.Header()
	hd.Set("Content-Type", f.ctype)
	hd.Set("X-Content-Type-Options", "nosniff")
	hd.Set("Cache-Control", "no-cache")
	body, etag := f.raw, f.etag
	if f.gz != nil {
		hd.Set("Vary", "Accept-Encoding")
		if r.Header.Get("Range") == "" && acceptsGzip(r) {
			body, etag = f.gz, f.etagGzip
			hd.Set("Content-Encoding", "gzip")
		}
	}
	hd.Set("ETag", etag)
	// Answers If-None-Match and ranges.
	http.ServeContent(w, r, "", time.Time{}, bytes.NewReader(body))
}

// acceptsGzip reports whether the client lists gzip without "q=0".
func acceptsGzip(r *http.Request) bool {
	for _, part := range strings.Split(r.Header.Get("Accept-Encoding"), ",") {
		name, q, _ := strings.Cut(strings.TrimSpace(part), ";")
		if !strings.EqualFold(strings.TrimSpace(name), "gzip") {
			continue
		}
		q = strings.ReplaceAll(q, " ", "")
		return q != "q=0" && !strings.HasPrefix(q, "q=0.000") && q != "q=0.0" && q != "q=0.00"
	}
	return false
}
