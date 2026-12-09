package config

import (
	"net"
	"reflect"
	"testing"
)

func TestWhitelistEntries(t *testing.T) {
	c := &Config{}
	if got := c.WhitelistEntries(); len(got) != 0 {
		t.Fatalf("empty whitelist: got %v", got)
	}
	_, rng, _ := net.ParseCIDR("198.18.0.0/24")
	c.Upload.WhitelistNets = []*net.IPNet{
		{IP: net.ParseIP("198.18.0.1"), Mask: net.CIDRMask(32, 32)},
		rng,
	}
	want := []string{"198.18.0.1", "198.18.0.0/24"}
	if got := c.WhitelistEntries(); !reflect.DeepEqual(got, want) {
		t.Fatalf("WhitelistEntries() = %v, want %v", got, want)
	}
}
