package web

import (
	"context"
	"fmt"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"testing"
	"time"

	"version-relay/internal/config"
)

// newRunContextServer builds a Server bound to a concrete loopback
// address (the shared fixture uses ":0", whose port is unknowable —
// RunContext tests need to dial the server and to collide with it).
func newRunContextServer(t *testing.T, listen string) *Server {
	t.Helper()
	root := t.TempDir()
	dataDir := t.TempDir()
	cfgYAML := fmt.Sprintf(`
server:
  listen: %q
storage:
  root: %q
  data_dir: %q
download:
  max_streams: 2
`, listen, root, dataDir)
	cfgPath := filepath.Join(t.TempDir(), "version-relay.yaml")
	if err := os.WriteFile(cfgPath, []byte(cfgYAML), 0o644); err != nil {
		t.Fatal(err)
	}
	cfg, err := config.Load(cfgPath, true)
	if err != nil {
		t.Fatal(err)
	}
	srv, err := New(cfg, "test")
	if err != nil {
		t.Fatal(err)
	}
	return srv
}

func freeAddr(t *testing.T) string {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	addr := ln.Addr().String()
	if err := ln.Close(); err != nil {
		t.Fatal(err)
	}
	return addr
}

// TestRunContextGracefulShutdown: the server answers health checks,
// then a context cancel drains it and RunContext reports nil — the
// exact contract Windows service mode relies on for SCM Stop.
func TestRunContextGracefulShutdown(t *testing.T) {
	addr := freeAddr(t)
	srv := newRunContextServer(t, addr)
	defer srv.Close()

	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { done <- srv.RunContext(ctx) }()

	client := &http.Client{Timeout: time.Second}
	deadline := time.Now().Add(5 * time.Second)
	for {
		resp, err := client.Get("http://" + addr + "/api/health")
		if err == nil {
			resp.Body.Close()
			if resp.StatusCode == http.StatusOK {
				break
			}
		}
		if time.Now().After(deadline) {
			t.Fatal("server did not answer /api/health within 5s")
		}
		time.Sleep(20 * time.Millisecond)
	}

	cancel()
	select {
	case err := <-done:
		if err != nil {
			t.Fatalf("RunContext after cancel = %v, want nil", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("RunContext did not return within 5s of cancel")
	}
}

// TestRunContextBindFailure: a port collision surfaces as a real
// error immediately (not nil, not a hang) so service mode can log it
// and report a failed start instead of dying silently.
func TestRunContextBindFailure(t *testing.T) {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer ln.Close()
	srv := newRunContextServer(t, ln.Addr().String())
	defer srv.Close()

	done := make(chan error, 1)
	go func() { done <- srv.RunContext(context.Background()) }()
	select {
	case err := <-done:
		if err == nil {
			t.Fatal("RunContext on an occupied port = nil, want bind error")
		}
	case <-time.After(5 * time.Second):
		t.Fatal("RunContext did not report the bind failure within 5s")
	}
}

// TestStartBoundBindFailureIsSynchronous (disposition D12): with
// the listener bound up front, a port collision is StartBound's own
// return value — available BEFORE any "running" report could be
// made. (Under the previous bind-in-a-goroutine shape this error
// only existed on the exit channel, after the fact.)
func TestStartBoundBindFailureIsSynchronous(t *testing.T) {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer ln.Close()
	srv := newRunContextServer(t, ln.Addr().String())
	defer srv.Close()

	stop, exited, err := srv.StartBound()
	if err == nil {
		t.Fatal("StartBound on an occupied port = nil error, want bind error")
	}
	if stop != nil || exited != nil {
		t.Fatal("failed StartBound must not hand out a stop func or exit channel")
	}
}

// TestStartBoundServeAndGracefulStop: StartBound serves for real,
// and stop(false) ends it cleanly with a nil exit.
func TestStartBoundServeAndGracefulStop(t *testing.T) {
	addr := freeAddr(t)
	srv := newRunContextServer(t, addr)
	defer srv.Close()

	stop, exited, err := srv.StartBound()
	if err != nil {
		t.Fatalf("StartBound: %v", err)
	}
	resp, err := http.Get("http://" + addr + "/api/health")
	if err != nil {
		t.Fatalf("health via StartBound listener: %v", err)
	}
	body := make([]byte, 64)
	n, _ := resp.Body.Read(body)
	resp.Body.Close()
	if resp.StatusCode != http.StatusOK || n < 2 || string(body[:2]) != "ok" {
		t.Fatalf("health response = %d %q", resp.StatusCode, body[:n])
	}
	stop(false)
	select {
	case err := <-exited:
		if err != nil {
			t.Fatalf("exit after graceful stop = %v, want nil", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("graceful stop did not end the serve within 5s")
	}
}

// stalledDownload starts a download of a large file and reads only
// a token amount, leaving the response in flight with the server
// blocked on write — the drain-blocking shape D13 is about.
func stalledDownload(t *testing.T, srv *Server, addr string) *http.Response {
	t.Helper()
	big := filepath.Join(srv.cfg.Storage.Root, "big.bin")
	f, err := os.Create(big)
	if err != nil {
		t.Fatal(err)
	}
	if err := f.Truncate(64 << 20); err != nil {
		t.Fatal(err)
	}
	f.Close()
	resp, err := http.Get("http://" + addr + "/dl/big.bin")
	if err != nil {
		t.Fatalf("start download: %v", err)
	}
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("download status = %d", resp.StatusCode)
	}
	if _, err := resp.Body.Read(make([]byte, 1)); err != nil {
		t.Fatalf("read first byte: %v", err)
	}
	return resp
}

// TestStartBoundFastStopCutsDrain (disposition D13): with a big
// download stalled in flight, stop(true) must end the serve within
// the fast budget (~1s grace + force close), NOT after the graceful
// 10s drain.
func TestStartBoundFastStopCutsDrain(t *testing.T) {
	addr := freeAddr(t)
	srv := newRunContextServer(t, addr)
	defer srv.Close()
	stop, exited, err := srv.StartBound()
	if err != nil {
		t.Fatalf("StartBound: %v", err)
	}
	resp := stalledDownload(t, srv, addr)
	defer resp.Body.Close()

	start := time.Now()
	stop(true)
	select {
	case err := <-exited:
		if err != nil {
			t.Fatalf("exit after fast stop = %v, want nil", err)
		}
		if d := time.Since(start); d > 4*time.Second {
			t.Fatalf("fast stop took %v, want well under the 10s graceful drain", d)
		}
	case <-time.After(6 * time.Second):
		t.Fatal("fast stop did not end the serve within 6s")
	}
}

// TestStartBoundGracefulStopWaitsForDrain: the same stalled
// download under stop(false) must NOT be cut at the fast budget —
// the serve ends only once the client goes away and the drain
// completes. This is the Stop/Shutdown asymmetry of D13.
func TestStartBoundGracefulStopWaitsForDrain(t *testing.T) {
	addr := freeAddr(t)
	srv := newRunContextServer(t, addr)
	defer srv.Close()
	stop, exited, err := srv.StartBound()
	if err != nil {
		t.Fatalf("StartBound: %v", err)
	}
	resp := stalledDownload(t, srv, addr)

	stop(false)
	select {
	case err := <-exited:
		t.Fatalf("graceful stop ended the serve early (err=%v) despite a stalled in-flight download", err)
	case <-time.After(2500 * time.Millisecond):
	}
	resp.Body.Close() // client leaves: the in-flight request dies, drain completes
	select {
	case err := <-exited:
		if err != nil {
			t.Fatalf("exit after drain = %v, want nil", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("serve did not end after the stalled client went away")
	}
}
