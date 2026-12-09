package main

import "testing"

// fakeConsole is an in-memory consoleCodePager recording every
// switch, so the save/switch/restore state machine can be tested
// on any platform (the real kernel32 calls only exist on Windows).
type fakeConsole struct {
	in, out   uint32
	setInLog  []uint32
	setOutLog []uint32
}

func (f *fakeConsole) getInput() uint32  { return f.in }
func (f *fakeConsole) getOutput() uint32 { return f.out }

func (f *fakeConsole) setInput(cp uint32) bool {
	f.setInLog = append(f.setInLog, cp)
	f.in = cp
	return true
}

func (f *fakeConsole) setOutput(cp uint32) bool {
	f.setOutLog = append(f.setOutLog, cp)
	f.out = cp
	return true
}

// TestSwitchConsoleToUTF8RestoresOriginalPages is the D30 recheck
// tail: entering on a CP936 console switches both directions to
// UTF-8, and the restore puts 936 back on BOTH — the operator's
// next GBK tool in the same window must see its original pages.
func TestSwitchConsoleToUTF8RestoresOriginalPages(t *testing.T) {
	f := &fakeConsole{in: 936, out: 936}
	restore := switchConsoleToUTF8(f)
	if f.in != codePageUTF8 || f.out != codePageUTF8 {
		t.Fatalf("after switch: in=%d out=%d, want both %d", f.in, f.out, codePageUTF8)
	}
	restore()
	if f.in != 936 || f.out != 936 {
		t.Fatalf("after restore: in=%d out=%d, want both 936", f.in, f.out)
	}
	if len(f.setInLog) != 2 || f.setInLog[0] != codePageUTF8 || f.setInLog[1] != 936 {
		t.Fatalf("input switch log = %v, want [65001 936]", f.setInLog)
	}
	if len(f.setOutLog) != 2 || f.setOutLog[0] != codePageUTF8 || f.setOutLog[1] != 936 {
		t.Fatalf("output switch log = %v, want [65001 936]", f.setOutLog)
	}
}

// TestSwitchConsoleToUTF8NoConsoleTouchesNothing: with no console
// attached both reads return 0 (service mode, redirected pipes) —
// nothing may be switched, and the restore must stay a no-op so a
// later real console in the same window is never handed page 0.
func TestSwitchConsoleToUTF8NoConsoleTouchesNothing(t *testing.T) {
	f := &fakeConsole{}
	restore := switchConsoleToUTF8(f)
	restore()
	if len(f.setInLog) != 0 || len(f.setOutLog) != 0 {
		t.Fatalf("no-console run made set calls: in=%v out=%v", f.setInLog, f.setOutLog)
	}
}

// TestSwitchConsoleToUTF8KeepsDirectionsIndependent: the two
// directions are saved and restored independently — an unreadable
// input page must not stop the output direction from switching
// and being restored.
func TestSwitchConsoleToUTF8KeepsDirectionsIndependent(t *testing.T) {
	f := &fakeConsole{in: 0, out: 437}
	restore := switchConsoleToUTF8(f)
	if f.out != codePageUTF8 {
		t.Fatalf("output = %d, want %d", f.out, codePageUTF8)
	}
	restore()
	if f.out != 437 {
		t.Fatalf("output after restore = %d, want 437", f.out)
	}
	if len(f.setInLog) != 0 {
		t.Fatalf("input direction was touched: %v", f.setInLog)
	}
}
