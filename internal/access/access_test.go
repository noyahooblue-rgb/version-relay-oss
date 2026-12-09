package access

import (
	"path/filepath"
	"testing"
)

func TestDescribeCIDR(t *testing.T) {
	cases := []struct {
		in        string
		wantValid bool
		wantCanon string
		wantStart string
		wantEnd   string
		wantCount uint64
	}{
		{"198.19.9.0/24", true, "198.19.9.0/24", "198.19.9.0", "198.19.9.255", 256},
		{"198.19.10.5", true, "198.19.10.5/32", "198.19.10.5", "198.19.10.5", 1},
		{"198.19.0.0/16", true, "198.19.0.0/16", "198.19.0.0", "198.19.255.255", 65536},
		{"198.18.0.0/15", false, "198.18.0.0/15", "198.18.0.0", "198.19.255.255", 131072},
		{"127.0.0.0/8", false, "127.0.0.0/8", "127.0.0.0", "127.255.255.255", 16777216},
		{"0.0.0.0/0", false, "0.0.0.0/0", "0.0.0.0", "255.255.255.255", 4294967296},
		{"2001:db8::/64", false, "", "", "", 0},
		{"not-a-cidr", false, "", "", "", 0},
		{"", false, "", "", "", 0},
	}
	for _, tc := range cases {
		got := DescribeCIDR(tc.in)
		if got.Valid != tc.wantValid {
			t.Errorf("DescribeCIDR(%q).Valid = %v, want %v (err=%q)", tc.in, got.Valid, tc.wantValid, got.Error)
		}
		if tc.wantCanon != "" && got.Canonical != tc.wantCanon {
			t.Errorf("DescribeCIDR(%q).Canonical = %q, want %q", tc.in, got.Canonical, tc.wantCanon)
		}
		if tc.wantStart != "" && (got.StartIP != tc.wantStart || got.EndIP != tc.wantEnd || got.HostCount != tc.wantCount) {
			t.Errorf("DescribeCIDR(%q) range = %s..%s (%d), want %s..%s (%d)",
				tc.in, got.StartIP, got.EndIP, got.HostCount, tc.wantStart, tc.wantEnd, tc.wantCount)
		}
	}
}

func TestStorePersistenceAndEvaluateRead(t *testing.T) {
	p := filepath.Join(t.TempDir(), "access-policy.json")
	st, err := Open(p)
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	// Defaults: pkg_* anonymous, diff/sql_list login.
	if d := st.EvaluateRead(FeaturePkgBrowse, false, "203.0.113.5"); !d.Allowed || d.AuthMode != "anonymous" {
		t.Fatalf("default pkg_browse anonymous = %+v, want allowed/anonymous", d)
	}
	if d := st.EvaluateRead(FeatureDiff, false, "203.0.113.5"); d.Allowed || d.Status != 401 {
		t.Fatalf("default diff anonymous = %+v, want denied 401", d)
	}

	// Update policy: require login for pkg_browse, add dev CIDR 198.19.11.0/24, disable pkg_preview.
	pol := st.Policy()
	pol.Scopes[FeaturePkgBrowse] = ScopeLogin
	pol.Features[FeaturePkgPreview] = false
	pol.DevCIDRs = []string{"198.19.11.0/24"}
	if _, err := st.Set(pol); err != nil {
		t.Fatalf("Set: %v", err)
	}

	// Reload from disk to verify persistence.
	st2, err := Open(p)
	if err != nil {
		t.Fatalf("re-Open: %v", err)
	}
	if d := st2.EvaluateRead(FeaturePkgBrowse, false, "203.0.113.5"); d.Allowed || d.Status != 401 {
		t.Fatalf("anon outside dev CIDR = %+v, want denied 401", d)
	}
	if d := st2.EvaluateRead(FeaturePkgBrowse, false, "198.19.11.42"); !d.Allowed || d.AuthMode != "dev_cidr" {
		t.Fatalf("dev CIDR = %+v, want allowed/dev_cidr", d)
	}
	if d := st2.EvaluateRead(FeaturePkgBrowse, true, "203.0.113.5"); !d.Allowed || d.AuthMode != "session" {
		t.Fatalf("logged in = %+v, want allowed/session", d)
	}
	if d := st2.EvaluateRead(FeaturePkgPreview, true, "198.19.11.42"); d.Allowed || d.Status != 403 {
		t.Fatalf("disabled feature = %+v, want denied 403", d)
	}

	// Wider than /16 must be rejected.
	bad := st2.Policy()
	bad.DevCIDRs = []string{"127.0.0.0/8"}
	if _, err := st2.Set(bad); err == nil {
		t.Fatal("expected /8 CIDR to be rejected")
	}
}
