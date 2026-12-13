package jfrog

// rc6 B3 acceptance evidence (PR #34, items 2 and 3 of the supplement):
//
//   - Item 2 (acceptance criterion 4): on the CLI path, a file whose
//     content JFrog already holds is deployed by checksum (秒传); its
//     bytes must not count toward the transfer speed, and the
//     diagnosis conclusion must not call the network the limit
//     (网络到顶) on the strength of the hit.
//   - Item 3: the existing-content AQL lookup as a Deploy/Read
//     (non-admin) account sees it, with the HTTP status codes printed.
//     There are no real JFrog credentials in CI, so this uses a stub
//     that reproduces Artifactory's documented behaviour for such an
//     account: an AQL query whose include list lacks repo, path or
//     name is refused with 403; the shipped query (which includes
//     them) is answered 200.

import (
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// deployReadStub stands in for Artifactory queried by a Deploy/Read
// account. It records every status code it returns so the test log
// carries the evidence.
func deployReadStub(t *testing.T, statuses *[]int) *httptest.Server {
	t.Helper()
	return httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		reply := func(code int, payload string) {
			*statuses = append(*statuses, code)
			t.Logf("AQL stub: %s %s include_repo_path_name=%v -> HTTP %d",
				r.Method, r.URL.Path,
				strings.Contains(string(body), `.include("repo","path","name"`), code)
			w.WriteHeader(code)
			_, _ = w.Write([]byte(payload))
		}
		if r.Method != http.MethodPost || r.URL.Path != "/artifactory/api/search/aql" {
			reply(http.StatusMethodNotAllowed, `{"errors":[{"status":405}]}`)
			return
		}
		if !strings.Contains(string(body), `.include("repo","path","name"`) {
			// Artifactory, non-admin account, include list without
			// repo/path/name.
			reply(http.StatusForbidden,
				`{"errors":[{"status":403,"message":"For permissions reasons AQL demands the following fields: repo, path and name."}]}`)
			return
		}
		if strings.Contains(string(body), shaKnown) {
			reply(http.StatusOK,
				`{"results":[{"repo":"DEMO-repo","path":"V1","name":"known.zip","actual_sha1":"`+shaKnown+`"}]}`)
			return
		}
		reply(http.StatusOK, `{"results":[]}`)
	}))
}

func writeCLIConf(t *testing.T, home, url string) {
	t.Helper()
	conf := `{"artifactory":[{"serverId":"s","url":"` + url + `/artifactory","user":"deploy-read","password":"p","isDefault":true}]}`
	if err := os.WriteFile(filepath.Join(home, "jfrog-cli.conf"), []byte(conf), 0o600); err != nil {
		t.Fatal(err)
	}
}

// Item 2: known.zip (100 MiB, content already on JFrog) 秒传 plus
// new.zip (100 MiB really sent in the same 10 s window). Counted
// honestly the rate is 10 MB/s; counting the hit would report
// 20 MB/s, which against a 25 MB/s single-connection download would
// cross the 70% line and conclude 网络到顶. The shipped code must
// report 10 MB/s and a verdict other than network_limit.
func TestRC6B3AcceptanceCLIHitExcludedNoNetworkLimit(t *testing.T) {
	var statuses []int
	srv := deployReadStub(t, &statuses)
	defer srv.Close()
	home := t.TempDir()
	writeCLIConf(t, home, srv.URL)

	m := cliHitManager(t, home)
	m.markKnownContent("t1", 0, m.tasks["t1"].Folders[0],
		[]string{"known.zip", "new.zip"}, cliManifest())
	s := finishBoth(m)
	t.Logf("speed summary: %+v text=%q AQL statuses=%v", s, s.Text(), statuses)
	if s.HitFiles != 1 || s.HitBytes != 100*mib {
		t.Fatalf("hit files/bytes = %d/%d, want the known file as 秒传", s.HitFiles, s.HitBytes)
	}
	if s.Files != 1 || s.Bytes != 100*mib || s.MBps < 9.9 || s.MBps > 10.1 {
		t.Fatalf("speed = %+v, want only new.zip counted at 10 MB/s (not 20)", s)
	}
	if s.Uncertain {
		t.Fatalf("speed = %+v, lookup succeeded so it must not be uncertain", s)
	}
	d := SpeedDiag{UploadMBps: s.MBps, SingleMBps: 25, DiskMBps: 500, Uncertain: s.Uncertain}
	judgeSpeed(&d)
	t.Logf("diagnosis: verdict=%q ratio=%.2f conclusion=%q", d.Verdict, d.Ratio, d.Conclusion)
	if d.Verdict == DiagNetworkLimit || strings.Contains(d.Conclusion, "网络本身就这么快") {
		t.Fatalf("秒传-inflated rate called the network the limit: %s", d.Conclusion)
	}
}

// Item 3: status codes of the existing-content AQL query for a
// Deploy/Read account (stub, no real JFrog credentials available).
// The pre-fix query shape (include only actual_sha1) is refused 403;
// the shipped knownSHA1 query is answered 200 for both a hit and a
// miss.
func TestRC6B3AcceptanceAQLDeployReadStatusCodes(t *testing.T) {
	var statuses []int
	srv := deployReadStub(t, &statuses)
	defer srv.Close()
	home := t.TempDir()
	writeCLIConf(t, home, srv.URL)

	// Old query shape, sent raw: must be refused for this account.
	old := `items.find({"$or":[{"actual_sha1":"` + shaKnown + `"}]}).include("actual_sha1").limit(20)`
	resp, err := http.Post(srv.URL+"/artifactory/api/search/aql", "text/plain", strings.NewReader(old))
	if err != nil {
		t.Fatal(err)
	}
	oldBody, _ := io.ReadAll(resp.Body)
	_ = resp.Body.Close()
	t.Logf("old AQL include(\"actual_sha1\") -> HTTP %d body=%s", resp.StatusCode, strings.TrimSpace(string(oldBody)))
	if resp.StatusCode != http.StatusForbidden {
		t.Fatalf("old query status = %d, want 403 for a Deploy/Read account", resp.StatusCode)
	}

	cfg, err := LoadHTTPServerConfig(home, "")
	if err != nil {
		t.Fatal(err)
	}
	u, err := NewHTTPUploader(*cfg)
	if err != nil {
		t.Fatal(err)
	}
	defer u.Close()
	known, err := u.knownSHA1(context.Background(), []string{shaKnown, shaNew})
	if err != nil {
		t.Fatalf("knownSHA1 (shipped query) failed: %v (statuses %v)", err, statuses)
	}
	t.Logf("knownSHA1 shipped query -> known=%v AQL statuses=%v", known, statuses)
	if !known[shaKnown] || known[shaNew] {
		t.Fatalf("known = %v, want only the existing content reported", known)
	}
	want := []int{http.StatusForbidden, http.StatusOK}
	if len(statuses) != len(want) {
		t.Fatalf("AQL statuses = %v, want %v", statuses, want)
	}
	for i := range want {
		if statuses[i] != want[i] {
			t.Fatalf("AQL statuses = %v, want %v", statuses, want)
		}
	}
}
