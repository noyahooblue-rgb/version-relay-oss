package main

import (
	"bufio"
	"bytes"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// --- readSealedConsent (disposition D30, input side) -----------------

func TestReadSealedConsentUTF8(t *testing.T) {
	r := bufio.NewReader(strings.NewReader("包括封版\n"))
	if !readSealedConsent(r) {
		t.Fatal("the exact UTF-8 phrase must include sealed versions")
	}
}

func TestReadSealedConsentOtherInput(t *testing.T) {
	for _, in := range []string{"\n", "yes\n", "包括\n", "不包括封版\n"} {
		r := bufio.NewReader(strings.NewReader(in))
		if readSealedConsent(r) {
			t.Fatalf("input %q must NOT include sealed versions", in)
		}
	}
}

// TestReadSealedConsentGBKBytesNeverMatch documents the pre-D30
// failure mode (the negative control): the same keystrokes
// 「包括封版」 typed into a CP936 console arrive as GBK bytes
// (包=B0FC 括=C0A8 封=B7E2 版=B0E6), which can never equal the
// UTF-8 literal — sealed versions were silently un-includable from
// a real console until initConsoleCodePage switched the input code
// page to 65001.
func TestReadSealedConsentGBKBytesNeverMatch(t *testing.T) {
	gbk := []byte{0xB0, 0xFC, 0xC0, 0xA8, 0xB7, 0xE2, 0xB0, 0xE6, '\n'}
	r := bufio.NewReader(bytes.NewReader(gbk))
	if readSealedConsent(r) {
		t.Fatal("GBK-encoded keystrokes must not match the UTF-8 phrase")
	}
}

// --- cleanup same-volume gate (disposition D26) ----------------------

func writeCleanupConfig(t *testing.T) string {
	t.Helper()
	dir := t.TempDir()
	root := filepath.Join(dir, "storage")
	if err := os.MkdirAll(root, 0o755); err != nil {
		t.Fatal(err)
	}
	cfgPath := filepath.Join(dir, "version-relay.yaml")
	yaml := "storage:\n  root: " + root + "\n"
	if err := os.WriteFile(cfgPath, []byte(yaml), 0o644); err != nil {
		t.Fatal(err)
	}
	return cfgPath
}

func TestS1416CleanupRefusesCrossVolumeTrash(t *testing.T) {
	cfgPath := writeCleanupConfig(t)
	old := sameVolumeFn
	sameVolumeFn = func(string, string) bool { return false }
	t.Cleanup(func() { sameVolumeFn = old })
	if code := cmdCleanup([]string{"-config", cfgPath}); code != 1 {
		t.Fatalf("cross-volume cleanup exit = %d, want 1 (refused before scanning)", code)
	}
}

func TestCleanupSameVolumeProceeds(t *testing.T) {
	cfgPath := writeCleanupConfig(t)
	old := sameVolumeFn
	sameVolumeFn = func(string, string) bool { return true }
	t.Cleanup(func() { sameVolumeFn = old })
	// Empty storage root: the run proceeds and finds nothing.
	if code := cmdCleanup([]string{"-config", cfgPath}); code != 0 {
		t.Fatalf("same-volume cleanup exit = %d, want 0", code)
	}
}
