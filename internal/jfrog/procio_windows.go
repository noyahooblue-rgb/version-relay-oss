//go:build windows

package jfrog

import (
	"syscall"
	"unsafe"
)

var (
	modKernel32              = syscall.NewLazyDLL("kernel32.dll")
	procOpenProcess          = modKernel32.NewProc("OpenProcess")
	procGetProcessIoCounters = modKernel32.NewProc("GetProcessIoCounters")
)

const processQueryLimitedInformation = 0x1000

type winIOCounters struct {
	ReadOperationCount  uint64
	WriteOperationCount uint64
	OtherOperationCount uint64
	ReadTransferCount   uint64
	WriteTransferCount  uint64
	OtherTransferCount  uint64
}

// readProcessWriteBytes returns the cumulative bytes written by pid via
// GetProcessIoCounters (WriteTransferCount) on Windows.
func readProcessWriteBytes(pid int) (int64, bool) {
	c, ok := processIO(pid)
	return int64(c.WriteTransferCount), ok
}

// readProcessReadBytes is the same for bytes read (ReadTransferCount).
func readProcessReadBytes(pid int) (int64, bool) {
	c, ok := processIO(pid)
	return int64(c.ReadTransferCount), ok
}

func processIO(pid int) (counters winIOCounters, ok bool) {
	if pid <= 0 {
		return counters, false
	}
	h, _, _ := procOpenProcess.Call(uintptr(processQueryLimitedInformation), 0, uintptr(uint32(pid)))
	if h == 0 {
		return counters, false
	}
	defer syscall.CloseHandle(syscall.Handle(h))
	r, _, _ := procGetProcessIoCounters.Call(h, uintptr(unsafe.Pointer(&counters)))
	if r == 0 {
		return counters, false
	}
	return counters, true
}
