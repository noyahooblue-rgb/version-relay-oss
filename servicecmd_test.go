package main

import (
	"errors"
	"os"
	"path/filepath"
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

// With several installations on one machine, uninstall must not fall back
// to the default name: that service may belong to another product.
func TestServiceToRemoveNeverGuesses(t *testing.T) {
	dir := t.TempDir()
	missing := filepath.Join(dir, "none.yaml")
	if n, err := serviceToRemove(svcOptions{cfgPath: missing}); err == nil {
		t.Fatalf("missing config: chose %q", n)
	}
	if n, err := serviceToRemove(svcOptions{cfgPath: missing, name: "DemoRelay"}); err != nil || n != "DemoRelay" {
		t.Fatalf("-name: %q, %v", n, err)
	}
	cfg := filepath.Join(dir, "c.yaml")
	if err := os.WriteFile(cfg, []byte("storage:\n  root: 'gone'\ninstance:\n  service_name: DemoRelay2\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if n, err := serviceToRemove(svcOptions{cfgPath: cfg}); err != nil || n != "DemoRelay2" {
		t.Fatalf("config with a storage root that is gone: %q, %v", n, err)
	}
}

// A service registered by another installation is never stopped or deleted.
func TestUninstallGate(t *testing.T) {
	a, b := t.TempDir(), t.TempDir()
	exeA, exeB := filepath.Join(a, "version-relay.exe"), filepath.Join(b, "version-relay.exe")
	for _, p := range []string{exeA, exeB} {
		if err := os.WriteFile(p, nil, 0o600); err != nil {
			t.Fatal(err)
		}
	}
	gone := filepath.Join(a, "gone", "version-relay.exe")
	line := func(exe string) string { return `"` + exe + `" serve -config "x y.yaml"` }
	for _, c := range []struct {
		what, cmdline, self string
		named, ok           bool
	}{
		{"own", line(exeA), exeA, false, true},
		{"own, unquoted", exeA + " serve", exeA, false, true},
		{"other installation", line(exeA), exeB, false, false},
		{"other installation, named", line(exeA), exeB, true, false},
		{"program gone", line(gone), exeB, false, false},
		{"program gone, named", line(gone), exeB, true, true},
	} {
		if err := uninstallGate("DemoRelay", c.cmdline, c.self, c.named); (err == nil) != c.ok {
			t.Errorf("%s: %v", c.what, err)
		}
	}
}

func TestServiceBinPath(t *testing.T) {
	got := serviceBinPath(`D:\VersionRelay\version-relay.exe`, `D:\VersionRelay\my conf.yaml`)
	if got != `"D:\VersionRelay\version-relay.exe" serve -config "D:\VersionRelay\my conf.yaml"` {
		t.Fatalf("登记的命令行 = %s", got)
	}
	if registeredExe(got) != `D:\VersionRelay\version-relay.exe` {
		t.Fatalf("读回 = %s", registeredExe(got))
	}
}
