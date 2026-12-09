package main

import (
	"errors"
	"strings"
	"testing"
)

// --- existingAccountGate (disposition D1) ---------------------------
// install-service with an already-existing service account must
// verify the operator's password against that account before
// registering: sc.exe does not check it, and a mismatch would
// otherwise surface only as a 1069 at service start.

func TestExistingAccountGateMatch(t *testing.T) {
	block, warning := existingAccountGate(`.\VersionRelaySvc`, func() (bool, error) {
		return true, nil
	})
	if block != "" || warning != "" {
		t.Fatalf("match: block=%q warning=%q, want both empty", block, warning)
	}
}

func TestExistingAccountGateMismatchBlocks(t *testing.T) {
	block, warning := existingAccountGate(`.\VersionRelaySvc`, func() (bool, error) {
		return false, nil
	})
	if block == "" {
		t.Fatal("mismatch must block the install")
	}
	if warning != "" {
		t.Fatalf("mismatch: warning=%q, want empty", warning)
	}
	// The message must name the account, the consequence (1069),
	// and the way out — an operator at a console needs all three.
	for _, want := range []string{"VersionRelaySvc", "1069", "原密码"} {
		if !strings.Contains(block, want) {
			t.Errorf("block message %q does not mention %q", block, want)
		}
	}
}

func TestExistingAccountGateUnverifiableWarnsAndProceeds(t *testing.T) {
	block, warning := existingAccountGate(`.\VersionRelaySvc`, func() (bool, error) {
		return false, errors.New("该账户未被授予任何可用的登录类型")
	})
	if block != "" {
		t.Fatalf("unverifiable must not block, got block=%q", block)
	}
	if warning == "" || !strings.Contains(warning, "1069") {
		t.Fatalf("unverifiable must warn and name the 1069 backstop, got %q", warning)
	}
}
