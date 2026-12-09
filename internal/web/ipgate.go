package web

import (
	"version-relay/internal/config"
	"version-relay/internal/users"
)

// effectiveIPAllowed is the global write/login IP gate (§5.3, §13.2)
// as fixed in 0.8.5: the effective whitelist is the config-file
// upload.ip_whitelist (fallback that guards against locking everyone
// out from the page) ∪ the allowed-IP bindings configured on the admin
// page.
//
// list is called on every check, so page edits apply immediately: a
// saved binding passes on the next request, a deleted one is refused
// on the next request. Config-file entries cannot be removed from the
// page — they live only in version-relay.yaml.
//
// An empty config-file whitelist keeps its §5.3 meaning (no global
// restriction): cfg.IPAllowed already returns true, and the per-account
// binding check still applies at login and on every session request.
func effectiveIPAllowed(cfg *config.Config, list func() []*users.User, ip string) bool {
	if cfg.IPAllowed(ip) {
		return true
	}
	return users.PageWhitelistAllows(list(), ip)
}
