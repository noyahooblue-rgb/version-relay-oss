package jfrog

// Real-binary check of folders pushed side by side and of the live
// progress: the real CLI 1.39.7 sends three version folders to a fake
// Artifactory that takes at most connRate bytes per second from each
// connection, like the site's network.
//
//	VR_REAL_JFROG=/path/to/jfrog go test ./internal/jfrog/ -run RealCLISideBySide -v

import (
	"bytes"
	"context"
	"fmt"
	"io"
	"math/rand"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"version-relay/internal/seal"
	"version-relay/internal/store"
)

type slowFake struct {
	next     http.Handler
	connRate int
	cutOnce  string // path suffix whose first transfer is cut off half way

	mu            sync.Mutex
	received      int64 // content bytes of all PUTs, lost ones included
	lost          int64
	active, most  int
	cut           bool
	contentHits   map[string]int
	otherRequests []string
}

func (f *slowFake) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPut {
		if r.Method == http.MethodDelete {
			f.mu.Lock()
			f.otherRequests = append(f.otherRequests, r.Method+" "+r.URL.Path)
			f.mu.Unlock()
		}
		f.next.ServeHTTP(w, r)
		return
	}
	if r.Header.Get("X-Checksum-Deploy") == "true" {
		w.WriteHeader(http.StatusNotFound)
		return
	}
	f.mu.Lock()
	f.active++
	f.most = max(f.most, f.active)
	cut := f.cutOnce != "" && !f.cut && strings.HasSuffix(strings.TrimRight(r.URL.Path, ";"), f.cutOnce)
	f.cut = f.cut || cut
	f.mu.Unlock()
	defer func() {
		f.mu.Lock()
		f.active--
		f.mu.Unlock()
	}()
	var body bytes.Buffer
	start := time.Now()
	for {
		n, err := io.CopyN(&body, r.Body, 64<<10)
		f.mu.Lock()
		f.received += n
		if cut && int64(body.Len()) > r.ContentLength/2 {
			f.lost += int64(body.Len())
			f.mu.Unlock()
			panic(http.ErrAbortHandler)
		}
		f.mu.Unlock()
		if err != nil {
			break
		}
		time.Sleep(time.Duration(float64(body.Len())/float64(f.connRate)*float64(time.Second)) - time.Since(start))
	}
	f.mu.Lock()
	f.contentHits[r.URL.Path]++
	f.mu.Unlock()
	r.Body = io.NopCloser(&body)
	f.next.ServeHTTP(w, r)
}

func TestRealCLISideBySide(t *testing.T) {
	bin := os.Getenv("VR_REAL_JFROG")
	if bin == "" {
		t.Skip("VR_REAL_JFROG not set — real-binary verification skipped (see file header)")
	}
	t.Setenv("NO_PROXY", "127.0.0.1,localhost")
	t.Setenv("no_proxy", "127.0.0.1,localhost")
	t.Run("off", func(t *testing.T) { realSideBySide(t, bin, ParallelOff, "") })
	t.Run("on", func(t *testing.T) { realSideBySide(t, bin, ParallelAuto, "") })
	t.Run("cut", func(t *testing.T) { realSideBySide(t, bin, ParallelAuto, "/DEMO_B/exe/big.zip") })
}

func realSideBySide(t *testing.T, bin, mode, cutOnce string) {
	const rate = 5 << 20
	fake := &slowFake{next: (&storingFake{}).handler(), connRate: rate, cutOnce: cutOnce, contentHits: map[string]int{}}
	srv := httptest.NewServer(fake)
	defer srv.Close()
	home := t.TempDir()
	cfg := exec.Command(bin, "rt", "config", "--url="+srv.URL+"/artifactory/", "--user=probe", "--password=probe", "--interactive=false")
	cfg.Env = append(os.Environ(), "JFROG_CLI_HOME_DIR="+home)
	if out, err := cfg.CombinedOutput(); err != nil {
		t.Fatalf("rt config against fake: %v\n%s", err, out)
	}

	// The site's folder at a tenth of its size.
	root := t.TempDir()
	rnd := rand.New(rand.NewSource(1))
	files := 0
	var total int64
	write := func(rel string, size int) {
		t.Helper()
		p := filepath.Join(root, filepath.FromSlash(testLayerRel), filepath.FromSlash(rel))
		if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
			t.Fatal(err)
		}
		data := make([]byte, size)
		rnd.Read(data)
		if err := os.WriteFile(p, data, 0o644); err != nil {
			t.Fatal(err)
		}
		files++
		total += int64(size)
	}
	for _, v := range []string{"DEMO_A", "DEMO_B", "DEMO_C"} {
		write(v+"/exe/big.zip", 25800<<10)
		write(v+"/exe/config.zip", 8700<<10)
		for i := range 12 {
			write(fmt.Sprintf("%s/doc/说明%d.docx", v, i), 150<<10)
		}
		write(v+"/doc/需求 (1).docx", 100<<10) // goes alone, not through a spec
	}
	st, err := store.New(root)
	if err != nil {
		t.Fatal(err)
	}
	dataDir := t.TempDir()
	seals, err := seal.New(filepath.Join(dataDir, "seals"), st, "SHA256SUMS.txt")
	if err != nil {
		t.Fatal(err)
	}
	if _, _, err := seals.SealLayer(testLayerRel, "tester"); err != nil {
		t.Fatal(err)
	}
	mgr, err := Open(filepath.Join(dataDir, "jfrog-tasks"), &Client{Path: bin, HomeDir: home}, seals, st, "vrtest", nil)
	if err != nil {
		t.Fatal(err)
	}
	defer mgr.Close()
	mgr.ParallelFolders = mode
	pc := mgr.PublishConfig()
	pc.SelfDiagnosisOff = true
	if err := mgr.SetPublishConfig(pc); err != nil {
		t.Fatal(err)
	}
	if chk := mgr.CheckNow(context.Background()); !chk.Available {
		t.Fatalf("self-check: %+v", chk)
	}
	task, _, err := startLayer(t, mgr, "alice", "192.0.2.1", testLayerRel, LayerStartOptions{})
	if err != nil {
		t.Fatal(err)
	}

	// While it runs, what the task says it sent must match what arrived.
	var done *Task
	var worst, last float64
	samples, back := 0, 0
	for start := time.Now(); done == nil; time.Sleep(250 * time.Millisecond) {
		if time.Since(start) > 2*time.Minute {
			t.Fatal("task did not end")
		}
		got, _ := mgr.Get(task.ID)
		if terminal(got.State) {
			done = got
			break
		}
		said := got.DoneBytes
		for _, fr := range got.Folders {
			said += fr.LiveBytes
		}
		fake.mu.Lock()
		arrived := fake.received - fake.lost
		fake.mu.Unlock()
		off := float64(said-arrived) / float64(total)
		if arrived > 0 {
			samples++
			worst = max(worst, off, -off)
		}
		if float64(said) < last-1 {
			back++
		}
		last = float64(said)
	}
	if done.State != StateDone || done.DoneBytes < total {
		t.Fatalf("state %s, %d of %d bytes: %+v", done.State, done.DoneBytes, total, done.Folders)
	}
	retries := 0
	for _, f := range done.Files {
		retries += f.Retries
	}
	t.Logf("%s: %.1f s, %.1f MB/s, up to %d connections, progress off by at most %.1f%% (%d samples, went back %d times), %d retries",
		mode, float64(done.Speed.TransferMS)/1000, done.Speed.MBps, fake.most, worst*100, samples, back, retries)
	if fake.most > DefaultConnections || len(fake.otherRequests) > 0 {
		t.Errorf("%d connections, requests %v", fake.most, fake.otherRequests)
	}
	for p, n := range fake.contentHits {
		if n != 1 {
			t.Errorf("%s stored %d times", p, n)
		}
	}
	// The counter is read once a second, and here 20 MB arrive in one.
	if worst > 0.25 {
		t.Errorf("progress off by %.0f%%", worst*100)
	}
	if want := cutOnce != ""; want != (retries == 1) {
		t.Errorf("retries = %d", retries)
	}
	one := float64(total) / 3 / rate // one folder over one connection
	if secs := float64(done.Speed.TransferMS) / 1000; mode != ParallelOff && cutOnce == "" && secs > 1.6*one {
		t.Errorf("three folders took %.1f s; one alone needs %.1f s", secs, one)
	}
}
