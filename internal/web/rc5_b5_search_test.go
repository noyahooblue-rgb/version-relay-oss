package web

import (
	"encoding/json"
	"fmt"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// rc5 batch 5a (design-rc5-field-fixes §6.1): the search index is kept
// in memory and updated by write events; a search request never walks
// the disk.

func b5Ver(t *testing.T, root, rel string, files ...string) {
	t.Helper()
	abs := filepath.Join(root, filepath.FromSlash(rel))
	if err := os.MkdirAll(abs, 0o755); err != nil {
		t.Fatal(err)
	}
	for _, f := range files {
		if err := os.WriteFile(filepath.Join(abs, f), []byte("demo "+f), 0o644); err != nil {
			t.Fatal(err)
		}
	}
}

type b5Search struct {
	Indexing *bool `json:"indexing"`
	Results  []SearchHit
}

func b5Query(t *testing.T, srv *Server, q string) b5Search {
	t.Helper()
	rec := doAuthGET(t, srv, "/api/search?q="+url.QueryEscape(q), nil, "")
	var out b5Search
	if err := json.Unmarshal(rec.Body.Bytes(), &out); err != nil {
		t.Fatalf("search %q: %v %s", q, err, rec.Body.String())
	}
	return out
}

func b5Has(r b5Search, versionName string) bool {
	for _, h := range r.Results {
		if h.VersionName == versionName {
			return true
		}
	}
	return false
}

// waitFor polls cond for up to d.
func waitFor(d time.Duration, cond func() bool) bool {
	end := time.Now().Add(d)
	for {
		if cond() {
			return true
		}
		if time.Now().After(end) {
			return false
		}
		time.Sleep(50 * time.Millisecond)
	}
}

const b5Layer = "DEMO-PROJ/DEMO-B5/正式版本"

// §6.1: no disk traversal in the search request thread, also after the
// old 3-second cache would have expired.
func TestRC5B5SearchNoDiskInRequest(t *testing.T) {
	srv, root, _ := newM2Server(t, "")
	for i := 1; i <= 3; i++ {
		b5Ver(t, root, fmt.Sprintf("%s/DEMO-G-APP_V01.1Y_B50.%02d", b5Layer, i), "demo-app.jar")
	}
	srv.refreshSearchIndex(true)
	w0 := srv.searchWalks.Load()
	for round := 0; round < 2; round++ {
		for i := 0; i < 20; i++ {
			srv.SearchVersions("B50", 50)
			srv.LatestChains()
			_ = b5Query(t, srv, "demo-app")
			_ = doAuthGET(t, srv, "/api/home/chains", nil, "")
		}
		if round == 0 {
			time.Sleep(3100 * time.Millisecond)
		}
	}
	if w := srv.searchWalks.Load() - w0; w != 0 {
		t.Fatalf("search requests walked %d version folders, want 0", w)
	}
}

// §6.1: an uploaded version is searchable within 2 seconds.
func TestRC5B5UploadSearchableWithin2s(t *testing.T) {
	srv, root, _ := newM2Server(t, "")
	ck, csrf := loginAdminForTest(t, srv)
	b5Ver(t, root, b5Layer+"/DEMO-G-APP_V01.1Y_B50.01", "demo-app.jar")
	srv.reconcileSearch() // copied in after start: the reconcile finds it
	if !b5Has(b5Query(t, srv, "B50.01"), "DEMO-G-APP_V01.1Y_B50.01") {
		t.Fatal("existing version not indexed")
	}
	name := "DEMO-G-APP_V01.1Y_B50.07"
	uploadViaHTTP(t, srv, ck, csrf, b5Layer+"/"+name+"/demo-app.jar", []byte("demo jar B50.07"))
	if !waitFor(2*time.Second, func() bool { return b5Has(b5Query(t, srv, "B50.07"), name) }) {
		t.Fatal("uploaded version not searchable within 2 s")
	}
}

// §6.1: a deleted version disappears within 2 seconds.
func TestRC5B5DeleteGoneWithin2s(t *testing.T) {
	srv, root, _ := newM2Server(t, "")
	ck, csrf := loginAdminForTest(t, srv)
	name := "DEMO-G-APP_V01.1Y_B50.03"
	b5Ver(t, root, b5Layer+"/"+name, "demo-app.jar")
	b5Ver(t, root, b5Layer+"/DEMO-G-APP_V01.1Y_B50.04", "demo-app.jar")
	srv.reconcileSearch()
	if !b5Has(b5Query(t, srv, "B50.03"), name) {
		t.Fatal("version not indexed")
	}
	b3cDeleteVersion(t, srv, b5Layer+"/"+name, ck, csrf)
	if !waitFor(2*time.Second, func() bool { return !b5Has(b5Query(t, srv, "B50.03"), name) }) {
		t.Fatal("deleted version still searchable after 2 s")
	}
}

// §6.1: the periodic reconcile picks up a version copied in by hand and
// reads only directories for versions that did not change.
func TestRC5B5ReconcileExternalCopy(t *testing.T) {
	srv, root, _ := newM2Server(t, "")
	for i := 1; i <= 5; i++ {
		b5Ver(t, root, fmt.Sprintf("%s/DEMO-G-APP_V01.1Y_B51.%02d", b5Layer, i), "demo-app.jar")
	}
	srv.refreshSearchIndex(true)
	b5Ver(t, root, b5Layer+"/DEMO-G-APP_V01.1Y_B51.09", "demo-app.jar")
	w0 := srv.searchWalks.Load()
	srv.reconcileSearch()
	if !b5Has(b5Query(t, srv, "B51.09"), "DEMO-G-APP_V01.1Y_B51.09") {
		t.Fatal("hand-copied version not found after reconcile")
	}
	if w := srv.searchWalks.Load() - w0; w != 1 {
		t.Fatalf("reconcile walked %d version folders, want 1 (only the new one)", w)
	}
}

// §6.1: the response says whether the startup build is still running;
// the build indexes what was on disk when the service started.
func TestRC5B5IndexingFlag(t *testing.T) {
	srv, _, _ := newM2Server(t, "") // newM2Server puts versionRel on disk before New
	name := filepath.Base(versionRel)
	first := b5Query(t, srv, name)
	if first.Indexing == nil {
		t.Fatal("search response has no indexing flag")
	}
	if !waitFor(2*time.Second, func() bool {
		r := b5Query(t, srv, name)
		return r.Indexing != nil && !*r.Indexing && b5Has(r, name)
	}) {
		t.Fatal("startup build not finished within 2 s")
	}
}

// §6.1: 1-2 character queries match exactly what strings.Contains does
// over 10,000 versions, within 1 s.
func TestRC5B5ShortQueryParity10k(t *testing.T) {
	srv, _, _ := newM2Server(t, "")
	entries := make([]SearchIndexEntry, 10000)
	for i := range entries {
		ver := fmt.Sprintf("DEMO-G-SVC%02d_V01.1Y_B%04d.01", i%20, i)
		cl := make([]string, 200)
		for j := range cl {
			cl[j] = fmt.Sprintf("com/demo/订单/Svc%04d_%03d.class", i, j)
			if j%2 == 0 {
				cl[j] = fmt.Sprintf("com/demo/order/Svc%04d_%03d.class", i, j)
			}
		}
		entries[i] = SearchIndexEntry{VersionName: ver, VersionRel: "DEMO-PROJ/DEMO-BATCH/正式版本/" + ver,
			Files: []string{"demo-service.jar"}, Classes: cl}
	}
	srv.SeedSearchEntriesForTest(entries)
	for _, q := range []string{"订单", "B4", "b4"} {
		hits, el := srv.SearchVersions(q, 50)
		if el > time.Second {
			t.Fatalf("q=%q took %v", q, el)
		}
		var want []string
	outer:
		for _, e := range entries {
			for _, s := range append(append([]string{e.VersionName}, e.Files...), e.Classes...) {
				if strings.Contains(strings.ToLower(s), strings.ToLower(q)) {
					want = append(want, s)
					if len(want) == 50 {
						break outer
					}
				}
			}
		}
		if len(hits) != len(want) {
			t.Fatalf("q=%q: %d hits, strings.Contains gives %d", q, len(hits), len(want))
		}
		for i := range hits {
			if hits[i].Match != want[i] {
				t.Fatalf("q=%q hit %d = %q, want %q", q, i, hits[i].Match, want[i])
			}
		}
	}
}
