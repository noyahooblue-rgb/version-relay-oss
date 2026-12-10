package web

// Atlas acceptance tests for rc5 batch 10 criteria 1, 2 and 10
// (banner + audit + fallback to CLI).

import (
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"version-relay/internal/config"
)

// b10Server builds a Server with the given transport config and an
// optional jfrog-cli.conf body ("" = absent), over fresh dirs that
// the caller may reuse across restarts via b10ServerOn.
func b10ServerOn(t *testing.T, root, dataDir, transport, conf string) *Server {
	t.Helper()
	if conf != "" {
		home := filepath.Join(dataDir, "jfrog-cli-home")
		if err := os.MkdirAll(home, 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(home, "jfrog-cli.conf"), []byte(conf), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	extra := ""
	if transport != "" {
		extra = "jfrog:\n  server_id: DEMO\n  transport_experimental: " + transport + "\n"
	}
	cfgYAML := fmt.Sprintf("server:\n  listen: \":0\"\nstorage:\n  root: %q\n  data_dir: %q\n%s", root, dataDir, extra)
	cfgPath := filepath.Join(t.TempDir(), "version-relay.yaml")
	if err := os.WriteFile(cfgPath, []byte(cfgYAML), 0o644); err != nil {
		t.Fatal(err)
	}
	cfg, err := config.Load(cfgPath, true)
	if err != nil {
		t.Fatal(err)
	}
	srv, err := New(cfg, "test")
	if err != nil {
		t.Fatalf("server must start: %v", err)
	}
	return srv
}

func b10Dirs(t *testing.T) (string, string) {
	t.Helper()
	root := t.TempDir()
	dataDir := t.TempDir()
	if err := os.MkdirAll(filepath.Join(root, "DEMO-演示项目"), 0o755); err != nil {
		t.Fatal(err)
	}
	return root, dataDir
}

func b10AuditCount(t *testing.T, srv *Server) int {
	t.Helper()
	logs, _ := filepath.Glob(filepath.Join(srv.auditDir, "audit-*.log"))
	n := 0
	for _, p := range logs {
		data, err := os.ReadFile(p)
		if err != nil {
			t.Fatal(err)
		}
		n += strings.Count(string(data), "JFrog 实验传输开关")
	}
	return n
}

const b10GoodConf = `{"artifactory":[{"serverId":"DEMO","url":"http://192.0.2.1:18081/artifactory/","user":"DEMO-USER-A","password":"demo-pass","isDefault":true}]}`

// Criterion 1: default off — no banner, no audit entry.
func TestB10DefaultOffNoBannerNoAudit(t *testing.T) {
	root, dataDir := b10Dirs(t)
	srv := b10ServerOn(t, root, dataDir, "", "")
	defer srv.Close()
	if srv.pathB.Load() {
		t.Fatal("pathB on by default")
	}
	rec := get(t, srv, "/browse/")
	if rec.Code != http.StatusOK {
		t.Fatalf("browse = %d", rec.Code)
	}
	if strings.Contains(rec.Body.String(), "exp-transport-banner") {
		t.Fatal("banner shown while transport is off")
	}
	if n := b10AuditCount(t, srv); n != 0 {
		t.Fatalf("audit entries for switch = %d, want 0", n)
	}
}

// Criterion 2: http requested but conf missing/encrypted/no server
// → starts, falls back to CLI, one audit entry, no banner. A repeat
// restart with the same state must not audit again (criterion 10).
func TestB10FallbackToCLI(t *testing.T) {
	cases := map[string]string{
		"missing":   "",
		"encrypted": `{"enc":true,"artifactory":[{"serverId":"DEMO","url":"http://192.0.2.1:18081/artifactory/","isDefault":true}]}`,
		"no-server": `{"artifactory":[{"serverId":"OTHER","url":"http://192.0.2.1:18081/artifactory/"}]}`,
	}
	for name, conf := range cases {
		t.Run(name, func(t *testing.T) {
			root, dataDir := b10Dirs(t)
			srv := b10ServerOn(t, root, dataDir, "http", conf)
			if srv.pathB.Load() || srv.jfrog.HTTP != nil {
				t.Fatal("experimental transport must stay off on fallback")
			}
			rec := get(t, srv, "/browse/")
			if strings.Contains(rec.Body.String(), "exp-transport-banner") {
				t.Fatal("banner shown on fallback")
			}
			if n := b10AuditCount(t, srv); n != 1 {
				t.Fatalf("audit entries = %d, want exactly 1", n)
			}
			srv.Close()
			// Repeat restart, same state: no second audit entry.
			srv2 := b10ServerOn(t, root, dataDir, "http", conf)
			defer srv2.Close()
			if n := b10AuditCount(t, srv2); n != 1 {
				t.Fatalf("audit entries after repeat restart = %d, want 1", n)
			}
		})
	}
}

// Criterion 10: banner on every top-bar page while on; the switch
// is audited once, repeat restarts do not re-audit.
func TestB10BannerAllTopBarPagesAuditOnce(t *testing.T) {
	root, dataDir := b10Dirs(t)
	srv := b10ServerOn(t, root, dataDir, "http", b10GoodConf)
	if !srv.pathB.Load() || srv.jfrog.HTTP == nil {
		t.Fatal("experimental transport not on with good conf")
	}
	// Every template that renders the top bar must carry the banner.
	for _, page := range []string{"/browse/", "/login"} {
		rec := get(t, srv, page)
		body := rec.Body.String()
		if strings.Contains(body, `class="topbar`) && !strings.Contains(body, "exp-transport-banner") {
			t.Fatalf("%s has topbar but no banner", page)
		}
	}
	// Template-level: the banner lives in the shared topbar partial,
	// so every top-bar page inherits it.
	partials, err := os.ReadFile(filepath.Join("..", "..", "web", "templates", "partials.html"))
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(partials), "exp-transport-banner") {
		t.Fatal("banner not in shared partials")
	}
	templates, _ := filepath.Glob(filepath.Join("..", "..", "web", "templates", "*.html"))
	topbarPages := 0
	for _, p := range templates {
		data, err := os.ReadFile(p)
		if err != nil {
			t.Fatal(err)
		}
		if strings.Contains(string(data), `{{template "topbar"`) {
			topbarPages++
		}
	}
	if topbarPages < 5 {
		t.Fatalf("only %d topbar pages found, fixture drift?", topbarPages)
	}
	if n := b10AuditCount(t, srv); n != 1 {
		t.Fatalf("audit entries = %d, want 1", n)
	}
	srv.Close()
	srv2 := b10ServerOn(t, root, dataDir, "http", b10GoodConf)
	defer srv2.Close()
	if !srv2.pathB.Load() {
		t.Fatal("transport off after restart with same config")
	}
	if n := b10AuditCount(t, srv2); n != 1 {
		t.Fatalf("audit entries after repeat restart = %d, want 1", n)
	}
}

// Criterion 10, Claude #460 expectations 2 and 3: a cured fallback
// audits http->cli -> http once; removing the config audits
// http -> cli once; repeat restarts in either state add nothing.
func TestB10AuditStateTransitions(t *testing.T) {
	root, dataDir := b10Dirs(t)
	// Fallback (conf missing): one audit.
	srv := b10ServerOn(t, root, dataDir, "http", "")
	if n := b10AuditCount(t, srv); n != 1 {
		t.Fatalf("fallback audit = %d, want 1", n)
	}
	srv.Close()
	// Cured (good conf): one more audit, transport on.
	srv = b10ServerOn(t, root, dataDir, "http", b10GoodConf)
	if !srv.pathB.Load() {
		t.Fatal("transport not on after conf cured")
	}
	if n := b10AuditCount(t, srv); n != 2 {
		t.Fatalf("cured audit total = %d, want 2", n)
	}
	srv.Close()
	// Repeat restart cured: no new audit.
	srv = b10ServerOn(t, root, dataDir, "http", b10GoodConf)
	if n := b10AuditCount(t, srv); n != 2 {
		t.Fatalf("repeat cured audit total = %d, want 2", n)
	}
	srv.Close()
	// Config removed: one more audit, transport off, no banner.
	srv = b10ServerOn(t, root, dataDir, "", "")
	if srv.pathB.Load() {
		t.Fatal("transport still on after config removed")
	}
	if n := b10AuditCount(t, srv); n != 3 {
		t.Fatalf("config-removed audit total = %d, want 3", n)
	}
	srv.Close()
	// Repeat restart off: no new audit.
	srv = b10ServerOn(t, root, dataDir, "", "")
	defer srv.Close()
	if n := b10AuditCount(t, srv); n != 3 {
		t.Fatalf("repeat off audit total = %d, want 3", n)
	}
}
