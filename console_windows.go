//go:build windows

package main

import (
	"syscall"
)

var (
	kernel32               = syscall.NewLazyDLL("kernel32.dll")
	procSetConsoleCP       = kernel32.NewProc("SetConsoleCP")
	procSetConsoleOutputCP = kernel32.NewProc("SetConsoleOutputCP")
	procGetConsoleCP       = kernel32.NewProc("GetConsoleCP")
	procGetConsoleOutputCP = kernel32.NewProc("GetConsoleOutputCP")
)

// winConsole is the real consoleCodePager, backed by kernel32.
type winConsole struct{}

func (winConsole) getInput() uint32 {
	r, _, _ := procGetConsoleCP.Call()
	return uint32(r)
}

func (winConsole) getOutput() uint32 {
	r, _, _ := procGetConsoleOutputCP.Call()
	return uint32(r)
}

func (winConsole) setInput(cp uint32) bool {
	r, _, _ := procSetConsoleCP.Call(uintptr(cp))
	return r != 0
}

func (winConsole) setOutput(cp uint32) bool {
	r, _, _ := procSetConsoleOutputCP.Call(uintptr(cp))
	return r != 0
}

// initConsoleCodePage switches the console to UTF-8 in BOTH
// directions (M5 review, disposition D30) and returns the
// restore function main defers for process exit:
//
//   - Output: the CLI's messages are UTF-8 Chinese; on a default
//     CP936 console they print as mojibake.
//   - Input (the functionally broken half): interactive answers are
//     decoded by the console from the console input code page. The
//     cleanup sealed-version confirmation compares the typed line
//     against the UTF-8 literal 「包括封版」 — under CP936 the
//     keystrokes arrive as GBK bytes and can NEVER match, so sealed
//     versions were silently un-includable from a real console
//     (piped stdin in CI is UTF-8, which is why it never showed).
//   - Restore (M5 recheck): the switch mutates the host
//     console window's global state and Windows does not undo it
//     when the process exits; the returned function puts the
//     original pages back so later tools in the same window are
//     not polluted. See switchConsoleToUTF8 in console.go.
func initConsoleCodePage() func() {
	return switchConsoleToUTF8(winConsole{})
}
