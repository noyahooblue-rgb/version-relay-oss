package users

// Operator is the acting identity frozen at action time
// (plan-0.8.0 §13.4): immutable user ID + display name + login name +
// source IP. Records (seal history, JFrog tasks, audit lines, file
// metadata) store it verbatim; later renames or IP changes never
// rewrite history. Legacy records carry only a login name — Name is
// then empty and Display falls back to the login.

import "time"

// Operator is the frozen identity of whoever performed an action.
type Operator struct {
	UserID string `json:"user_id,omitempty"`
	Login  string `json:"login"`
	Name   string `json:"name,omitempty"`
	IP     string `json:"ip,omitempty"`
}

// Display is the primary display string: the name, falling back to
// the login name for legacy records without one (§13.4).
func (o Operator) Display() string {
	if o.Name != "" {
		return o.Name
	}
	return o.Login
}

// Operator builds this account's frozen identity for an action taken
// from ip at this moment.
func (u *User) Operator(ip string) Operator {
	return Operator{UserID: u.ID, Login: u.Name, Name: u.DisplayName, IP: ip}
}

// RejectedLogin is one recorded login rejection kept for the admin
// page's 「最近被拒的登录」 list (§13.11: last 7 days, IP-mismatch
// rejections, one-click add-IP in M5).
type RejectedLogin struct {
	At     time.Time `json:"at"`
	IP     string    `json:"ip"`
	Reason string    `json:"reason"`
}
