package web

import (
	"bytes"
	"math/rand"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// Waiting for a preview turn, and being refused, must not occupy one of
// the shared download streams.
func TestPkgFileIsTakenOutBeforeTheDownloadSlot(t *testing.T) {
	srv, root := newTestServerWithMaxStreams(t, 1)
	rel := "DEMO-PROJ/DEMO-BATCH/正式版本/DEMO-A.zip"
	disk := filepath.Join(root, filepath.FromSlash(rel))
	noise := make([]byte, 385<<20/8)
	rand.New(rand.NewSource(1)).Read(noise)
	inner := filepath.Join(t.TempDir(), "in.jar")
	files := map[string][]byte{"a.txt": []byte("甲")}
	for _, n := range []string{"1", "2", "3", "4", "5", "6", "7", "8"} {
		files[n+".bin"] = noise
	}
	makeZipFileOnDisk(t, inner, files)
	jar, err := os.ReadFile(inner)
	if err != nil {
		t.Fatal(err)
	}
	small := filepath.Join(t.TempDir(), "s.jar")
	makeZipFileOnDisk(t, small, map[string][]byte{"a.txt": []byte("乙")})
	sjar, _ := os.ReadFile(small)
	makeZipFileOnDisk(t, disk, map[string][]byte{"big.jar": jar, "small.jar": sjar})

	link := func(in string) string {
		return "/api/pkg/file?path=" + url.QueryEscape(rel) + "&inner=" + url.QueryEscape(in)
	}
	srv.sem <- struct{}{} // every stream busy
	rec := get(t, srv, link("big.jar!/a.txt"))
	if rec.Code != http.StatusUnprocessableEntity || !strings.Contains(rec.Body.String(), "384 MB") || !strings.Contains(rec.Body.String(), "下载整包") {
		t.Fatalf("超过上限 = %d %s", rec.Code, rec.Body.String())
	}
	if rec := get(t, srv, link("small.jar!/a.txt")); rec.Code != http.StatusServiceUnavailable || rec.Header().Get("Retry-After") == "" {
		t.Fatalf("下载并发已满时 = %d", rec.Code)
	}
	<-srv.sem
	if rec := get(t, srv, link("small.jar!/a.txt")); rec.Code != http.StatusOK || !bytes.Equal(rec.Body.Bytes(), []byte("乙")) {
		t.Fatalf("下载 = %d %q", rec.Code, rec.Body.String())
	}
	if rec := get(t, srv, "/api/pkg/status?path="+url.QueryEscape(rel)+"&inner=small.jar!/a.txt"); rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), `"idle"`) {
		t.Fatalf("状态 = %d %s", rec.Code, rec.Body.String())
	}
}
