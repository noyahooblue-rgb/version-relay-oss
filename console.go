package main

// codePageUTF8 is CP_UTF8 (65001).
const codePageUTF8 = 65001

// consoleCodePager abstracts the console code-page calls so the
// save/switch/restore logic in switchConsoleToUTF8 is testable
// without a real console. The Windows implementation is in
// console_windows.go; unix needs none of this.
type consoleCodePager interface {
	getInput() uint32
	getOutput() uint32
	setInput(cp uint32) bool
	setOutput(cp uint32) bool
}

// switchConsoleToUTF8 points both console code pages at UTF-8 and
// returns the function that restores the pages found on entry
// (M5 recheck tail). The restore matters because the code
// pages belong to the HOST console window, not to this process:
// SetConsoleCP/SetConsoleOutputCP are not undone at process exit,
// so without it every CLI run would leave the operator's cmd.exe
// window in UTF-8 and garble the GBK-era tools they run next in
// the same window.
//
// Best effort throughout: a direction whose current page cannot
// be read (0 — no console attached: service mode, redirected
// pipes) is neither switched nor restored; failures of the set
// calls themselves are ignored, exactly as before. Restoring is
// likewise silent — it must never change the exit code.
func switchConsoleToUTF8(c consoleCodePager) (restore func()) {
	origIn, origOut := c.getInput(), c.getOutput()
	if origOut != 0 {
		c.setOutput(codePageUTF8)
	}
	if origIn != 0 {
		c.setInput(codePageUTF8)
	}
	return func() {
		if origOut != 0 {
			c.setOutput(origOut)
		}
		if origIn != 0 {
			c.setInput(origIn)
		}
	}
}
