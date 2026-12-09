package web

import (
	"net"
	"testing"

	"version-relay/internal/config"
	"version-relay/internal/users"
)

// gateCfg builds a Config whose parsed config-file whitelist is nets
// (the same shape validate produces from upload.ip_whitelist).
func gateCfg(t *testing.T, entries ...string) *config.Config {
	t.Helper()
	cfg := &config.Config{}
	for _, e := range entries {
		if ip := net.ParseIP(e); ip != nil {
			cfg.Upload.WhitelistNets = append(cfg.Upload.WhitelistNets,
				&net.IPNet{IP: ip, Mask: net.CIDRMask(32, 32)})
			continue
		}
		_, n, err := net.ParseCIDR(e)
		if err != nil {
			t.Fatalf("bad test entry %q: %v", e, err)
		}
		cfg.Upload.WhitelistNets = append(cfg.Upload.WhitelistNets, n)
	}
	return cfg
}

// Union: config-file entries ∪ page bindings; anything else refused.
func TestEffectiveIPAllowedUnion(t *testing.T) {
	cfg := gateCfg(t, "198.18.0.1", "198.18.0.128/25")
	accts := []*users.User{
		{Name: "admin1", AllowedIPs: []users.IPBinding{{Value: "198.18.0.11"}}},
		{Name: "mgr1", AllowedIPs: []users.IPBinding{{Value: "198.18.0.32/28"}}},
		{Name: "off", Disabled: true, AllowedIPs: []users.IPBinding{{Value: "198.18.0.99"}}},
	}
	list := func() []*users.User { return accts }
	cases := []struct {
		ip   string
		want bool
		why  string
	}{
		{"198.18.0.1", true, "config single IP"},
		{"198.18.0.200", true, "config range"},
		{"198.18.0.11", true, "page single binding (not in config)"},
		{"198.18.0.40", true, "page range binding (not in config)"},
		{"198.18.0.99", false, "disabled account's binding"},
		{"198.18.0.50", false, "in neither source"},
	}
	for _, c := range cases {
		if got := effectiveIPAllowed(cfg, list, c.ip); got != c.want {
			t.Errorf("%s: effectiveIPAllowed(%q) = %v, want %v", c.why, c.ip, got, c.want)
		}
	}
}

// Hot update (acceptance A/B/C): page edits apply on the next check
// with no reload; config-file entries survive any page edit.
func TestEffectiveIPAllowedHotUpdate(t *testing.T) {
	cfg := gateCfg(t, "198.18.0.1")
	admin := &users.User{Name: "admin1", AllowedIPs: []users.IPBinding{{Value: "198.18.0.1"}}}
	accts := []*users.User{admin}
	calls := 0
	list := func() []*users.User { calls++; return accts }

	if effectiveIPAllowed(cfg, list, "198.18.0.21") {
		t.Fatal("198.18.0.21 not configured anywhere: must refuse")
	}
	// A: add on the page -> allowed immediately.
	admin.AllowedIPs = append(admin.AllowedIPs, users.IPBinding{Value: "198.18.0.21"})
	if !effectiveIPAllowed(cfg, list, "198.18.0.21") {
		t.Fatal("A: page-added IP must pass without restart")
	}
	// B: delete on the page -> refused immediately.
	admin.AllowedIPs = []users.IPBinding{{Value: "198.18.0.1"}}
	if effectiveIPAllowed(cfg, list, "198.18.0.21") {
		t.Fatal("B: page-deleted IP must be refused immediately")
	}
	// C: removing every page binding never removes a config entry.
	admin.AllowedIPs = nil
	if !effectiveIPAllowed(cfg, list, "198.18.0.1") {
		t.Fatal("C: config-file IP must stay allowed after page edits")
	}
	if calls == 0 {
		t.Fatal("the account list must be re-read on checks")
	}
}

// An empty config-file whitelist keeps meaning "no global restriction"
// (§5.3); per-account binding checks still apply elsewhere.
func TestEffectiveIPAllowedEmptyConfig(t *testing.T) {
	cfg := gateCfg(t)
	accts := []*users.User{{Name: "admin1", AllowedIPs: []users.IPBinding{{Value: "198.18.0.11"}}}}
	if !effectiveIPAllowed(cfg, func() []*users.User { return accts }, "198.18.0.50") {
		t.Fatal("empty config whitelist must not restrict globally")
	}
}
