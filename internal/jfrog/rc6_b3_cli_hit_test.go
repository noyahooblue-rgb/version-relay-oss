package jfrog

// rc6 B3 final review P1: on the CLI path a checksum deploy was counted
// as a transfer, so the diagnosis could call the network the limit.

import (
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

const (
	shaKnown = "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"
	shaNew   = "bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb"
)

func cliHitManager(t *testing.T, home string) *Manager {
	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)
	return &Manager{
		cli: &Client{HomeDir: home},
		ctx: ctx, cancel: cancel,
		stopReq: map[string]bool{},
		tasks: map[string]*Task{"t1": {ID: "t1",
			Folders: []FolderResult{{Name: "V1", TargetPrefix: "DEMO-repo/V1/"}},
			Files: []FileEntry{
				{Rel: "V1/known.zip", Sub: "V1", Size: 100 * mib, State: FilePending},
				{Rel: "V1/new.zip", Sub: "V1", Size: 100 * mib, State: FilePending},
			}}},
	}
}

func cliManifest() map[string]fileCheck {
	return map[string]fileCheck{
		"known.zip": {SHA1: shaKnown, Size: 100 * mib},
		"new.zip":   {SHA1: shaNew, Size: 100 * mib},
	}
}

func finishBoth(m *Manager) *SpeedSummary {
	t0 := time.Unix(1000, 0)
	m.mutate("t1", func(t *Task) {
		for i := range t.Files {
			t.Files[i].State = FileUploaded
			// the batch window: both files 0..10 s
			setTransferWindow(&t.Files[i], t0, t0.Add(10*time.Second))
		}
	})
	return computeSpeed(m.tasks["t1"])
}

func TestRC6B3CLIKnownContentNotCounted(t *testing.T) {
	var methods []string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		methods = append(methods, r.Method+" "+r.URL.Path)
		body, _ := io.ReadAll(r.Body)
		// As Artifactory for a non-admin account: an AQL query whose
		// include list lacks repo, path or name is refused.
		if !strings.Contains(string(body), `.include("repo","path","name"`) {
			w.WriteHeader(http.StatusForbidden)
			_, _ = w.Write([]byte(`{"errors":[{"status":403,"message":"For permissions reasons AQL demands the following fields: repo, path and name."}]}`))
			return
		}
		if strings.Contains(string(body), shaKnown) {
			_, _ = w.Write([]byte(`{"results":[{"actual_sha1":"` + shaKnown + `"}]}`))
			return
		}
		_, _ = w.Write([]byte(`{"results":[]}`))
	}))
	defer srv.Close()
	home := t.TempDir()
	conf := `{"artifactory":[{"serverId":"s","url":"` + srv.URL + `/artifactory","user":"u","password":"p","isDefault":true}]}`
	if err := os.WriteFile(filepath.Join(home, "jfrog-cli.conf"), []byte(conf), 0o600); err != nil {
		t.Fatal(err)
	}
	m := cliHitManager(t, home)
	m.markKnownContent("t1", 0, m.tasks["t1"].Folders[0], []string{"known.zip", "new.zip"}, cliManifest())
	s := finishBoth(m)
	if s.HitFiles != 1 || s.Files != 1 || s.Bytes != 100*mib || s.Uncertain {
		t.Fatalf("speed = %+v, want the known file as 秒传 and only the new one counted", s)
	}
	if s.MBps < 9.9 || s.MBps > 10.1 {
		t.Fatalf("MB/s = %v, want 10 (not 20)", s.MBps)
	}
	for _, mth := range methods {
		if mth != "POST /artifactory/api/search/aql" {
			t.Fatalf("lookup sent %s", mth)
		}
	}
}

func TestRC6B3CLILookupFailureIsUncertain(t *testing.T) {
	m := cliHitManager(t, t.TempDir()) // no jfrog-cli.conf: lookup cannot run
	m.markKnownContent("t1", 0, m.tasks["t1"].Folders[0], []string{"known.zip", "new.zip"}, cliManifest())
	s := finishBoth(m)
	if !s.Uncertain {
		t.Fatalf("speed = %+v, want checksum_unknown", s)
	}
	d := SpeedDiag{UploadMBps: s.MBps, SingleMBps: 12, Uncertain: s.Uncertain}
	judgeSpeed(&d)
	if d.Verdict == DiagNetworkLimit {
		t.Fatalf("uncertain rate above the download called the network the limit: %s", d.Conclusion)
	}
	d = SpeedDiag{UploadMBps: 30, SingleMBps: 10}
	judgeSpeed(&d)
	if d.Verdict != DiagUncertain {
		t.Fatalf("upload 3x the download: verdict %q", d.Verdict)
	}
}

func TestRC6B3MemoryOnlyManagerWritesNothing(t *testing.T) {
	dir := t.TempDir()
	wd, _ := os.Getwd()
	if err := os.Chdir(dir); err != nil {
		t.Fatal(err)
	}
	defer os.Chdir(wd)
	m := &Manager{tasks: map[string]*Task{"t1": {ID: "t1"}}}
	m.logTask("t1", "x")
	if ents, _ := os.ReadDir(dir); len(ents) != 0 {
		t.Fatalf("memory-only manager wrote %v", ents[0].Name())
	}
}

func TestRC6B3NetErrTextHidesAddresses(t *testing.T) {
	for _, in := range []string{
		`Get "http://192.0.2.3:8081/artifactory/repo/x.zip": proxyconnect tcp: dial tcp 198.51.100.9:3128: connect: connection refused`,
		`Get "https://jfrog.example/artifactory/x": dial tcp: lookup jfrog.example: no such host`,
		`Get "https://jfrog.example/x": context deadline exceeded`,
		`weird: https://jfrog.example/x`,
	} {
		out := netErrText(in)
		if strings.Contains(out, "://") || strings.Contains(out, "192.0.2") || strings.Contains(out, "198.51") || strings.Contains(out, "jfrog.example") {
			t.Fatalf("%q -> %q leaks an address", in, out)
		}
	}
	if got := netErrText("单连接下载：下载返回 403"); got != "返回 403" {
		t.Fatalf("status text = %q", got)
	}
	d := SpeedDiag{UploadMBps: 3, SingleMBps: 10, DiskMBps: 500, ViaProxy: true}
	judgeSpeed(&d)
	if strings.Contains(d.Conclusion, "198.51.100.9") {
		t.Fatalf("conclusion leaks the proxy: %s", d.Conclusion)
	}
}
