package web

// R3 evidence for the M3 review (§15): the full-queue 503
// with jittered Retry-After and a successful retry, Range-resume
// integrity, and the stalled-client write deadline freeing its
// slot. These run UNGATED (unlike the VR_LOADTEST=1 load suite):
// they are the always-on proofs for the review items. The default
// write deadline of 120s itself is pinned by the config test
// TestDefaultMaxStreams48; the stall test below uses a shortened
// configured value, as the review allows.

import (
	"crypto/sha256"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"testing"
	"time"
)

// R3①: with all 48 download slots occupied, the 49th request
// queues (~3s) and then gets a 503 whose Retry-After carries the
// 0–2s jitter (3–5s total); once a slot frees, a retry succeeds.
func TestM3R3FullQueue503ThenRetrySucceeds(t *testing.T) {
	root := t.TempDir()
	dataDir := t.TempDir()
	verDir := filepath.Join(root, filepath.FromSlash(versionRel))
	if err := os.MkdirAll(verDir, 0o755); err != nil {
		t.Fatal(err)
	}
	rel := versionRel + "/满额.bin"
	writePatternFile(t, filepath.Join(verDir, "满额.bin"), 32<<20)
	_, ts := newLoadServer(t, root, dataDir, "") // default: max_streams 48
	url := ts.URL + "/dl/" + escaped(rel)
	client := &http.Client{}

	// Occupy every slot: headers return immediately, bodies stay
	// unread so the handlers hold their slots.
	held := make([]*http.Response, 0, 48)
	defer func() {
		for _, resp := range held {
			resp.Body.Close()
		}
	}()
	for i := 0; i < 48; i++ {
		resp, err := client.Get(url)
		if err != nil {
			t.Fatalf("occupier %d: %v", i, err)
		}
		if resp.StatusCode != http.StatusOK {
			t.Fatalf("occupier %d = %d, want 200", i, resp.StatusCode)
		}
		held = append(held, resp)
	}

	// The 49th request queues, then is refused.
	start := time.Now()
	resp, err := client.Get(url)
	if err != nil {
		t.Fatalf("49th request: %v", err)
	}
	elapsed := time.Since(start)
	ra := resp.Header.Get("Retry-After")
	resp.Body.Close()
	if resp.StatusCode != http.StatusServiceUnavailable {
		t.Fatalf("49th request = %d, want 503", resp.StatusCode)
	}
	if ra != "3" && ra != "4" && ra != "5" {
		t.Fatalf("Retry-After = %q, want 3–5 (3s base + 0–2s jitter)", ra)
	}
	if elapsed < 2500*time.Millisecond {
		t.Fatalf("49th request refused after %v, want a ~3s queue wait first", elapsed)
	}

	// Free one slot; a retry now succeeds.
	held[0].Body.Close()
	deadline := time.Now().Add(20 * time.Second)
	for {
		resp, err := client.Get(url)
		if err == nil && resp.StatusCode == http.StatusOK {
			n, _ := io.Copy(io.Discard, resp.Body)
			resp.Body.Close()
			if n != 32<<20 {
				t.Fatalf("retry download = %d bytes, want %d", n, 32<<20)
			}
			break
		}
		if err == nil {
			resp.Body.Close()
		}
		if time.Now().After(deadline) {
			t.Fatal("retry after freeing a slot never succeeded")
		}
		time.Sleep(300 * time.Millisecond)
	}
}

// R3②: a download resumed with Range after a dropped connection
// reassembles into a file whose sha256 matches the whole file.
func TestM3R3RangeResumeSHA256(t *testing.T) {
	root := t.TempDir()
	dataDir := t.TempDir()
	verDir := filepath.Join(root, filepath.FromSlash(versionRel))
	if err := os.MkdirAll(verDir, 0o755); err != nil {
		t.Fatal(err)
	}
	rel := versionRel + "/续传.bin"
	const size = 3<<20 + 12345
	want := writePatternFile(t, filepath.Join(verDir, "续传.bin"), size)
	_, ts := newLoadServer(t, root, dataDir, "")
	url := ts.URL + "/dl/" + escaped(rel)
	client := &http.Client{}

	const split = 1000000
	get := func(rng string) ([]byte, *http.Response) {
		req, err := http.NewRequest(http.MethodGet, url, nil)
		if err != nil {
			t.Fatal(err)
		}
		if rng != "" {
			req.Header.Set("Range", rng)
		}
		resp, err := client.Do(req)
		if err != nil {
			t.Fatalf("GET %s: %v", rng, err)
		}
		defer resp.Body.Close()
		body, err := io.ReadAll(resp.Body)
		if err != nil {
			t.Fatalf("read %s: %v", rng, err)
		}
		return body, resp
	}

	part1, resp1 := get(fmt.Sprintf("bytes=0-%d", split-1))
	if resp1.StatusCode != http.StatusPartialContent || len(part1) != split {
		t.Fatalf("part1 = %d/%d bytes, want 206/%d", resp1.StatusCode, len(part1), split)
	}
	// The connection "drops" here (part1's body is closed); resume
	// from the split point.
	part2, resp2 := get(fmt.Sprintf("bytes=%d-", split))
	if resp2.StatusCode != http.StatusPartialContent {
		t.Fatalf("part2 = %d, want 206", resp2.StatusCode)
	}
	if cr := resp2.Header.Get("Content-Range"); cr != fmt.Sprintf("bytes %d-%d/%d", split, size-1, size) {
		t.Fatalf("part2 Content-Range = %q", cr)
	}
	joined := append(part1, part2...)
	if got := fmt.Sprintf("%x", sha256.Sum256(joined)); got != want {
		t.Fatalf("resumed file sha256 = %s, want %s", got, want)
	}
}

// R3③: a client that stops reading is cut after the configured
// write deadline and its slot returns to the pool (proven by a
// fresh full download succeeding on a 1-slot server). The default
// deadline (120s) is pinned by TestDefaultMaxStreams48 in the
// config package; this test shortens it to 2s.
func TestS155M3R3StalledClientSlotFreed(t *testing.T) {
	root := t.TempDir()
	dataDir := t.TempDir()
	verDir := filepath.Join(root, filepath.FromSlash(versionRel))
	if err := os.MkdirAll(verDir, 0o755); err != nil {
		t.Fatal(err)
	}
	rel := versionRel + "/停滞.bin"
	const size = 8 << 20
	want := writePatternFile(t, filepath.Join(verDir, "停滞.bin"), size)
	_, ts := newLoadServer(t, root, dataDir, "  max_streams: 1\n  write_deadline_seconds: 2\n")
	url := ts.URL + "/dl/" + escaped(rel)
	client := &http.Client{}

	resp, err := client.Get(url)
	if err != nil {
		t.Fatal(err)
	}
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("stalled download = %d, want 200", resp.StatusCode)
	}
	// Read one byte, then stop reading entirely.
	if _, err := resp.Body.Read(make([]byte, 1)); err != nil {
		t.Fatalf("first read: %v", err)
	}
	time.Sleep(6 * time.Second) // 2s deadline + drain margin
	rest, _ := io.ReadAll(resp.Body)
	resp.Body.Close()
	if got := 1 + len(rest); got >= size {
		t.Fatalf("stalled client received the whole file (%d bytes); deadline never cut it", got)
	}

	// The slot must be back: a fresh download completes in full.
	resp2, err := client.Get(url)
	if err != nil {
		t.Fatal(err)
	}
	defer resp2.Body.Close()
	if resp2.StatusCode != http.StatusOK {
		t.Fatalf("post-stall download = %d, want 200 (slot leaked?)", resp2.StatusCode)
	}
	body, err := io.ReadAll(resp2.Body)
	if err != nil {
		t.Fatal(err)
	}
	if got := fmt.Sprintf("%x", sha256.Sum256(body)); got != want {
		t.Fatalf("post-stall download sha256 = %s, want %s", got, want)
	}
}
