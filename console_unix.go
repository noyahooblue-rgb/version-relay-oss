//go:build !windows

package main

// initConsoleCodePage: unix terminals are UTF-8 by default; there
// is no console code page to switch or restore (see
// console_windows.go for the Windows half of disposition D30).
// The returned no-op restore keeps main's defer unconditional.
func initConsoleCodePage() func() { return func() {} }
