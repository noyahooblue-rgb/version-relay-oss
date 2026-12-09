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

// S6 登记项：upload.ip_whitelist 残留 IPv6 条目（单 IP 与网段）
// 启动时打警告并忽略，IPv4 条目与 IPv4 映射地址照常生效。
func TestIPWhitelistIPv6WarnsAndIgnored(t *testing.T) {
	path := writeConfig(t, "upload:\n  ip_whitelist:\n    - \"192.0.2.0/24\"\n    - \"2001:db8::1\"\n    - \"fd00::/8\"\n    - \"::ffff:192.0.2.5\"\n")
	var cfg *Config
	var err error
	out := captureStdout(t, func() {
		cfg, err = Load(path, true)
	})
	if err != nil {
		t.Fatalf("Load with IPv6 whitelist entries must not fail: %v", err)
	}
	if len(cfg.Upload.WhitelistNets) != 2 {
		t.Fatalf("WhitelistNets = %d entries, want 2 (IPv4 /24 + mapped /32)", len(cfg.Upload.WhitelistNets))
	}
	for _, want := range []string{"2001:db8::1", "fd00::/8"} {
		if !strings.Contains(out, want) || !strings.Contains(out, "已忽略") {
			t.Fatalf("expected startup warning naming %s, got %q", want, out)
		}
	}
	if strings.Contains(out, "192.0.2.0/24") {
		t.Fatalf("IPv4 entry must not be warned about: %q", out)
	}
}

// 无 IPv6 条目时不打印该警告。
func TestIPWhitelistNoIPv6NoWarning(t *testing.T) {
	path := writeConfig(t, "upload:\n  ip_whitelist:\n    - \"192.0.2.0/24\"\n")
	var err error
	out := captureStdout(t, func() {
		_, err = Load(path, true)
	})
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	if strings.Contains(out, "IPv6") {
		t.Fatalf("unexpected IPv6 warning: %q", out)
	}
}
