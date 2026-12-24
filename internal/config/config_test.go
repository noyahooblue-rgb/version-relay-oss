package config

import (
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// writeConfig writes a minimal valid config (storage.root = a temp
// dir) plus the given extra YAML, and returns its path.
func writeConfig(t *testing.T, extra string) string {
	t.Helper()
	root := t.TempDir()
	dataDir := t.TempDir()
	body := "storage:\n  root: " + root + "\n  data_dir: " + dataDir + "\n" + extra
	path := filepath.Join(t.TempDir(), "version-relay.yaml")
	if err := os.WriteFile(path, []byte(body), 0o644); err != nil {
		t.Fatal(err)
	}
	return path
}

func captureStdout(t *testing.T, fn func()) string {
	t.Helper()
	old := os.Stdout
	r, w, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	os.Stdout = w
	defer func() { os.Stdout = old }()
	fn()
	w.Close()
	out, _ := io.ReadAll(r)
	return string(out)
}

// plan-0.8.0 §15 supersedes the 0.7.0 default: download.max_streams
// 默认值 48（30 人并发场景留余量）。
func TestS151DefaultMaxStreams48(t *testing.T) {
	cfg, err := Load(writeConfig(t, ""), true)
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	if cfg.Download.MaxStreams != 48 {
		t.Fatalf("default max_streams = %d, want 48", cfg.Download.MaxStreams)
	}
	if cfg.Download.WriteDeadlineSeconds != 120 {
		t.Fatalf("default write_deadline_seconds = %d, want 120", cfg.Download.WriteDeadlineSeconds)
	}
	if cfg.Space.SafetyMarginGB != 1 || cfg.Space.ReserveIdleMinutes != 10 {
		t.Fatalf("space defaults = %v/%d, want 1/10", cfg.Space.SafetyMarginGB, cfg.Space.ReserveIdleMinutes)
	}
}

// 0.7.0 阶段 3：旧配置残留 log.retention_days → 不报错、打印废弃警告。
func TestDeprecatedRetentionDaysWarnsAndLoads(t *testing.T) {
	path := writeConfig(t, "log:\n  retention_days: 90\n")
	var cfg *Config
	var err error
	out := captureStdout(t, func() {
		cfg, err = Load(path, true)
	})
	if err != nil {
		t.Fatalf("Load with leftover log.retention_days must not fail: %v", err)
	}
	if cfg == nil {
		t.Fatal("cfg is nil")
	}
	if !strings.Contains(out, "log.retention_days 已废弃") {
		t.Fatalf("expected deprecation warning on stdout, got %q", out)
	}
}

// 无残留键时不打印废弃警告。
func TestNoWarningWithoutDeprecatedKey(t *testing.T) {
	path := writeConfig(t, "")
	var err error
	out := captureStdout(t, func() {
		_, err = Load(path, true)
	})
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	if strings.Contains(out, "已废弃") {
		t.Fatalf("unexpected deprecation warning: %q", out)
	}
}

// Redesign v2 (12-19): upload.ip_whitelist is retired. Any value —
// IPv4, IPv6 or even malformed — still loads; a non-empty list prints
// one deprecation notice, an empty one prints nothing.
func TestIPWhitelistRetiredStillLoadsWithNotice(t *testing.T) {
	path := writeConfig(t, "upload:\n  ip_whitelist:\n    - \"192.0.2.0/24\"\n    - \"2001:db8::1\"\n    - \"not-an-ip\"\n")
	var err error
	out := captureStdout(t, func() {
		_, err = Load(path, true)
	})
	if err != nil {
		t.Fatalf("Load with retired ip_whitelist must not fail: %v", err)
	}
	if !strings.Contains(out, "ip_whitelist 已废弃") {
		t.Fatalf("expected one deprecation notice, got %q", out)
	}
}

func TestIPWhitelistEmptyNoNotice(t *testing.T) {
	path := writeConfig(t, "upload:\n  ip_whitelist: []\n")
	var err error
	out := captureStdout(t, func() {
		_, err = Load(path, true)
	})
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	if strings.Contains(out, "已废弃") {
		t.Fatalf("unexpected deprecation notice: %q", out)
	}
}

// A wrong preview setting falls back to its default and never keeps the
// service from starting.
func TestPkgViewSettings(t *testing.T) {
	for name, tc := range map[string]struct {
		extra           string
		mb, wait, limit int
	}{
		"不填":   {"", 384, 15, 60},
		"在范围内": {"pkgview:\n  max_nested_mb: 512\n  queue_wait_seconds: 30\n  process_timeout_seconds: 120\n", 512, 30, 120},
		"超出范围": {"pkgview:\n  max_nested_mb: 9000\n  queue_wait_seconds: -1\n  process_timeout_seconds: 5\n", 384, 15, 60},
	} {
		cfg, err := Load(writeConfig(t, tc.extra), true)
		if err != nil {
			t.Fatalf("%s: %v", name, err)
		}
		if g := cfg.PkgView; g.MaxNestedMB != tc.mb || g.QueueWaitSeconds != tc.wait || g.ProcessTimeoutSeconds != tc.limit {
			t.Errorf("%s: %+v", name, g)
		}
	}
}
