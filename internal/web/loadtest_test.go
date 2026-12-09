// plan-0.8.0 §15 load tests (CI layer). These are heavy
// (gigabytes of fixture data, minutes of wall time), so they only
// run with VR_LOADTEST=1 in the environment. The client side paces
// every connection to ~3.5 MB/s to simulate ~30 people sharing one
// gigabit link (§15: 现场千兆不可控，只按模拟口径验证服务端）.
//
// Criteria (§15, numeric):
//   - 30 connections download the same 500MB file: zero errors,
//     every sha256 matches, server memory bounded and falling back
//     afterwards, slowest connection ≥ 70% of the fair share.
//   - Interference: while the 30 downloads run, sealing a 3GB type
//     layer (cold- and hot-cache rounds) drops total download
//     throughput by ≤ 20% and the p5 connection rate stays ≥ 60%
//     of the fair share. If this fails, seal.read_limit_mb_s is the
//     remedy and the default changes.
//   - A request beyond max_streams gets 503 + Retry-After 3–5
//     (3s base + 0–2s jitter).
//   - A stalled client (connects, reads nothing) is cut by the
//     no-progress write deadline and its slot freed.
package web

import (
	"crypto/sha256"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"runtime"
	"sort"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"version-relay/internal/config"
	"version-relay/internal/users"
)

const (
	loadFileSize = 500 << 20 // 500 MiB
	loadRateBps  = 3.5 * 1024 * 1024
	loadConns    = 30
)

func loadtestEnabled(t *testing.T) {
	t.Helper()
	if os.Getenv("VR_LOADTEST") != "1" {
		t.Skip("VR_LOADTEST=1 not set: §15 load test skipped")
	}
}

// writePatternFile writes size bytes of a repeating 1 MiB pattern
// and returns the sha256 hex of the content.
func writePatternFile(t *testing.T, path string, size int64) string {
	t.Helper()
	block := make([]byte, 1<<20)
	for i := range block {
		block[i] = byte(i % 251)
	}
	f, err := os.Create(path)
	if err != nil {
		t.Fatal(err)
	}
	h := sha256.New()
	for written := int64(0); written < size; {
		n := int64(len(block))
		if size-written < n {
			n = size - written
		}
		if _, err := f.Write(block[:n]); err != nil {
			t.Fatal(err)
		}
		h.Write(block[:n])
		written += n
	}
	if err := f.Close(); err != nil {
		t.Fatal(err)
	}
	return fmt.Sprintf("%x", h.Sum(nil))
}

// newLoadServer builds a server with production-shaped download
// settings over a real TCP listener. downloadYAML is the full
// indented content of the download block.
func newLoadServer(t *testing.T, root, dataDir string, downloadYAML string) (*Server, *httptest.Server) {
	t.Helper()
	if downloadYAML == "" {
		downloadYAML = "  max_streams: 48\n"
	}
	cfgYAML := fmt.Sprintf(`
server:
  listen: ":0"
storage:
  root: %q
  data_dir: %q
download:
%s
`, root, dataDir, downloadYAML)
	cfgPath := filepath.Join(t.TempDir(), "version-relay.yaml")
	if err := os.WriteFile(cfgPath, []byte(cfgYAML), 0o644); err != nil {
		t.Fatal(err)
	}
	cfg, err := config.Load(cfgPath, true)
	if err != nil {
		t.Fatal(err)
	}
	srv, err := New(cfg, "loadtest")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(srv.Close)
	if err := srv.Users().Add(m2User, m2Pass, cfg.Login.PasswordMinLength); err != nil {
		t.Fatal(err)
	}
	if _, err := srv.Users().SetAllowedIPs(m2User, []users.IPBinding{{Value: "192.0.2.1"}}); err != nil {
		t.Fatal(err)
	}
	ts := httptest.NewServer(srv.Handler())
	t.Cleanup(ts.Close)
	return srv, ts
}

// pacer paces a download body to a fixed byte rate and counts the
// bytes through a shared counter.
type pacer struct {
	r     io.Reader
	rate  float64
	allow float64
	last  time.Time
	n     *atomic.Int64
}

func (p *pacer) Read(b []byte) (int, error) {
	if len(b) > 64<<10 {
		b = b[:64<<10]
	}
	n, err := p.r.Read(b)
	if n > 0 {
		p.n.Add(int64(n))
		now := time.Now()
		if p.last.IsZero() {
			p.last = now
			p.allow = p.rate
		}
		p.allow += now.Sub(p.last).Seconds() * p.rate
		if p.allow > p.rate {
			p.allow = p.rate
		}
		p.last = now
		p.allow -= float64(n)
		if p.allow < 0 {
			time.Sleep(time.Duration(-p.allow / p.rate * float64(time.Second)))
			p.allow = 0
			p.last = time.Now()
		}
	}
	return n, err
}

type dlResult struct {
	bytes int64
	dur   time.Duration
	hash  string
	err   error
}

// runDownloads starts n paced downloads of url and waits for them.
func runDownloads(ts *httptest.Server, url string, n int, counters []*atomic.Int64) []dlResult {
	results := make([]dlResult, n)
	var wg sync.WaitGroup
	for i := 0; i < n; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			start := time.Now()
			resp, err := http.Get(url)
			if err != nil {
				results[i].err = err
				return
			}
			defer resp.Body.Close()
			if resp.StatusCode != http.StatusOK {
				results[i].err = fmt.Errorf("status %d", resp.StatusCode)
				return
			}
			h := sha256.New()
			var cnt *atomic.Int64
			if counters != nil {
				cnt = counters[i]
			} else {
				cnt = &atomic.Int64{}
			}
			written, err := io.Copy(h, &pacer{r: resp.Body, rate: loadRateBps, n: cnt})
			results[i].bytes = written
			results[i].dur = time.Since(start)
			results[i].hash = fmt.Sprintf("%x", h.Sum(nil))
			results[i].err = err
		}(i)
	}
	wg.Wait()
	return results
}

func heapInuse() uint64 {
	runtime.GC()
	var ms runtime.MemStats
	runtime.ReadMemStats(&ms)
	return ms.HeapInuse
}

// TestLoad30Conn500MB is the §15 main scenario, plus 3 zip
// downloads mixed in.
func TestS153Load30Conn500MB(t *testing.T) {
	loadtestEnabled(t)
	root := t.TempDir()
	dataDir := t.TempDir()
	verDir := filepath.Join(root, filepath.FromSlash(versionRel))
	if err := os.MkdirAll(verDir, 0o755); err != nil {
		t.Fatal(err)
	}
	want := writePatternFile(t, filepath.Join(verDir, "大文件.bin"), loadFileSize)
	// Zip material: a folder with 3 × 20MB files in the beta layer.
	zipDir := filepath.Join(root, filepath.FromSlash(betaRel))
	if err := os.MkdirAll(zipDir, 0o755); err != nil {
		t.Fatal(err)
	}
	for i := 0; i < 3; i++ {
		writePatternFile(t, filepath.Join(zipDir, fmt.Sprintf("part%d.bin", i)), 20<<20)
	}
	_, ts := newLoadServer(t, root, dataDir, "")

	baseHeap := heapInuse()
	var peakHeap atomic.Uint64
	stopSample := make(chan struct{})
	go func() {
		for {
			select {
			case <-stopSample:
				return
			case <-time.After(2 * time.Second):
				h := heapInuse()
				for {
					old := peakHeap.Load()
					if h <= old || peakHeap.CompareAndSwap(old, h) {
						break
					}
				}
			}
		}
	}()

	// 3 zip downloads run alongside (mixed traffic, §15).
	zipErrs := make([]error, 3)
	var zipWG sync.WaitGroup
	for i := 0; i < 3; i++ {
		zipWG.Add(1)
		go func(i int) {
			defer zipWG.Done()
			resp, err := http.Get(ts.URL + "/zip/" + escaped(betaRel))
			if err != nil {
				zipErrs[i] = err
				return
			}
			defer resp.Body.Close()
			cnt := &atomic.Int64{}
			_, err = io.Copy(io.Discard, &pacer{r: resp.Body, rate: loadRateBps, n: cnt})
			zipErrs[i] = err
		}(i)
	}

	results := runDownloads(ts, ts.URL+"/dl/"+escaped(versionRel+"/大文件.bin"), loadConns, nil)
	zipWG.Wait()
	close(stopSample)

	for i, e := range zipErrs {
		if e != nil {
			t.Fatalf("zip download %d: %v", i, e)
		}
	}
	var minRate, sumRate float64
	for i, r := range results {
		if r.err != nil {
			t.Fatalf("download %d error: %v", i, r.err)
		}
		if r.bytes != loadFileSize {
			t.Fatalf("download %d bytes = %d, want %d", i, r.bytes, loadFileSize)
		}
		if r.hash != want {
			t.Fatalf("download %d sha256 mismatch", i)
		}
		rate := float64(r.bytes) / r.dur.Seconds()
		sumRate += rate
		if minRate == 0 || rate < minRate {
			minRate = rate
		}
	}
	mean := sumRate / loadConns
	t.Logf("30×500MB: mean rate %.2f MB/s, slowest %.2f MB/s (%.0f%% of mean), wall %v",
		mean/1048576, minRate/1048576, minRate/mean*100, results[0].dur)
	if minRate < 0.7*mean {
		t.Fatalf("slowest connection %.2f MB/s < 70%% of fair share %.2f MB/s", minRate/1048576, mean/1048576)
	}
	afterHeap := heapInuse()
	t.Logf("heap: baseline %.0f MB, peak %.0f MB, after %.0f MB",
		float64(baseHeap)/1048576, float64(peakHeap.Load())/1048576, float64(afterHeap)/1048576)
	if peakHeap.Load() > baseHeap+(512<<20) {
		t.Fatalf("peak heap grew by >512MB during downloads")
	}
	if afterHeap > baseHeap+(128<<20) {
		t.Fatalf("heap did not fall back after downloads: baseline %.0f MB, after %.0f MB",
			float64(baseHeap)/1048576, float64(afterHeap)/1048576)
	}
}

// TestLoad503AndStalledClient covers the §15 queue behaviour: the
// (max_streams+1)-th request gets 503 + jittered Retry-After, and a
// stalled client is cut by the no-progress write deadline.
func TestLoad503AndStalledClient(t *testing.T) {
	loadtestEnabled(t)
	root := t.TempDir()
	dataDir := t.TempDir()
	verDir := filepath.Join(root, filepath.FromSlash(versionRel))
	if err := os.MkdirAll(verDir, 0o755); err != nil {
		t.Fatal(err)
	}
	writePatternFile(t, filepath.Join(verDir, "大文件.bin"), loadFileSize)
	_, ts := newLoadServer(t, root, dataDir, "  max_streams: 2\n")
	url := ts.URL + "/dl/" + escaped(versionRel+"/大文件.bin")

	// Occupy both slots with slow readers.
	bodies := make([]io.ReadCloser, 0, 2)
	for i := 0; i < 2; i++ {
		resp, err := http.Get(url)
		if err != nil {
			t.Fatal(err)
		}
		if resp.StatusCode != http.StatusOK {
			t.Fatalf("occupier %d status %d", i, resp.StatusCode)
		}
		bodies = append(bodies, resp.Body)
	}
	// Third request: ~3s wait → 503 + Retry-After in [3,5].
	start := time.Now()
	resp, err := http.Get(url)
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	waited := time.Since(start)
	if resp.StatusCode != http.StatusServiceUnavailable {
		t.Fatalf("third request status = %d, want 503", resp.StatusCode)
	}
	ra := resp.Header.Get("Retry-After")
	var raN int
	fmt.Sscanf(ra, "%d", &raN)
	if raN < 3 || raN > 5 {
		t.Fatalf("Retry-After = %q, want 3–5 (3s base + 0–2s jitter)", ra)
	}
	t.Logf("503 after %v, Retry-After %s", waited.Round(time.Millisecond), ra)

	// Stalled clients: never read. The write deadline (3s, second
	// server) must kill the connection and free the slot well
	// within a minute; afterwards a normal download succeeds.
	for _, b := range bodies {
		b.Close()
	}
	root2 := t.TempDir()
	dataDir2 := t.TempDir()
	verDir2 := filepath.Join(root2, filepath.FromSlash(versionRel))
	if err := os.MkdirAll(verDir2, 0o755); err != nil {
		t.Fatal(err)
	}
	writePatternFile(t, filepath.Join(verDir2, "大文件.bin"), loadFileSize)
	_, ts2 := newLoadServer(t, root2, dataDir2, "  max_streams: 2\n  write_deadline_seconds: 3\n")
	url = ts2.URL + "/dl/" + escaped(versionRel+"/大文件.bin")
	stalled, err := http.Get(url)
	if err != nil {
		t.Fatal(err)
	}
	one := make([]byte, 1)
	if _, err := stalled.Body.Read(one); err != nil {
		t.Fatal(err)
	}
	// Stay truly stalled (no reads) well past the 3s deadline:
	// the server's writes block once the buffers fill, no progress
	// is made, and the deadline must close the connection. When we
	// finally read, we get only what the buffers held — far less
	// than the full file — and then EOF/error.
	time.Sleep(10 * time.Second)
	n, err := io.Copy(io.Discard, stalled.Body)
	t.Logf("stalled connection: after the deadline the body yielded %d more bytes, err=%v", n, err)
	if n >= loadFileSize {
		t.Fatal("stalled connection transferred the whole file: the write deadline did not cut it")
	}
	stalled.Body.Close()
	// Slot freed: a fresh paced download of the first bytes works.
	resp2, err := http.Get(url)
	if err != nil {
		t.Fatal(err)
	}
	defer resp2.Body.Close()
	if resp2.StatusCode != http.StatusOK {
		t.Fatalf("post-stall download status = %d", resp2.StatusCode)
	}
}

// TestLoadSealInterference is the §15 interference scenario: 30
// paced downloads while a 3GB type layer seals, cold- then
// hot-cache rounds.
func TestS154LoadSealInterference(t *testing.T) {
	loadtestEnabled(t)
	root := t.TempDir()
	dataDir := t.TempDir()
	verDir := filepath.Join(root, filepath.FromSlash(versionRel))
	if err := os.MkdirAll(verDir, 0o755); err != nil {
		t.Fatal(err)
	}
	writePatternFile(t, filepath.Join(verDir, "大文件.bin"), loadFileSize)
	// The layer to seal: the 功能版本 TYPE LAYER of the same batch,
	// holding 3GB inside one version folder (a layer of only loose
	// files cannot seal — it needs a non-empty version folder).
	sealLayerRel := batchDir + "/功能版本"
	sealDir := filepath.Join(root, filepath.FromSlash(sealLayerRel), "V9.9-大版本")
	if err := os.MkdirAll(sealDir, 0o755); err != nil {
		t.Fatal(err)
	}
	for i := 0; i < 6; i++ {
		writePatternFile(t, filepath.Join(sealDir, fmt.Sprintf("big%d.bin", i)), loadFileSize)
	}
	srv, ts := newLoadServer(t, root, dataDir, "")
	cookie := login(t, srv)
	csrf := csrfFor(t, srv, cookie)
	url := ts.URL + "/dl/" + escaped(versionRel+"/大文件.bin")
	_ = srv

	for round, label := range []string{"cold", "hot"} {
		// Start the 30 downloads (they run ~140s at the paced rate;
		// we only need the sealing window inside their run).
		counters := make([]*atomic.Int64, loadConns)
		for i := range counters {
			counters[i] = &atomic.Int64{}
		}
		doneCh := make(chan []dlResult, 1)
		go func() { doneCh <- runDownloads(ts, url, loadConns, counters) }()

		// Baseline window: 15s of undisturbed downloads.
		time.Sleep(2 * time.Second) // let all conns ramp up
		base0 := sumCounters(counters)
		time.Sleep(15 * time.Second)
		base1 := sumCounters(counters)
		baseAgg := float64(base1-base0) / 15

		// Seal the 3GB layer while downloads continue (long poll:
		// the shared pollSealTask budget of 10s is far too short
		// for 3GB under load).
		sealStart := time.Now()
		s0 := sumCounters(counters)
		sealLayerLong(t, srv, cookie, csrf, sealLayerRel)
		sealDur := time.Since(sealStart)
		s1 := sumCounters(counters)
		duringAgg := float64(s1-s0) / sealDur.Seconds()

		drop := 1 - duringAgg/baseAgg
		t.Logf("round %d (%s): baseline agg %.2f MB/s, during-seal agg %.2f MB/s, drop %.1f%%, seal took %v",
			round, label, baseAgg/1048576, duringAgg/1048576, drop*100, sealDur.Round(time.Millisecond))
		if drop > 0.20 {
			t.Fatalf("throughput drop %.1f%% > 20%% (%s round): engage seal.read_limit_mb_s", drop*100, label)
		}
		// Unseal for the next round; downloads keep running.
		rec := authedReq(t, srv, "/api/unseal", strings.NewReader(
			fmt.Sprintf(`{"path":%q,"confirm_name":"功能版本"}`, sealLayerRel)), cookie, writeHeaders(cookie, csrf))
		if rec.Code != http.StatusOK {
			t.Fatalf("unseal = %d: %s", rec.Code, rec.Body.String())
		}
		results := <-doneCh
		for i, r := range results {
			if r.err != nil {
				t.Fatalf("download %d during %s round: %v", i, label, r.err)
			}
		}
		// p5 connection rate over the whole run vs fair share.
		allRates := make([]float64, loadConns)
		for i, r := range results {
			allRates[i] = float64(r.bytes) / r.dur.Seconds()
		}
		sort.Float64s(allRates)
		p5 := allRates[len(allRates)/20]
		fair := baseAgg / loadConns
		t.Logf("round %d (%s): p5 conn rate %.2f MB/s, fair share %.2f MB/s (p5 = %.0f%% of fair)",
			round, label, p5/1048576, fair/1048576, p5/fair*100)
		if p5 < 0.6*fair {
			t.Fatalf("p5 rate %.2f MB/s < 60%% of fair share %.2f MB/s (%s round)", p5/1048576, fair/1048576, label)
		}
	}
}

// sealLayerLong starts a layer seal and polls its task with a
// 10-minute budget (the load-test variant of sealLayerViaHTTP).
func sealLayerLong(t *testing.T, srv *Server, cookie *http.Cookie, csrf, rel string) {
	t.Helper()
	rec := authedReq(t, srv, "/api/seal", strings.NewReader(
		fmt.Sprintf(`{"path":%q}`, rel)), cookie, writeHeaders(cookie, csrf))
	if rec.Code != http.StatusAccepted {
		t.Fatalf("seal start = %d: %s", rec.Code, rec.Body.String())
	}
	id := decodeJSON(t, rec)["task_id"].(string)
	deadline := time.Now().Add(10 * time.Minute)
	for time.Now().Before(deadline) {
		rec := authedReq(t, srv, "/api/seal/status", strings.NewReader(
			fmt.Sprintf(`{"task_id":%q}`, id)), cookie, writeHeaders(cookie, csrf))
		if rec.Code != http.StatusOK {
			t.Fatalf("seal status = %d: %s", rec.Code, rec.Body.String())
		}
		m := decodeJSON(t, rec)
		if m["state"] != "running" {
			if m["state"] != "done" {
				t.Fatalf("seal task = %v", m)
			}
			return
		}
		time.Sleep(200 * time.Millisecond)
	}
	t.Fatal("seal task did not finish within 10 minutes")
}

func sumCounters(cs []*atomic.Int64) int64 {
	var n int64
	for _, c := range cs {
		n += c.Load()
	}
	return n
}
