package web

import (
	"bytes"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"version-relay/internal/config"
)

// Redesign v2 batch 2 (12-19): the IP restriction for version
// managers and system administrators is removed. A login from any
// IPv4 source with the right password works, and so do writes, even
// when users.json still carries an old allowed-IP list for another
// machine and the config file still has a (now retired) whitelist.
func TestRedesignNoIPLoginAndWriteFromAnySource(t *testing.T) {
	e := newShareEnvWith(t, func(cfg *config.Config, uPath string) {
		cfg.Upload.IPWhitelist = []string{"198.51.100.0/24"}
		ub, err := os.ReadFile(uPath)
		if err != nil {
			t.Fatal(err)
		}
		// An old binding to a different machine, no transition flag.
		ub = bytes.ReplaceAll(ub, []byte(`"role":`),
			[]byte(`"allowed_ips":[{"value":"198.51.100.7"}],"role":`))
		if err := os.WriteFile(uPath, ub, 0o600); err != nil {
			t.Fatal(err)
		}
	})
	if code, body := e.upload("", "a.txt", "x", false); code != http.StatusOK {
		t.Fatalf("write after login from a non-bound IP = %d %v, want 200", code, body)
	}
	// The retired fields round-trip untouched (rollback safety).
	ub, err := os.ReadFile(e.cfg.Storage.DataDir + "/users.json")
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(ub), "198.51.100.7") {
		t.Fatal("users.json lost the retired allowed_ips entry")
	}
}

// A config file that still sets upload.ip_whitelist keeps loading.
func TestRedesignNoIPRetiredWhitelistKeyStillLoads(t *testing.T) {
	// Forward slashes: a Windows temp path inside a YAML double-quoted
	// string would otherwise read "\U..." as an escape.
	dir := filepath.ToSlash(t.TempDir())
	p := dir + "/version-relay.yaml"
	yaml := "storage:\n  root: \"" + dir + "/root\"\n  data_dir: \"" + dir + "/data\"\nupload:\n  ip_whitelist: [\"198.51.100.0/24\", \"not-an-ip\"]\n"
	if err := os.MkdirAll(dir+"/root", 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(p, []byte(yaml), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := config.Load(p, true); err != nil {
		t.Fatalf("config with retired ip_whitelist failed to load: %v", err)
	}
}
