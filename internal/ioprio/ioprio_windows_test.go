//go:build windows

package ioprio

import (
	"runtime"
	"testing"
)

// rc5 §15: background work runs in THREAD_MODE_BACKGROUND; the thread
// leaves it afterwards, and a nested call does not end the outer one.
func TestRC5B8WindowsBackgroundMode(t *testing.T) {
	runtime.LockOSThread()
	defer runtime.UnlockOSThread()
	if inBackground() {
		t.Fatal("test thread already in background mode")
	}
	var inside, nested, afterNested bool
	Background("test", func() {
		inside = inBackground()
		Background("test", func() { nested = inBackground() })
		afterNested = inBackground()
	})
	if !inside || !nested || !afterNested {
		t.Fatalf("background mode inside=%v nested=%v after nested=%v, want all true", inside, nested, afterNested)
	}
	if inBackground() {
		t.Fatal("thread still in background mode after Background returned")
	}
}
