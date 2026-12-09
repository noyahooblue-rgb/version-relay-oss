package main

import (
	"errors"
	"sync"
	"testing"
	"time"
)

// stateRecorder collects reported transitions in order.
type stateRecorder struct {
	mu     sync.Mutex
	states []svcState
}

func (r *stateRecorder) report(s svcState) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.states = append(r.states, s)
}

func (r *stateRecorder) got() []svcState {
	r.mu.Lock()
	defer r.mu.Unlock()
	return append([]svcState(nil), r.states...)
}

func wantStates(t *testing.T, r *stateRecorder, want []svcState) {
	t.Helper()
	got := r.got()
	if len(got) != len(want) {
		t.Fatalf("states = %v, want %v", got, want)
	}
	for i := range want {
		if got[i] != want[i] {
			t.Fatalf("states = %v, want %v", got, want)
		}
	}
}

func noopLog(string) {}

// TestServiceControlBootFailure: a failed boot reports
// StartPending → Stopped and yields exit code 1, with the cause
// passed to the diagnostic log.
func TestServiceControlBootFailure(t *testing.T) {
	rec := &stateRecorder{}
	var logged []string
	code := runServiceControl(rec.report,
		func(s string) { logged = append(logged, s) },
		func() (func(bool), <-chan error, error) {
			return nil, nil, errors.New("配置加载失败: boom")
		},
		make(chan svcControl))
	if code != 1 {
		t.Fatalf("exit code = %d, want 1", code)
	}
	wantStates(t, rec, []svcState{svcStateStartPending, svcStateStopped})
	if len(logged) != 1 || logged[0] == "" {
		t.Fatalf("expected one diagnostic log line, got %v", logged)
	}
}

// TestServiceControlStop: Stop while running reports
// StartPending → Running → StopPending → Stopped, invokes the
// stop hook with fast=false (graceful drain), and yields 0 once
// the server confirms its exit.
func TestServiceControlStop(t *testing.T) {
	rec := &stateRecorder{}
	exited := make(chan error, 1)
	stopFast := make(chan bool, 1)
	start := func() (func(bool), <-chan error, error) {
		return func(fast bool) {
			stopFast <- fast
			exited <- nil
		}, exited, nil
	}
	controls := make(chan svcControl, 2)
	controls <- svcControlInterrogate
	controls <- svcControlStop
	code := runServiceControl(rec.report, noopLog, start, controls)
	if code != 0 {
		t.Fatalf("exit code = %d, want 0", code)
	}
	select {
	case fast := <-stopFast:
		if fast {
			t.Fatal("Stop must request the graceful drain (fast=false)")
		}
	default:
		t.Fatal("stop hook was not invoked")
	}
	// Interrogate re-reports Running once before the stop sequence.
	wantStates(t, rec, []svcState{
		svcStateStartPending, svcStateRunning, svcStateRunning,
		svcStateStopPending, svcStateStopped,
	})
}

// TestServiceControlShutdownFast: Shutdown (OS power-off) must ask
// for the FAST stop (disposition D13) — the ~5s OS kill budget does
// not fit the graceful 10s drain.
func TestServiceControlShutdownFast(t *testing.T) {
	rec := &stateRecorder{}
	exited := make(chan error, 1)
	stopFast := make(chan bool, 1)
	start := func() (func(bool), <-chan error, error) {
		return func(fast bool) {
			stopFast <- fast
			exited <- nil
		}, exited, nil
	}
	controls := make(chan svcControl, 1)
	controls <- svcControlShutdown
	code := runServiceControl(rec.report, noopLog, start, controls)
	if code != 0 {
		t.Fatalf("exit code = %d, want 0", code)
	}
	select {
	case fast := <-stopFast:
		if !fast {
			t.Fatal("Shutdown must request the fast stop (fast=true)")
		}
	default:
		t.Fatal("stop hook was not invoked")
	}
	wantStates(t, rec, []svcState{
		svcStateStartPending, svcStateRunning, svcStateStopPending, svcStateStopped,
	})
}

// TestServiceControlServerCrash: the HTTP stack dying on its own
// reports Stopped and yields 1 (so the SCM failure-restart policy
// configured at install time can kick in).
func TestServiceControlServerCrash(t *testing.T) {
	rec := &stateRecorder{}
	exited := make(chan error, 1)
	exited <- errors.New("listen tcp: bind: address already in use")
	start := func() (func(bool), <-chan error, error) {
		return func(bool) {}, exited, nil
	}
	code := runServiceControl(rec.report, noopLog, start, make(chan svcControl))
	if code != 1 {
		t.Fatalf("exit code = %d, want 1", code)
	}
	wantStates(t, rec, []svcState{svcStateStartPending, svcStateRunning, svcStateStopped})
}

// TestServiceControlShutdownError: an error surfaced while draining
// after a Stop request still ends Stopped, but yields 1.
func TestServiceControlShutdownError(t *testing.T) {
	rec := &stateRecorder{}
	exited := make(chan error, 1)
	start := func() (func(bool), <-chan error, error) {
		return func(bool) { exited <- errors.New("关停超时") }, exited, nil
	}
	controls := make(chan svcControl, 1)
	controls <- svcControlShutdown
	code := runServiceControl(rec.report, noopLog, start, controls)
	if code != 1 {
		t.Fatalf("exit code = %d, want 1", code)
	}
	wantStates(t, rec, []svcState{
		svcStateStartPending, svcStateRunning, svcStateStopPending, svcStateStopped,
	})
}

// TestServiceControlStopWaitsForDrain: the Stopped report must not
// be emitted before the server confirms it has actually exited.
func TestServiceControlStopWaitsForDrain(t *testing.T) {
	rec := &stateRecorder{}
	exited := make(chan error)
	release := make(chan struct{})
	start := func() (func(bool), <-chan error, error) {
		return func(bool) {
			go func() {
				<-release
				exited <- nil
			}()
		}, exited, nil
	}
	controls := make(chan svcControl, 1)
	controls <- svcControlStop
	done := make(chan int, 1)
	go func() { done <- runServiceControl(rec.report, noopLog, start, controls) }()
	select {
	case <-done:
		t.Fatal("returned before the server finished draining")
	case <-time.After(100 * time.Millisecond):
	}
	close(release)
	select {
	case code := <-done:
		if code != 0 {
			t.Fatalf("exit code = %d, want 0", code)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("did not return after drain completed")
	}
	wantStates(t, rec, []svcState{
		svcStateStartPending, svcStateRunning, svcStateStopPending, svcStateStopped,
	})
}

// --- parseScQueryState -------------------------------------------------
//
// Samples are verbatim-shaped `sc.exe query` outputs. The RUNNING
// sample is the regression case for the 2026-11-24 root cause: the
// TYPE line's "20" precedes the STATE line and must never be the
// value returned.

const scQueryRunningSample = "\r\n" +
	"SERVICE_NAME: VersionRelay \r\n" +
	"        TYPE               : 20  WIN32_SHARE_PROCESS \r\n" +
	"        STATE              : 4  RUNNING \r\n" +
	"                                (STOPPABLE, NOT_PAUSABLE, ACCEPTS_SHUTDOWN)\r\n" +
	"        WIN32_EXIT_CODE    : 0  (0x0)\r\n" +
	"        SERVICE_EXIT_CODE  : 0  (0x0)\r\n" +
	"        CHECKPOINT         : 0x0\r\n" +
	"        WAIT_HINT          : 0x0\r\n"

const scQueryStoppedSample = "\r\n" +
	"SERVICE_NAME: VersionRelay \r\n" +
	"        TYPE               : 20  WIN32_SHARE_PROCESS \r\n" +
	"        STATE              : 1  STOPPED \r\n" +
	"        WIN32_EXIT_CODE    : 0  (0x0)\r\n" +
	"        SERVICE_EXIT_CODE  : 0  (0x0)\r\n" +
	"        CHECKPOINT         : 0x0\r\n" +
	"        WAIT_HINT          : 0x0\r\n"

const scQueryStartPendingSample = "\r\n" +
	"SERVICE_NAME: VersionRelay \r\n" +
	"        TYPE               : 20  WIN32_SHARE_PROCESS \r\n" +
	"        STATE              : 2  START_PENDING \r\n" +
	"                                (STOPPABLE, NOT_PAUSABLE, ACCEPTS_SHUTDOWN)\r\n" +
	"        WIN32_EXIT_CODE    : 0  (0x0)\r\n" +
	"        SERVICE_EXIT_CODE  : 0  (0x0)\r\n" +
	"        CHECKPOINT         : 0x1\r\n" +
	"        WAIT_HINT          : 0x7530\r\n"

func TestParseScQueryState(t *testing.T) {
	cases := []struct {
		name string
		out  string
		want int
	}{
		{"running (TYPE 20 must not win)", scQueryRunningSample, scStateRunning},
		{"stopped", scQueryStoppedSample, scStateStopped},
		{"start pending", scQueryStartPendingSample, 2},
	}
	for _, c := range cases {
		got, err := parseScQueryState(c.out)
		if err != nil {
			t.Errorf("%s: unexpected error: %v", c.name, err)
			continue
		}
		if got != c.want {
			t.Errorf("%s: state = %d, want %d", c.name, got, c.want)
		}
	}
}

func TestParseScQueryStateNoStateLine(t *testing.T) {
	// `sc.exe query` for a missing service (1060) has no STATE line;
	// parsing must fail loudly instead of inventing a state.
	out := "[SC] EnumQueryServicesStatus:OpenService FAILED 1060:\r\n\r\n" +
		"The specified service does not exist as an installed service.\r\n"
	if _, err := parseScQueryState(out); err == nil {
		t.Fatal("expected error for output without a STATE line, got nil")
	}
}

// --- healthBodyOK (disposition D21) --------------------------------

func TestHealthBodyOK(t *testing.T) {
	cases := []struct {
		name string
		body string
		want bool
	}{
		{"real shape", "ok\nversion-relay 0.5.5-m5\n", true},
		{"CRLF shape", "ok\r\nversion-relay 0.5.5-m5\r\n", true},
		{"no trailing newline", "ok\nversion-relay 0.5.5-m5", true},
		{"foreign service body", "OK\n", false},
		{"json health of another app", "{\"status\":\"ok\"}\n", false},
		{"ok but no version line", "ok\n", false},
		{"ok but wrong product", "ok\nother-service 1.0\n", false},
		{"empty", "", false},
	}
	for _, c := range cases {
		if got := healthBodyOK(c.body); got != c.want {
			t.Errorf("%s: healthBodyOK(%q) = %v, want %v", c.name, c.body, got, c.want)
		}
	}
}
