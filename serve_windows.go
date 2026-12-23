//go:build windows

package main

// Windows service runtime (§8.4): the SCM side of install-service.
//
// install-service registers this exe with the Service Control
// Manager; when the SCM starts it, the process MUST speak the
// service control protocol (golang.org/x/sys/windows/svc) — report
// StartPending → Running, honour Stop/Shutdown, report Stopped.
// Without it the SCM waits for a response that never comes and fails
// the start with error 1053. Console runs are untouched: the hook
// below only engages when the process was actually launched by the
// SCM (svc.IsWindowsService).

import (
	"fmt"
	"path/filepath"

	"golang.org/x/sys/windows/svc"
	"golang.org/x/sys/windows/svc/eventlog"

	"version-relay/internal/audit"
	"version-relay/internal/config"
	"version-relay/internal/web"
)

// runAsServiceIfNeeded hands the process to the SCM dispatcher when
// it was started as a service. handled=false means "console run,
// carry on as before".
func runAsServiceIfNeeded(cfgPath string, explicit bool) (handled bool, code int) {
	isSvc, err := svc.IsWindowsService()
	if err != nil || !isSvc {
		return false, 0
	}
	// The name only labels event-log lines: the SCM ignores it for a
	// service that has its own process.
	service := config.DefaultServiceName
	if in, err := config.LoadInstance(cfgPath); err == nil {
		service = in.ServiceName
	}
	h := &vrServiceHandler{cfgPath: cfgPath, explicit: explicit, service: service}
	if err := svc.Run(service, h); err != nil {
		logEventError(service, fmt.Sprintf("VersionRelay 服务运行失败: %v", err))
		return true, 1
	}
	return true, h.exitCode
}

// logEventError writes one line to the Windows event log (source
// registered by install-service). Best effort by design: diagnostics
// must never take the service down, and the data-dir service log
// remains the primary record once the config is loaded.
func logEventError(service, msg string) {
	elog, err := eventlog.Open(service)
	if err != nil {
		return
	}
	_ = elog.Error(1, msg)
	elog.Close()
}

type vrServiceHandler struct {
	cfgPath  string
	explicit bool
	service  string
	exitCode int
}

func (h *vrServiceHandler) Execute(_ []string, r <-chan svc.ChangeRequest, changes chan<- svc.Status) (bool, uint32) {
	var (
		srv     *web.Server
		fileLog *audit.DailyWriter
	)
	// logf is the diagnostic sink handed to runServiceControl: the
	// data-dir service log once it exists, plus the event log so a
	// failure is findable even before the config (and thus the data
	// dir) is known. Console output is never used — under the SCM
	// there is no console.
	logf := func(msg string) {
		if fileLog != nil {
			fileLog.WriteLine(msg)
		}
		logEventError(h.service, "VersionRelay: "+msg)
	}
	report := func(st svcState) {
		var status svc.Status
		switch st {
		case svcStateStartPending:
			// web.New includes a bounded JFrog self-check (≤15s);
			// 30s of wait hint keeps the SCM patient.
			status = svc.Status{State: svc.StartPending, WaitHint: 30000}
		case svcStateRunning:
			status = svc.Status{State: svc.Running, Accepts: svc.AcceptStop | svc.AcceptShutdown}
		case svcStateStopPending:
			// HTTP drain is capped at 10s (web.shutdownTimeout);
			// Close afterwards is quick.
			status = svc.Status{State: svc.StopPending, WaitHint: 20000}
		case svcStateStopped:
			status = svc.Status{State: svc.Stopped}
		}
		changes <- status
	}
	// Translate SCM requests into the neutral control vocabulary.
	controls := make(chan svcControl, 4)
	go func() {
		for c := range r {
			switch c.Cmd {
			case svc.Stop:
				controls <- svcControlStop
			case svc.Shutdown:
				controls <- svcControlShutdown
			case svc.Interrogate:
				controls <- svcControlInterrogate
			default:
				// ParamChange and friends: not acted on.
			}
		}
	}()
	start := func() (func(bool), <-chan error, error) {
		cfg, err := config.Load(h.cfgPath, h.explicit)
		if err != nil {
			return nil, nil, fmt.Errorf("配置加载失败: %w", err)
		}
		if w, werr := audit.NewDailyWriter(filepath.Join(cfg.Storage.DataDir, "logs"), "service-"); werr == nil {
			fileLog = w
		}
		s, err := web.New(cfg, Version)
		if err != nil {
			return nil, nil, fmt.Errorf("服务初始化失败: %w", err)
		}
		srv = s
		if fileLog != nil {
			fileLog.WriteLine(fmt.Sprintf(
				"VersionRelay %s 以 Windows 服务模式启动: 监听 %s 存储根=%s 数据目录=%s",
				Version, cfg.Server.Listen, cfg.Storage.Root, cfg.Storage.DataDir))
		}
		// Bind the listener BEFORE runServiceControl reports
		// Running (disposition D12): StartBound binds synchronously,
		// so a port collision fails the boot right here with the
		// real error — the SCM never sees a false Running followed
		// by a flash exit. The returned stop function drains
		// gracefully on Stop and cuts the drain short on Shutdown
		// (disposition D13).
		stop, exited, err := s.StartBound()
		if err != nil {
			return nil, nil, fmt.Errorf("服务监听启动失败: %w", err)
		}
		return stop, exited, nil
	}

	code := runServiceControl(report, logf, start, controls)
	if srv != nil {
		srv.Close()
	}
	if fileLog != nil {
		fileLog.WriteLine(fmt.Sprintf("VersionRelay 服务已停止（退出码 %d）", code))
		fileLog.Close()
	}
	h.exitCode = code
	return false, uint32(code)
}
