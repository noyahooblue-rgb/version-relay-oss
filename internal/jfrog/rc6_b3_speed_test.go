package jfrog

import (
	"context"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"
)

func TestRC6B3ComputeSpeedMergesWindows(t *testing.T) {
	t0 := time.Unix(1000, 0)
	task := &Task{Files: []FileEntry{
		{State: FileUploaded, Size: 100 * mib, StartedAt: t0, FinishedAt: t0.Add(10 * time.Second)},
		{State: FileUploaded, Size: 100 * mib, StartedAt: t0.Add(5 * time.Second), FinishedAt: t0.Add(10 * time.Second)}, // overlaps
		{State: FileUploaded, Size: 50 * mib, StartedAt: t0.Add(20 * time.Second), FinishedAt: t0.Add(30 * time.Second)},
		{State: FileUploaded, Size: 999 * mib, ChecksumHit: true, StartedAt: t0, FinishedAt: t0.Add(time.Second)},
		{State: FileSkipped, Size: 7},
	}}
	s := computeSpeed(task)
	if s == nil || s.Files != 3 || s.Bytes != 250*mib || s.TransferMS != 20000 || s.HitFiles != 1 {
		t.Fatalf("speed = %+v", s)
	}
	if s.MBps < 12.4 || s.MBps > 12.6 {
		t.Fatalf("MB/s = %v, want 12.5", s.MBps)
	}
}

func TestRC6B3JudgeSpeed(t *testing.T) {
	cases := []struct {
		d    SpeedDiag
		want string
	}{
		{SpeedDiag{UploadMBps: 9, SingleMBps: 10, DiskMBps: 500}, DiagNetworkLimit},
		{SpeedDiag{UploadMBps: 3, SingleMBps: 10, DiskMBps: 500, Proxy: "http://p:8080"}, DiagProxy},
		{SpeedDiag{UploadMBps: 3, SingleMBps: 10, DiskMBps: 5}, DiagDisk},
		{SpeedDiag{UploadMBps: 3, SingleMBps: 10, DiskMBps: 500, RTTMS: 200}, DiagLatency},
		{SpeedDiag{UploadMBps: 3, SingleMBps: 10, DiskMBps: 500, RTTMS: 2}, DiagProgram},
	}
	for i, c := range cases {
		d := c.d
		judgeSpeed(&d)
		if d.Verdict != c.want || d.Conclusion == "" {
			t.Fatalf("case %d: verdict %q (%s), want %q", i, d.Verdict, d.Conclusion, c.want)
		}
	}
}

// The diagnosis only reads: every request the stub sees is GET or HEAD,
// and both the single- and four-connection downloads are measured.
func TestRC6B3DiagnosisIsReadOnly(t *testing.T) {
	const size = 8 << 20
	body := make([]byte, size)
	var mu sync.Mutex
	methods := map[string]int{}
	ranges := 0
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		methods[r.Method]++
		if r.Header.Get("Range") != "" {
			ranges++
		}
		mu.Unlock()
		if r.Method == http.MethodHead {
			w.WriteHeader(http.StatusOK)
			return
		}
		var a, b int
		if rg := strings.TrimPrefix(r.Header.Get("Range"), "bytes="); rg != "" {
			parts := strings.SplitN(rg, "-", 2)
			a, _ = strconv.Atoi(parts[0])
			b, _ = strconv.Atoi(parts[1])
			w.Header().Set("Content-Length", strconv.Itoa(b-a+1))
			w.WriteHeader(http.StatusPartialContent)
			_, _ = w.Write(body[a : b+1])
			return
		}
		_, _ = w.Write(body)
	}))
	defer srv.Close()
	home := t.TempDir()
	conf := `{"artifactory":[{"serverId":"s","url":"` + srv.URL + `/artifactory","user":"u","password":"p","isDefault":true}]}`
	if err := os.WriteFile(filepath.Join(home, "jfrog-cli.conf"), []byte(conf), 0o600); err != nil {
		t.Fatal(err)
	}
	local := filepath.Join(t.TempDir(), "big.zip")
	if err := os.WriteFile(local, body, 0o644); err != nil {
		t.Fatal(err)
	}
	m := &Manager{cli: &Client{HomeDir: home}}
	d := m.runSpeedDiag(context.Background(), SpeedDiag{UploadMBps: 1}, local, "repo/DEMO/big.zip", size)
	if d.State != "done" || d.SingleMBps <= 0 || d.QuadMBps <= 0 || d.DiskMBps <= 0 || d.Verdict == "" {
		t.Fatalf("diag = %+v", d)
	}
	for meth := range methods {
		if meth != http.MethodGet && meth != http.MethodHead {
			t.Fatalf("diagnosis sent %s", meth)
		}
	}
	if ranges != 5 {
		t.Fatalf("range GETs = %d, want 1 single + 4 parallel", ranges)
	}
}

func TestRC6B3ProxyFor(t *testing.T) {
	old := proxyFunc
	defer func() { proxyFunc = old }()
	pu := &url.URL{Scheme: "http", Host: "proxy.example:3128", User: url.UserPassword("user", "secret")}
	proxyFunc = http.ProxyURL(pu)
	got := proxyFor("http://jfrog.example/artifactory/")
	if got != "http://proxy.example:3128" || strings.Contains(got, "secret") {
		t.Fatalf("proxyFor = %q", got)
	}
}
