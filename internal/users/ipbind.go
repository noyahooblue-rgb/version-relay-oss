package users

// Source-IP helpers. The per-account allowed-IP rules (plan-0.8.0
// §13.3: parsing, prefix floor, cross-account uniqueness) were removed
// with the IP restriction in redesign v2 (12-19). What remains:
// IPBinding, the shape of a retired users.json entry that is still
// round-tripped for rollback safety, and NormalizeIPString, used for
// the login rate limiter, lock keys and session IP binding.

import (
	"net"
	"strings"
)

// IPBinding is one retired allowed-IP entry of an account (kept so
// users.json round-trips unchanged; nothing consults it).
type IPBinding struct {
	Value string `json:"value"`
	Note  string `json:"note,omitempty"`
}

// NormalizeIPString canonicalizes a source IP: IPv4-mapped IPv6
// addresses collapse to plain IPv4 (§13.3). Unparseable input is
// returned trimmed but unchanged.
func NormalizeIPString(s string) string {
	ip := net.ParseIP(strings.TrimSpace(s))
	if ip == nil {
		return strings.TrimSpace(s)
	}
	if v4 := ip.To4(); v4 != nil {
		return v4.String()
	}
	return ip.String()
}
