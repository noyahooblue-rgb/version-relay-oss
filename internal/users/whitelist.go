package users

// PageWhitelistAllows reports whether the source ip matches an
// allowed-IP binding configured on the admin page for any enabled
// account. It is the page-side half of the global write/login IP gate
// (0.8.5 hotfix): effective whitelist = config-file upload.ip_whitelist
// ∪ these bindings.
//
// Callers pass a fresh snapshot of the account store (Store.List) on
// every request, so a binding saved on the page opens the gate on the
// very next request and a deleted one closes it just as fast — no
// cache, no restart. Bindings are persisted by Store.SetAllowedIPs, so
// they survive a restart.
//
// Disabled accounts do not open the gate: disabling keeps their IPs
// reserved (§13.3) but such an account can no longer log in, so its
// bindings have no business letting a source past the global layer.
// Residual IPv6 bindings never match (BindingMatches refuses them, S6).
func PageWhitelistAllows(all []*User, ip string) bool {
	for _, u := range all {
		if u == nil || u.Disabled {
			continue
		}
		for _, b := range u.AllowedIPs {
			if BindingMatches(b.Value, ip) {
				return true
			}
		}
	}
	return false
}
