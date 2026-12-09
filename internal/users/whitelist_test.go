package users

import "testing"

func TestPageWhitelistAllows(t *testing.T) {
	all := []*User{
		{Name: "mgr1", AllowedIPs: []IPBinding{{Value: "198.18.0.11"}}},
		{Name: "mgr2", AllowedIPs: []IPBinding{{Value: "198.18.0.64/28"}}},
		{Name: "off", Disabled: true, AllowedIPs: []IPBinding{{Value: "198.18.0.99"}}},
		{Name: "trans", Transition: true},
		nil,
	}
	cases := []struct {
		ip   string
		want bool
		why  string
	}{
		{"198.18.0.11", true, "single binding"},
		{"::ffff:198.18.0.11", true, "IPv4-mapped source folds to IPv4"},
		{"198.18.0.70", true, "inside a range binding"},
		{"198.18.0.80", false, "just outside the range"},
		{"198.18.0.99", false, "disabled account does not open the gate"},
		{"198.18.0.12", false, "no binding"},
		{"", false, "empty source"},
		{"not-an-ip", false, "garbage source"},
	}
	for _, c := range cases {
		if got := PageWhitelistAllows(all, c.ip); got != c.want {
			t.Errorf("%s: PageWhitelistAllows(%q) = %v, want %v", c.why, c.ip, got, c.want)
		}
	}
	if PageWhitelistAllows(nil, "198.18.0.11") {
		t.Error("empty account list must allow nothing")
	}
}

// Hot update: the function holds no state, so a binding added to or
// removed from an account is reflected on the very next call.
func TestPageWhitelistAllowsHotUpdate(t *testing.T) {
	u := &User{Name: "mgr1"}
	all := []*User{u}
	if PageWhitelistAllows(all, "198.18.0.21") {
		t.Fatal("no binding yet: must refuse")
	}
	u.AllowedIPs = []IPBinding{{Value: "198.18.0.21"}}
	if !PageWhitelistAllows(all, "198.18.0.21") {
		t.Fatal("binding added: must allow immediately")
	}
	u.AllowedIPs = nil
	if PageWhitelistAllows(all, "198.18.0.21") {
		t.Fatal("binding removed: must refuse immediately")
	}
	u.AllowedIPs = []IPBinding{{Value: "198.18.0.21"}}
	u.Disabled = true
	if PageWhitelistAllows(all, "198.18.0.21") {
		t.Fatal("account disabled: must refuse immediately")
	}
}
