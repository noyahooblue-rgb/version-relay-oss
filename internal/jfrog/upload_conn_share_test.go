package jfrog

import (
	"context"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

// Every admitted folder gets a connection for its biggest file before
// any folder gets a second one; then the biggest waiting file goes next.
func TestConnPoolOrder(t *testing.T) {
	p := newConnPool(3)
	a, b := p.admit(0), p.admit(0)
	free := make(chan func(bool), 9)
	_, d := a.acquire(connCall{size: 10}) // promised
	free <- d
	got := make(chan string, 4)
	take := func(s *connShare, size int64, name string) {
		go func() { _, d := s.acquire(connCall{size: size}); free <- d; got <- name }()
	}
	next := func() string {
		t.Helper()
		select {
		case n := <-got:
			return n
		case <-time.After(5 * time.Second):
			t.Fatal("nobody got a connection")
			return ""
		}
	}
	waiting := func(n int) {
		t.Helper()
		for i := 0; ; i++ {
			p.mu.Lock()
			w := len(p.waiting)
			p.mu.Unlock()
			if w == n {
				return
			}
			if i > 500 {
				t.Fatalf("%d waiting, want %d", w, n)
			}
			time.Sleep(10 * time.Millisecond)
		}
	}
	take(a, 900, "a2")
	if n := next(); n != "a2" { // one is left over beside b's
		t.Fatal(n)
	}
	take(a, 800, "a3")
	waiting(1) // the last free connection is promised to b
	take(b, 1, "b1")
	if n := next(); n != "b1" {
		t.Fatalf("%s took the connection promised to b", n)
	}
	take(b, 5000, "b2")
	waiting(2)
	(<-free)(true)
	if n := next(); n != "b2" {
		t.Fatalf("%s went before the bigger file", n)
	}
	(<-free)(true)
	if n := next(); n != "a3" {
		t.Fatal(n)
	}
	for range 3 {
		(<-free)(true)
	}
	c := p.admit(0)
	c.close()
	if p.inUse != 0 || p.reserved != 0 {
		t.Fatalf("inUse %d reserved %d after everything ended", p.inUse, p.reserved)
	}
}

func TestSplitCalls(t *testing.T) {
	man := map[string]fileCheck{
		"big1": {Size: 258 * mib}, "big2": {Size: 87 * mib},
		"s1": {Size: 4 * mib}, "s2": {Size: 3 * mib}, "s3": {Size: 1},
	}
	got := splitCalls([]string{"s1", "big2", "s2", "big1", "s3"}, man)
	want := [][]string{{"big1"}, {"big2"}, {"s1", "s2", "s3"}}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("calls = %v", got)
	}
	many := map[string]fileCheck{}
	var rels []string
	for i := range 120 {
		rel := fmt.Sprintf("f%d", i)
		rels, many[rel] = append(rels, rel), fileCheck{Size: 1000}
	}
	calls := splitCalls(rels, many)
	n := 0
	for _, c := range calls {
		n += len(c)
	}
	if len(calls) != 3 || n != 120 {
		t.Fatalf("%d calls, %d files; want 3 calls with all 120", len(calls), n)
	}
}

func progressManager() *Manager {
	return &Manager{tasks: map[string]*Task{"t": {
		ID: "t", State: StateRunning,
		Folders: []FolderResult{{Name: "V", FileCount: 3}},
		Files: []FileEntry{
			{Rel: "V/a", Sub: "V", Size: 1000}, {Rel: "V/b", Sub: "V", Size: 500},
			{Rel: "V/hit", Sub: "V", Size: 300, ChecksumHit: true},
		},
	}}}
}

// The live numbers follow the CLI's log lines and read counter: a file
// is read once for its checksums and once more while it is sent.
func TestCallProgress(t *testing.T) {
	m := progressManager()
	man := map[string]fileCheck{"a": {Size: 1000}, "b": {Size: 500}, "hit": {Size: 300}}
	p := m.newBatchProgress("t", 0, "V", []string{"a", "hit", "b"}, man)
	c := p.newCall(map[string]string{specLocalKey("/x/a"): "a", specLocalKey("/x/b"): "b", specLocalKey("/x/hit"): "hit"})
	state := func(done int, live int64) FolderResult {
		t.Helper()
		tk, _ := m.getCopy("t")
		r := tk.Folders[0]
		if r.BatchDone != done || r.LiveBytes != live || r.BatchTotal != 3 {
			t.Fatalf("done %d of %d, live %d; want %d, %d", r.BatchDone, r.BatchTotal, r.LiveBytes, done, live)
		}
		return r
	}
	c.onLine("[Info] [Thread 0] Uploading artifact: /x/a")
	c.onRead(900) // still computing checksums
	state(0, 0)
	c.onRead(1400)
	r := state(0, 400)
	if len(r.InFlight) != 1 || r.InFlight[0].Rel != "a" || r.InFlight[0].Sent != 400 {
		t.Fatalf("in flight %+v", r.InFlight)
	}
	// Cut off after 600 bytes: starts again from zero.
	c.onRead(1600)
	c.onLine("[Warn] [Thread 0] Attempt 0 - Failure occurred while uploading to http://198.51.100.7/artifactory/DEMO/a - Put \"http://198.51.100.7/\": write tcp: connection reset by peer")
	if r = state(0, 0); r.InFlight[0].Retries != 1 {
		t.Fatalf("in flight %+v", r.InFlight)
	}
	c.onRead(1850)
	state(0, 250)
	c.onLine("[Info] [Thread 0] Uploading artifact: /x/hit")
	state(1, 1000)
	c.onRead(2900) // 1600 lost attempt, 1000 sent, 300 checksums of hit
	state(1, 1000)
	c.onLine("[Info] [Thread 0] Uploading artifact: /x/b")
	state(2, 1300)
	c.onRead(3600)
	state(2, 1500)
	c.end(true)
	state(3, 1800)

	tk, _ := m.getCopy("t")
	if f := tk.Files[0]; f.Retries != 1 || !strings.Contains(f.RetryCause, "断开") {
		t.Fatalf("file %+v", f)
	}
	if log := strings.Join(tk.LogTail, "\n"); !strings.Contains(log, "从头重传") || strings.Contains(log, "198.51.100.7") {
		t.Fatalf("log: %s", log)
	}
}

// The last failed attempt is not followed by another one.
func TestCallProgressLastAttempt(t *testing.T) {
	m := progressManager()
	p := m.newBatchProgress("t", 0, "V", []string{"a"}, map[string]fileCheck{"a": {Size: 1000}})
	c := p.newCall(map[string]string{specLocalKey("/x/a"): "a"})
	c.onLine("[Info] [Thread 0] Uploading artifact: /x/a")
	for i := range SpecRetries + 1 {
		c.onLine(fmt.Sprintf("[Warn] [Thread 0] Attempt %d - Failure occurred while uploading to http://198.51.100.7/a", i))
	}
	c.end(false)
	tk, _ := m.getCopy("t")
	if n := tk.Files[0].Retries; n != SpecRetries {
		t.Fatalf("retries = %d, want %d", n, SpecRetries)
	}
	if r := tk.Folders[0]; r.BatchDone != 0 || len(r.InFlight) != 0 {
		t.Fatalf("folder %+v", r)
	}
}

// The read counter of a child process counts what it reads from files
// (on Windows this is what the live progress rests on).
func TestReadProcessReadBytes(t *testing.T) {
	const size = 3 << 20
	if p := os.Getenv("VR_TEST_READ_FILE"); p != "" {
		_, _ = os.ReadFile(p)
		fmt.Println("read")
		_, _ = io.ReadAll(os.Stdin)
		return
	}
	file := filepath.Join(t.TempDir(), "f")
	if err := os.WriteFile(file, make([]byte, size), 0o600); err != nil {
		t.Fatal(err)
	}
	cmd := exec.Command(os.Args[0], "-test.run=^TestReadProcessReadBytes$")
	cmd.Env = append(os.Environ(), "VR_TEST_READ_FILE="+file)
	in, _ := cmd.StdinPipe()
	out, _ := cmd.StdoutPipe()
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	defer func() { _ = in.Close(); _ = cmd.Wait() }()
	if _, err := out.Read(make([]byte, 4)); err != nil {
		t.Fatal(err)
	}
	n, ok := readProcessReadBytes(cmd.Process.Pid)
	if !ok {
		t.Skip("no read counter on this system")
	}
	if n < size || n > size+(4<<20) {
		t.Fatalf("read counter %d after reading %d", n, size)
	}
}

// diagServer answers range GETs at about 1 MB/s per connection. cutAfter
// > 0 ends each download after that many bytes.
func diagServer(t *testing.T, cutAfter int) *Manager {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodHead {
			return
		}
		var a, b int
		if _, err := fmt.Sscanf(r.Header.Get("Range"), "bytes=%d-%d", &a, &b); err != nil {
			t.Error(err)
		}
		w.Header().Set("Content-Length", strconv.Itoa(b-a+1))
		w.WriteHeader(http.StatusPartialContent)
		buf := make([]byte, 50<<10)
		for sent := 0; sent <= b-a; sent += len(buf) {
			if cutAfter > 0 && sent >= cutAfter {
				panic(http.ErrAbortHandler)
			}
			if _, err := w.Write(buf[:min(len(buf), b-a+1-sent)]); err != nil {
				return
			}
			w.(http.Flusher).Flush()
			time.Sleep(50 * time.Millisecond)
		}
	}))
	t.Cleanup(srv.Close)
	home := t.TempDir()
	writeCLIConf(t, home, srv.URL)
	old := diagWindow
	diagWindow = 2 * time.Second
	t.Cleanup(func() { diagWindow = old })
	return &Manager{cli: &Client{HomeDir: home}}
}

// Field: at under 1 MB/s the diagnosis never finished its 256 MB twice
// in 15 minutes and reported only a failure.
func TestDiagnosisOnSlowLink(t *testing.T) {
	for _, cut := range []int{0, 600 << 10} {
		m := diagServer(t, cut)
		start := time.Now()
		d := m.runSpeedDiag(context.Background(), SpeedDiag{UploadMBps: 3.6, ConnMBps: 0.9}, "missing", "repo/DEMO/big.zip", 258*mib)
		if d.State != "done" || d.Verdict != DiagNetworkLimit {
			t.Fatalf("cut %d: %+v", cut, d)
		}
		if d.SingleMBps < 0.4 || d.SingleMBps > 1.3 || d.QuadMBps < 2*d.SingleMBps {
			t.Errorf("cut %d: single %.2f four %.2f", cut, d.SingleMBps, d.QuadMBps)
		}
		if d.Cut != (cut > 0) || strings.Contains(d.Conclusion, "断开过") != d.Cut {
			t.Errorf("cut %d: %v %s", cut, d.Cut, d.Conclusion)
		}
		if took := time.Since(start); took > 10*time.Second {
			t.Errorf("cut %d: took %v", cut, took)
		}
	}
	// Cut off at once: no number, and the text says who ended it.
	m := diagServer(t, 1)
	d := m.runSpeedDiag(context.Background(), SpeedDiag{UploadMBps: 1}, "missing", "repo/DEMO/big.zip", 258*mib)
	if d.State != "failed" || !strings.Contains(d.Conclusion, "断开") {
		t.Fatalf("%+v", d)
	}
}

// Copies of one common file must not hide that JFrog holds another one.
func TestKnownSHA1ManyCopies(t *testing.T) {
	common, rare := strings.Repeat("a", 40), strings.Repeat("b", 40)
	var asked atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		asked.Add(1)
		q, _ := io.ReadAll(r.Body)
		var rows []string
		if strings.Contains(string(q), common) {
			for range 40 {
				rows = append(rows, `{"actual_sha1":"`+common+`"}`)
			}
		} else if strings.Contains(string(q), rare) {
			rows = append(rows, `{"actual_sha1":"`+rare+`"}`)
		}
		fmt.Fprint(w, `{"results":[`+strings.Join(rows, ",")+`]}`)
	}))
	defer srv.Close()
	u, err := NewHTTPUploader(HTTPServerConfig{URL: srv.URL, User: "u", Password: "p"})
	if err != nil {
		t.Fatal(err)
	}
	known, err := u.knownSHA1(context.Background(), []string{common, rare})
	if err != nil || !known[common] || !known[rare] || asked.Load() != 2 {
		t.Fatalf("known %v after %d questions, %v", known, asked.Load(), err)
	}
}
