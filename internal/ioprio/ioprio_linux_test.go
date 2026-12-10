//go:build linux

package ioprio

import (
	"runtime"
	"testing"
)

// rc5 §15: background work runs in the idle I/O class; the thread gets
// its previous class back afterwards.
func TestRC5B8LinuxIdleClass(t *testing.T) {
	runtime.LockOSThread()
	defer runtime.UnlockOSThread()
	before := currentClass()
	inside := -1
	Background("test", func() { inside = currentClass() })
	if inside != ioprioClassIdle {
		t.Fatalf("I/O class inside Background = %d, want idle (%d)", inside, ioprioClassIdle)
	}
	if after := currentClass(); after != before {
		t.Fatalf("I/O class after Background = %d, want %d back", after, before)
	}
}
