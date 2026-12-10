//go:build linux

package ioprio

import "golang.org/x/sys/unix"

const (
	ioprioWhoProcess = 1 // with who=0: the calling thread
	ioprioClassShift = 13
	ioprioClassIdle  = 3
)

func ioprioGet() (int, error) {
	r, _, errno := unix.Syscall(unix.SYS_IOPRIO_GET, ioprioWhoProcess, 0, 0)
	if errno != 0 {
		return 0, errno
	}
	return int(r), nil
}

func ioprioSet(v int) error {
	_, _, errno := unix.Syscall(unix.SYS_IOPRIO_SET, ioprioWhoProcess, 0, uintptr(v))
	if errno != 0 {
		return errno
	}
	return nil
}

// lower moves the locked thread to the idle I/O class and returns the
// function that puts the previous value back.
func lower() (func(), bool) {
	prev, err := ioprioGet()
	if err != nil {
		return nil, false
	}
	if err := ioprioSet(ioprioClassIdle << ioprioClassShift); err != nil {
		return nil, false
	}
	return func() { _ = ioprioSet(prev) }, true
}

// currentClass is the I/O class of the calling thread (tests).
func currentClass() int {
	v, err := ioprioGet()
	if err != nil {
		return -1
	}
	return v >> ioprioClassShift
}
