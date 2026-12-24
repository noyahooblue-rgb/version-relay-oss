package web

import (
	"archive/zip"
	"bytes"
	"encoding/json"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"testing"

	"net/url"

	"golang.org/x/text/encoding/simplifiedchinese"
)

func getMap(t *testing.T, srv *Server, target string) map[string]any {
	t.Helper()
	rec := get(t, srv, target)
	var m map[string]any
	if err := json.Unmarshal(rec.Body.Bytes(), &m); err != nil || rec.Code != http.StatusOK {
		t.Fatalf("%s: %d %s", target, rec.Code, rec.Body.String())
	}
	return m
}

// Every link the listing gives out must work, whatever the name looks
// like: browser → URL → handler → archive.
func TestEveryListedInnerFileCanBeOpened(t *testing.T) {
	srv, root := newTestServer(t)
	rel := "DEMO-PROJ/DEMO-BATCH/正式版本/DEMO-G-APP_V01.1Y_B44.10/p.zip"
	names := []string{"脚本/建表.sql", "a..b/c..d.txt", " 前后有空格 .txt", "50%&a=b#c+d?.txt", "x.txt "}
	var buf bytes.Buffer
	zw := zip.NewWriter(&buf)
	for _, n := range names {
		raw, _ := simplifiedchinese.GB18030.NewEncoder().String(n)
		w, err := zw.CreateHeader(&zip.FileHeader{Name: raw, NonUTF8: true})
		if err != nil {
			t.Fatal(err)
		}
		fmt.Fprint(w, "content of ", n)
	}
	if err := zw.Close(); err != nil {
		t.Fatal(err)
	}
	p := filepath.Join(root, filepath.FromSlash(rel))
	if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(p, buf.Bytes(), 0o644); err != nil {
		t.Fatal(err)
	}

	seen := map[string]bool{}
	var walk func(dir string)
	walk = func(dir string) {
		m := getMap(t, srv, "/api/pkg/tree?path="+url.QueryEscape(rel)+"&dir="+url.QueryEscape(dir))
		if m["warnings"] != nil {
			t.Errorf("%q: %v", dir, m["warnings"])
		}
		for _, x := range m["entries"].([]any) {
			e := x.(map[string]any)
			inner := e["path"].(string)
			if e["is_dir"] == true {
				walk(inner)
				continue
			}
			seen[inner] = true
			for _, link := range []string{e["download_url"].(string), e["permalink"].(string)} {
				if rec := get(t, srv, link); rec.Code != http.StatusOK || rec.Body.String() != "content of "+inner {
					t.Errorf("%s: %d %q", link, rec.Code, rec.Body.String())
				}
			}
			getMap(t, srv, "/api/pkg/preview?path="+url.QueryEscape(rel)+"&inner="+url.QueryEscape(inner))
		}
	}
	walk("")
	for _, n := range names {
		if !seen[n] {
			t.Errorf("没有列出 %q", n)
		}
	}
	if rec := get(t, srv, "/api/pkg/tree?path="+url.QueryEscape(rel)+"&dir="+url.QueryEscape("a/../b")); rec.Code != http.StatusBadRequest {
		t.Errorf("..: %d", rec.Code)
	}
}

// Many matching versions used to use up the one limit, and files and
// classes were not found at all.
func TestSearchLimitsEachKindAndSaysSo(t *testing.T) {
	srv, _ := newTestServer(t)
	var es []SearchIndexEntry
	for i := range 60 {
		n := fmt.Sprintf("DEMO-G-APP_V01.1Y_B%02d", i)
		es = append(es, SearchIndexEntry{VersionName: n, VersionRel: "DEMO-PROJ/DEMO-BATCH/正式版本/" + n})
	}
	es[59].Files, es[59].Classes = []string{"demo-app.jar"}, []string{"demo/App.class"}
	srv.SeedSearchEntriesForTest(es)
	m := getMap(t, srv, "/api/search?q=app")
	if more := m["more"].(map[string]any); len(more) != 1 || more["version"] != true {
		t.Errorf("more = %v", more)
	}
	if n := len(m["results"].([]any)); n != 52 {
		t.Errorf("%d 条，应为 50 个版本加 1 个文件、1 个类", n)
	}
}

func TestLargeFolderComesInParts(t *testing.T) {
	srv, root := newTestServer(t)
	rel := "DEMO-PROJ/DEMO-BATCH/正式版本/DEMO-G-APP_V01.1Y_B44.10/p.zip"
	var buf bytes.Buffer
	zw := zip.NewWriter(&buf)
	for i := range pkgTreeRows + 5 {
		if _, err := zw.Create(fmt.Sprintf("d/%05d", i)); err != nil {
			t.Fatal(err)
		}
	}
	if err := zw.Close(); err != nil {
		t.Fatal(err)
	}
	p := filepath.Join(root, filepath.FromSlash(rel))
	if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(p, buf.Bytes(), 0o644); err != nil {
		t.Fatal(err)
	}
	seen := map[string]bool{}
	for _, c := range []struct{ offset, n int }{{0, pkgTreeRows}, {pkgTreeRows, 5}, {pkgTreeRows + 5, 0}, {1 << 40, 0}, {-1, pkgTreeRows}} {
		m := getMap(t, srv, fmt.Sprintf("/api/pkg/tree?path=%s&dir=d&offset=%d", url.QueryEscape(rel), c.offset))
		es := m["entries"].([]any)
		if len(es) != c.n || m["total"] != float64(pkgTreeRows+5) {
			t.Errorf("offset %d: %d of %v", c.offset, len(es), m["total"])
		}
		for _, x := range es {
			seen[x.(map[string]any)["path"].(string)] = true
		}
	}
	if len(seen) != pkgTreeRows+5 {
		t.Errorf("%d 个", len(seen))
	}
}
