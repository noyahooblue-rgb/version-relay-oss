//go:build windows

package ioprio

import (
	"golang.org/x/sys/windows"
)

const (
	threadModeBackgroundBegin = 0x00010000
	threadModeBackgroundEnd   = 0x00020000
	// ERROR_THREAD_MODE_ALREADY_BACKGROUND
	errAlreadyBackground = windows.Errno(400)
)

var procSetThreadPriority = windows.NewLazySystemDLL("kernel32.dll").NewProc("SetThreadPriority")

func setThreadPriority(mode uintptr) error {
	h, _ := windows.GetCurrentThread() // pseudo handle, never fails
	r, _, err := procSetThreadPriority.Call(uintptr(h), mode)
	if r == 0 {
		return err
	}
	return nil
}

// lower enters background mode on the locked thread. A thread that is
// already in background mode (nested call) is left to the outer call.
func lower() (func(), bool) {
	if err := procSetThreadPriority.Find(); err != nil {
		return nil, false
	}
	if err := setThreadPriority(threadModeBackgroundBegin); err != nil {
		return nil, false
	}
	return func() { _ = setThreadPriority(threadModeBackgroundEnd) }, true
}

// inBackground reports whether the calling thread is in background
// mode: entering it again fails with "already background" (tests).
func inBackground() bool {
	err := setThreadPriority(threadModeBackgroundBegin)
	if err == nil {
		_ = setThreadPriority(threadModeBackgroundEnd)
		return false
	}
	return err == errAlreadyBackground
}
