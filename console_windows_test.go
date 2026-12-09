//go:build windows

package main

import "testing"

// TestInitConsoleCodePageSafe: the switch and its restore are
// best-effort and must never panic or block, with or without a
// real console attached (the test process usually has none).
func TestInitConsoleCodePageSafe(t *testing.T) {
	restore := initConsoleCodePage()
	restore()
}
