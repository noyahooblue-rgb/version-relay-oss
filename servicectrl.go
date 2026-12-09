package main

import (
	"fmt"
	"regexp"
	"strconv"
	"strings"
)

// Platform-neutral heart of Windows service mode (§8.4).
//
// Why this exists: install-service registers the bare exe with the
// SCM (sc.exe create … serve -config …). A process started by the SCM
// must speak the service control protocol — report StartPending →
// Running, accept Stop/Shutdown, report Stopped — or the SCM kills
// the start attempt with error 1053 ("did not respond in a timely
// fashion"). The first M5 build never did this, so the service
// installed cleanly but could never start. The protocol itself lives
// in the Windows adapter (serve_windows.go, golang.org/x/sys/windows/
// svc); the lifecycle orchestration lives here so it can be unit
// tested on any platform.

// --- sc.exe query output parsing ------------------------------------
//
// SCM service states (SERVICE_STATUS.dwCurrentState) as printed by
// `sc.exe query`. Only the two the installer polls for are named here.
const (
	scStateStopped = 1
	scStateRunning = 4
)

// scStateRe extracts the service state from `sc.exe query` output.
// The pattern anchors on the state NAME, deliberately: a naive
// "first `: <number>` in the output" parse is a trap — the TYPE line
// ("TYPE : 20  WIN32_SHARE_PROCESS") precedes the STATE line in every
// query output and matches first, so the state came back as 20 for a
// service that was in fact RUNNING. install-service's start
// verification then polled the full window without ever seeing 4,
// and reported "服务未能进入运行状态" under a query dump that showed
// STATE: 4 RUNNING (root-caused 2026-11-24 from Windows CI run
// 45395789226; the parse had been wrong since the first M5 build but
// was masked by earlier failures that kept a live service from ever
// reaching the check). WIN32_EXIT_CODE's ": 0  (0x0)" cannot match:
// the token after the number must be a state name.
var scStateRe = regexp.MustCompile(`:\s+(\d+)\s+(STOPPED|START_PENDING|STOP_PENDING|RUNNING|CONTINUE_PENDING|PAUSE_PENDING|PAUSED)\b`)

// parseScQueryState returns the numeric service state (1=stopped,
// 4=running, …) from `sc.exe query <name>` output.
func parseScQueryState(out string) (int, error) {
	m := scStateRe.FindStringSubmatch(out)
	if m == nil {
		return 0, fmt.Errorf("无法从 sc query 输出解析服务状态")
	}
	state, err := strconv.Atoi(m[1])
	if err != nil {
		return 0, fmt.Errorf("无法从 sc query 输出解析服务状态: %w", err)
	}
	return state, nil
}

// healthBodyOK validates an /api/health response body (M5
// review, disposition D21): the endpoint's body has a strong shape
// — first line exactly "ok", second line "version-relay <版本>" —
// and install-service's start verification must check it, not just
// the 200 status. Otherwise another service squatting on the port
// (or a half-started one) passes the self-check falsely. The CI exe
// smoke has always checked the body; the installer now matches it.
func healthBodyOK(body string) bool {
	first, rest, found := strings.Cut(body, "\n")
	if !found || strings.TrimRight(first, "\r") != "ok" {
		return false
	}
	second, _, _ := strings.Cut(rest, "\n")
	return strings.HasPrefix(strings.TrimRight(second, "\r"), "version-relay ")
}

// svcState is a lifecycle transition reported to the service manager.
type svcState int

const (
	svcStateStartPending svcState = iota
	svcStateRunning
	svcStateStopPending
	svcStateStopped
)

// svcControl is a control request delivered by the service manager.
type svcControl int

const (
	svcControlStop svcControl = iota
	svcControlShutdown
	svcControlInterrogate
)

// runServiceControl drives one service lifetime.
//
//   - report receives state transitions in order; it must not block.
//   - logf records a human-readable diagnostic line (service log file
//     / event log on Windows); it must not block or fail the caller.
//   - start boots the HTTP stack — including binding its listener,
//     so a bind failure comes back as the returned error BEFORE
//     Running is reported (disposition D12) — and returns a stop
//     function, a channel that yields the server's exit result
//     exactly once, or an error if boot failed. stop(false) asks
//     for a graceful drain (SCM Stop); stop(true) asks for the fast
//     shutdown cut (SCM Shutdown: the OS gives the process only ~5s
//     total, so the graceful drain must not run its full course —
//     disposition D13).
//   - controls delivers Stop/Shutdown/Interrogate requests.
//
// The return value is the exit code handed back to the service
// manager: 0 for a clean run/stop, 1 when boot or the server failed.
func runServiceControl(
	report func(svcState),
	logf func(string),
	start func() (stop func(fast bool), exited <-chan error, err error),
	controls <-chan svcControl,
) int {
	report(svcStateStartPending)
	stop, exited, err := start()
	if err != nil {
		logf("服务启动失败: " + err.Error())
		report(svcStateStopped)
		return 1
	}
	report(svcStateRunning)
	for {
		select {
		case err := <-exited:
			if err != nil {
				logf("服务异常退出: " + err.Error())
				report(svcStateStopped)
				return 1
			}
			report(svcStateStopped)
			return 0
		case c := <-controls:
			switch c {
			case svcControlInterrogate:
				report(svcStateRunning)
			case svcControlStop:
				report(svcStateStopPending)
				stop(false)
				return waitStopped(report, logf, exited)
			case svcControlShutdown:
				report(svcStateStopPending)
				stop(true)
				return waitStopped(report, logf, exited)
			}
		}
	}
}

// waitStopped completes a Stop/Shutdown: it waits for the server to
// confirm its exit before Stopped is reported, so the SCM never
// believes the process is gone while state is still being flushed.
func waitStopped(report func(svcState), logf func(string), exited <-chan error) int {
	if err := <-exited; err != nil {
		logf("服务关停时报错: " + err.Error())
		report(svcStateStopped)
		return 1
	}
	report(svcStateStopped)
	return 0
}
