//go:build windows

package jfrog

import (
	"os"
	"path/filepath"
	"testing"
)

// The real target machine's CLI is jfrog.exe; an ops-provided
// cli_path that omits the extension must still resolve to it —
// CreateProcess refuses an extension-less path outright.
func TestResolvePathExtensionlessConfigured(t *testing.T) {
	dir := t.TempDir()
	exe := filepath.Join(dir, "jfrog.exe")
	if err := os.WriteFile(exe, []byte("fake"), 0o755); err != nil {
		t.Fatal(err)
	}
	got, err := ResolvePath(filepath.Join(dir, "jfrog"))
	if err != nil {
		t.Fatalf("ResolvePath without extension: %v", err)
	}
	if got != exe {
		t.Fatalf("ResolvePath = %q, want %q", got, exe)
	}
	// The explicit .exe form resolves as given.
	got, err = ResolvePath(exe)
	if err != nil || got != exe {
		t.Fatalf("ResolvePath(.exe) = %q, %v", got, err)
	}
}
