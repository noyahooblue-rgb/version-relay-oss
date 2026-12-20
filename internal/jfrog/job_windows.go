//go:build windows

package jfrog

import (
	"context"
	"fmt"
	"os"
	"os/exec"
	"strconv"
	"sync"
	"syscall"
	"time"
	"unsafe"

	"golang.org/x/sys/windows"
)

var (
	killOnCloseJobOnce sync.Once
	killOnCloseJobErr  error
)

// ensureKillOnCloseJob places THIS process in a Windows job object
// flagged JOB_OBJECT_LIMIT_KILL_ON_JOB_CLOSE (M5 review,
// disposition D14, second layer). Child processes inherit job
// membership, so if the service process dies hard — crash, SCM
// kill, the 5-second shutdown hard-kill — the OS closes the job
// handle together with the process and terminates any jfrog.exe
// still running: no orphan keeps uploading against a dead service.
// The graceful layer is the manager context (Manager.Close cancels
// it and exec.CommandContext kills the child); the job object only
// covers the deaths no code gets to handle.
//
// Best effort by design: any failure (the process already sits in a
// job that refuses the assignment, a restricted token, …) leaves
// the context layer as the only protection and changes nothing —
// it is returned so the caller can surface the degradation in the
// audit log (M5 recheck), but it must never stop a task
// from starting.
func ensureKillOnCloseJob() error {
	killOnCloseJobOnce.Do(func() {
		job, err := windows.CreateJobObject(nil, nil)
		if err != nil {
			killOnCloseJobErr = fmt.Errorf("CreateJobObject: %w", err)
			return
		}
		info := windows.JOBOBJECT_EXTENDED_LIMIT_INFORMATION{
			BasicLimitInformation: windows.JOBOBJECT_BASIC_LIMIT_INFORMATION{
				LimitFlags: windows.JOB_OBJECT_LIMIT_KILL_ON_JOB_CLOSE,
			},
		}
		if _, err := windows.SetInformationJobObject(job,
			windows.JobObjectExtendedLimitInformation,
			uintptr(unsafe.Pointer(&info)), uint32(unsafe.Sizeof(info))); err != nil {
			windows.CloseHandle(job)
			killOnCloseJobErr = fmt.Errorf("SetInformationJobObject: %w", err)
			return
		}
		if err := windows.AssignProcessToJobObject(job, windows.CurrentProcess()); err != nil {
			windows.CloseHandle(job)
			killOnCloseJobErr = fmt.Errorf("AssignProcessToJobObject: %w", err)
			return
		}
		// The job handle is deliberately never closed: it must outlive
		// every child process. The OS closes it when this process
		// exits, which is exactly the trigger we want. A Windows handle
		// is a plain integer, so dropping the Go variable does not
		// close it.
	})
	return killOnCloseJobErr
}

// configureCmdProcessGroup wires Windows child process-tree termination
// on context cancellation: when StopTask cancels
// an in-flight jfrog CLI upload, taskkill /F /T /PID terminates both
// jfrog.exe and any descendant processes within seconds, with proc.Kill
// as belt-and-braces fallback.
func configureCmdProcessGroup(cmd *exec.Cmd) {
	cmd.Cancel = func() error {
		if cmd.Process == nil {
			return nil
		}
		return terminateProcessTreeWindows(cmd.Process.Pid, cmd.Process)
	}
	cmd.WaitDelay = 500 * time.Millisecond
}

func terminateProcessTreeWindows(pid int, proc *os.Process) error {
	if pid > 0 {
		ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
		defer cancel()
		tk := exec.CommandContext(ctx, "taskkill", "/F", "/T", "/PID", strconv.Itoa(pid))
		tk.SysProcAttr = &syscall.SysProcAttr{HideWindow: true}
		_ = tk.Run()
	}
	if proc != nil {
		_ = proc.Kill()
	}
	return nil
}

const winStillActive = 259

func isProcessAlive(pid int) bool {
	if pid <= 0 {
		return false
	}
	h, err := windows.OpenProcess(windows.PROCESS_QUERY_LIMITED_INFORMATION, false, uint32(pid))
	if err != nil {
		return false
	}
	defer windows.CloseHandle(h)
	var code uint32
	if err := windows.GetExitCodeProcess(h, &code); err != nil {
		return false
	}
	return code == winStillActive
}
