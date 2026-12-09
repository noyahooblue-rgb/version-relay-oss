//go:build !windows

package jfrog

import (
	"fmt"
	"os"
	"os/exec"
	"strings"
	"syscall"
	"time"
)

// ensureKillOnCloseJob: Windows job objects have no analogue here
// (the service target is Windows); the manager-context layer of
// D14 — Manager.Close cancelling every task context — applies on
// every platform, so there is nothing to degrade and no error.
func ensureKillOnCloseJob() error { return nil }

// configureCmdProcessGroup puts the CLI command in its own process group so
// cancelling its context terminates the CLI and any child processes cleanly.
func configureCmdProcessGroup(cmd *exec.Cmd) {
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	cmd.Cancel = func() error {
		if cmd.Process != nil {
			_ = syscall.Kill(-cmd.Process.Pid, syscall.SIGKILL)
		}
		return nil
	}
	cmd.WaitDelay = 500 * time.Millisecond
}

func isProcessAlive(pid int) bool {
	if pid <= 0 {
		return false
	}
	if err := syscall.Kill(pid, 0); err != nil {
		return false
	}
	// On Linux, a killed child waiting to be reaped by init is in 'Z' (zombie)
	// state and still answers Kill(pid, 0) with nil; treat zombies as dead.
	if raw, err := os.ReadFile(fmt.Sprintf("/proc/%d/stat", pid)); err == nil {
		s := string(raw)
		if idx := strings.LastIndex(s, ") "); idx >= 0 && idx+2 < len(s) {
			if s[idx+2] == 'Z' || s[idx+2] == 'X' {
				return false
			}
		}
	}
	return true
}
