package users

// IP binding rules (plan-0.8.0 §13.3): parsing, normalization,
// validation and cross-account uniqueness for the per-account allowed
// IP list. A binding is either a single IPv4 address or an IPv4 CIDR
// range; /32 counts as a single IP. IPv6 bindings are NOT supported
// this phase (S6 narrowing): only the ::ffff:a.b.c.d
// mapping fold to IPv4 survives — pure IPv6 values are refused.
// Bindings are stored in canonical string form (single IP:
// "203.0.113.5"; range: "203.0.113.0/24").

import (
	"errors"
	"fmt"
	"net"
	"strings"
)

// IPBinding is one allowed-IP entry of an account: a single IP or a
// CIDR range in canonical form, plus an optional free-text note
// （工位 / 笔记本 …).
type IPBinding struct {
	Value string `json:"value"`
	Note  string `json:"note,omitempty"`
}

var (
	// ErrIPInvalid marks a malformed or forbidden binding value.
	ErrIPInvalid = errors.New("IP 绑定不合法")
	// ErrIPConflict marks a single IP already owned by another account.
	ErrIPConflict = errors.New("IP 已被占用")
)

// Prefix floor (§13.3): IPv4 ranges must not be shorter than /24.
// Site-adjustable in principle, but never below this floor.
const MinPrefixV4 = 24

// MinPrefixV6 is RESERVED: IPv6 bindings are refused this phase
// (S6, §13.3); when they open later, /64 is the range floor and /128
// counts as a single IP (the original §13.3 rule).
const MinPrefixV6 = 64

// errIPv6Binding is the S6 refusal for any pure-IPv6 binding value.
func errIPv6Binding(raw string) error {
	return fmt.Errorf("%w: %q 是 IPv6 地址，本期只支持绑定 IPv4 地址，请改用 IPv4", ErrIPInvalid, raw)
}

// NormalizeIPString canonicalizes a source/binding IP: IPv4-mapped
// IPv6 addresses collapse to plain IPv4 (§13.3). Unparseable input is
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

// forbiddenBindIP reports whether ip may never be bound as an allowed
// address (§13.3): loopback, unspecified, multicast, broadcast.
func forbiddenBindIP(ip net.IP) bool {
	if ip.IsLoopback() || ip.IsUnspecified() || ip.IsMulticast() {
		return true
	}
	if v4 := ip.To4(); v4 != nil && v4[0] == 255 && v4[1] == 255 && v4[2] == 255 && v4[3] == 255 {
		return true // 255.255.255.255 limited broadcast
	}
	return false
}

// ParseBinding validates one raw binding value and returns its
// canonical stored form plus whether it denotes a single IP.
func ParseBinding(raw string) (canon string, single bool, err error) {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return "", false, fmt.Errorf("%w: 不能为空", ErrIPInvalid)
	}
	if strings.Contains(raw, "/") {
		ip, n, perr := net.ParseCIDR(raw)
		if perr != nil {
			return "", false, fmt.Errorf("%w: %q 不是合法的 IP 或网段", ErrIPInvalid, raw)
		}
		if ip.To4() == nil {
			// Pure IPv6 range — refused this phase (S6, §13.3).
			return "", false, errIPv6Binding(raw)
		}
		ones, bits := n.Mask.Size()
		if bits == 128 {
			// IPv6 spelling of a mapped address: the mask first
			// counts the 96 bits of the ::ffff: mapping prefix. A
			// mask shorter than /96 reaches outside the mapped
			// space — that is a pure IPv6 range, refused as such
			// (C5), never folded.
			if ones < 96 {
				return "", false, errIPv6Binding(raw)
			}
			// Normalize into the 32-bit space (also covers the
			// ::ffff:a.b.c.d/120 spelling of an IPv4 range).
			ones -= 96
			bits = 32
		}
		v4 := ip.To4()
		n = &net.IPNet{IP: v4.Mask(net.CIDRMask(ones, 32)), Mask: net.CIDRMask(ones, 32)}
		if !n.IP.Equal(ip) {
			return "", false, fmt.Errorf("%w: %q 含主机位，请填写网段地址 %s", ErrIPInvalid, raw, n.String())
		}
		// The prefix floor is checked AFTER the fold (C5):
		// ::ffff:0.0.0.0/96 folds to 0.0.0.0/0 and must be refused
		// by the ≥/24 floor, not by some side effect.
		if ones != bits && ones < MinPrefixV4 {
			return "", false, fmt.Errorf("%w: IPv4 网段不得短于 /%d（%q 过大）", ErrIPInvalid, MinPrefixV4, raw)
		}
		if forbiddenBindIP(n.IP) {
			return "", false, fmt.Errorf("%w: %s 是回环/未指定/组播/广播地址，不能绑定", ErrIPInvalid, n.String())
		}
		if ones == bits {
			// /32: a single IP, not a range (§13.3).
			return n.IP.String(), true, nil
		}
		return n.String(), false, nil
	}
	ip := net.ParseIP(raw)
	if ip == nil {
		return "", false, fmt.Errorf("%w: %q 不是合法的 IP 或网段", ErrIPInvalid, raw)
	}
	if ip.To4() == nil {
		// Pure IPv6 address — refused this phase (S6, §13.3). The
		// ::ffff:a.b.c.d mapped form never reaches here: its To4()
		// is non-nil and it folds to IPv4 below.
		return "", false, errIPv6Binding(raw)
	}
	ip = ip.To4()
	if forbiddenBindIP(ip) {
		return "", false, fmt.Errorf("%w: %s 是回环/未指定/组播/广播地址，不能绑定", ErrIPInvalid, ip.String())
	}
	return ip.String(), true, nil
}

// bindingNet parses a canonical binding back into a network for
// matching/containment tests. ok=false means the stored value is
// malformed (cannot happen for values that passed ParseBinding).
func bindingNet(canon string) (*net.IPNet, bool, bool) {
	canon, single, err := ParseBinding(canon)
	if err != nil {
		return nil, false, false
	}
	if single {
		ip := net.ParseIP(canon)
		bits := 128
		if ip.To4() != nil {
			bits = 32
		}
		return &net.IPNet{IP: ip, Mask: net.CIDRMask(bits, bits)}, true, true
	}
	_, n, err := net.ParseCIDR(canon)
	if err != nil {
		return nil, false, false
	}
	return n, false, true
}

// BindingMatches reports whether the (un-normalized) source IP falls
// inside the canonical binding.
func BindingMatches(canon, ipStr string) bool {
	n, _, ok := bindingNet(canon)
	if !ok {
		return false
	}
	ip := net.ParseIP(NormalizeIPString(ipStr))
	if ip == nil {
		return false
	}
	if v4 := ip.To4(); v4 != nil {
		ip = v4
	}
	return n.Contains(ip)
}

// ValidateBindings canonicalizes a proposed binding list in place
// (each Value rewritten to canonical form) and validates every entry.
func ValidateBindings(bs []IPBinding) error {
	seen := map[string]bool{}
	for i := range bs {
		canon, _, err := ParseBinding(bs[i].Value)
		if err != nil {
			return err
		}
		if seen[canon] {
			return fmt.Errorf("%w: %s 在列表中重复", ErrIPInvalid, canon)
		}
		seen[canon] = true
		bs[i].Value = canon
	}
	return nil
}

// CheckIPAssignment validates a proposed binding list for account
// selfName against every other account (disabled accounts included —
// disabling does not release an IP, §13.3). A hard conflict (the same
// single IP owned by someone else) returns an error; overlaps that are
// allowed produce warnings.
func CheckIPAssignment(all []*User, selfName string, proposed []IPBinding) (warnings []string, err error) {
	type owned struct {
		user   *User
		single bool
		net    *net.IPNet
	}
	var others []owned
	for _, u := range all {
		if u.Name == selfName {
			continue
		}
		for _, b := range u.AllowedIPs {
			if n, single, ok := bindingNet(b.Value); ok {
				others = append(others, owned{u, single, n})
			}
		}
	}
	for _, b := range proposed {
		n, single, ok := bindingNet(b.Value)
		if !ok {
			return nil, fmt.Errorf("%w: %q", ErrIPInvalid, b.Value)
		}
		if single {
			for _, o := range others {
				if o.single && o.net.IP.Equal(n.IP) {
					msg := fmt.Sprintf("这个 IP 已经是 %s 的", o.user.Display())
					if o.user.Disabled {
						msg += "（该账号已禁用，禁用不释放 IP 绑定）"
					}
					return nil, fmt.Errorf("%w: %s", ErrIPConflict, msg)
				}
				if !o.single && o.net.Contains(n.IP) {
					warnings = append(warnings, fmt.Sprintf(
						"提示：%s 落在 %s 绑定的网段 %s 内，该网段内的电脑也能用对方账号登录",
						b.Value, o.user.Display(), o.net.String()))
				}
			}
			continue
		}
		// A range binding: always warn about the range risk, plus
		// specific overlaps with other accounts.
		warnings = append(warnings, fmt.Sprintf(
			"网段 %s 内的电脑都能用这个账号登录，建议改成单个 IP", b.Value))
		for _, o := range others {
			switch {
			case o.single && n.Contains(o.net.IP):
				warnings = append(warnings, fmt.Sprintf(
					"提示：网段 %s 包含 %s 绑定的 IP %s", b.Value, o.user.Display(), o.net.IP.String()))
			case !o.single && (n.Contains(o.net.IP) || o.net.Contains(n.IP)):
				warnings = append(warnings, fmt.Sprintf(
					"提示：网段 %s 与 %s 绑定的网段 %s 重叠", b.Value, o.user.Display(), o.net.String()))
			}
		}
	}
	return warnings, nil
}
