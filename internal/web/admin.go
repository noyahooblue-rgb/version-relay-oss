package web

// The 「版本管理员」 admin API (plan-0.8.0 §13.6) and the
// self-service password change (§13.5.1).
//
// Every admin endpoint runs the full write guard and then the
// sysadmin check — permissions are enforced server-side on each
// endpoint, never by hiding UI (§13.5.1 note). All changes are
// audited with the acting identity (§13.9 item 9). The visual page
// lands in M5; this milestone ships the API only.

import (
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"strings"
	"time"

	"version-relay/internal/users"
)

// guardAdmin is guardWrite + the sysadmin role check.
func (s *Server) guardAdmin(w http.ResponseWriter, r *http.Request) (*authContext, bool) {
	ac, ok := s.guardWrite(w, r)
	if !ok {
		return nil, false
	}
	if !s.requireAdmin(w, r, ac) {
		return nil, false
	}
	return ac, true
}

func decodeAdminBody(w http.ResponseWriter, r *http.Request, v any) bool {
	dec := json.NewDecoder(io.LimitReader(r.Body, 1<<20))
	// Strict decoding (M2.5 review P3): an unknown field —
	// e.g. a client trying to write the migration-only "transition"
	// flag — is a 400, never silently ignored.
	dec.DisallowUnknownFields()
	if err := dec.Decode(v); err != nil {
		writeJSONError(w, http.StatusBadRequest, "请求体不是合法 JSON")
		return false
	}
	return true
}

// adminUserView is one row of the §13.6 single list.
type adminUserView struct {
	UserID      string            `json:"user_id"`
	Login       string            `json:"login"`
	DisplayName string            `json:"display_name"`
	Role        string            `json:"role"`
	RoleLabel   string            `json:"role_label"`
	Status      string            `json:"status"`
	LockedUntil *time.Time        `json:"locked_until,omitempty"`
	Transition  bool              `json:"transition,omitempty"`
	IPs         []users.IPBinding `json:"ips"`
	LastLoginAt *time.Time        `json:"last_login_at,omitempty"`
	LastLoginIP string            `json:"last_login_ip,omitempty"`
	CreatedAt   time.Time         `json:"created_at"`
	Self        bool              `json:"self,omitempty"`
}

func (s *Server) adminView(u *users.User, self string, now time.Time) adminUserView {
	v := adminUserView{
		UserID:      u.ID,
		Login:       u.Name,
		DisplayName: u.Display(),
		Role:        u.RoleOrDefault(),
		RoleLabel:   users.RoleLabel(u.RoleOrDefault()),
		Status:      u.Status(now),
		Transition:  u.Transition,
		IPs:         u.AllowedIPs,
		LastLoginIP: u.LastLoginIP,
		CreatedAt:   u.CreatedAt,
		Self:        u.Name == self,
	}
	if v.IPs == nil {
		v.IPs = []users.IPBinding{}
	}
	if !u.LastLoginAt.IsZero() {
		t := u.LastLoginAt
		v.LastLoginAt = &t
	}
	if lu := u.LockedUntil(now); !lu.IsZero() {
		v.LockedUntil = &lu
	}
	return v
}

func (s *Server) handleAdminUsersList(w http.ResponseWriter, r *http.Request) {
	ac, ok := s.guardAdmin(w, r)
	if !ok {
		return
	}
	now := time.Now()
	list := s.users.List()
	views := make([]adminUserView, 0, len(list))
	transition := 0
	for _, u := range list {
		if u.Transition {
			transition++
		}
		views = append(views, s.adminView(u, ac.User, now))
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"users": views,
		// §13.8 banner count + §13.11 sysadmin-login toast source.
		"transition_count": transition,
		// §13.6: 「当前你的 IP 是 x.x.x.x」 click-to-fill source.
		"current_ip": clientIP(r),
		// 0.8.5: config-file whitelist entries, shown read-only and
		// marked 「来自配置文件」; the page cannot delete them.
		"config_ips": s.cfg.WhitelistEntries(),
	})
}

type adminCreateReq struct {
	DisplayName string            `json:"display_name"`
	Login       string            `json:"login"`
	Password    string            `json:"password"`
	Role        string            `json:"role"`
	IPs         []users.IPBinding `json:"ips"`
}

func (s *Server) handleAdminUsersCreate(w http.ResponseWriter, r *http.Request) {
	ac, ok := s.guardAdmin(w, r)
	if !ok {
		return
	}
	var req adminCreateReq
	if !decodeAdminBody(w, r, &req) {
		return
	}
	warnings, err := s.users.CreateAccount(users.AccountSpec{
		DisplayName: req.DisplayName,
		Login:       req.Login,
		Password:    req.Password,
		Role:        req.Role,
		IPs:         req.IPs,
	}, s.cfg.Login.PasswordMinLength)
	if err != nil {
		s.auditOp(ac.User, clientIP(r), "账号管理", req.Login, "新增失败: "+err.Error())
		writeJSONError(w, http.StatusBadRequest, err.Error())
		return
	}
	s.auditOp(ac.User, clientIP(r), "账号管理", req.Login,
		fmt.Sprintf("新增账号 姓名=%s 角色=%s IP %d 条", req.DisplayName, users.RoleLabel(req.Role), len(req.IPs)))
	u, _ := s.users.Get(req.Login)
	writeJSON(w, http.StatusOK, map[string]any{
		"user":     s.adminView(u, ac.User, time.Now()),
		"warnings": warnings,
	})
}

type adminUpdateReq struct {
	Login       string             `json:"login"`
	DisplayName *string            `json:"display_name,omitempty"`
	Role        *string            `json:"role,omitempty"`
	IPs         *[]users.IPBinding `json:"ips,omitempty"`
	// ConfirmSelfIP acknowledges the §13.6 warning: the editor is
	// changing their OWN IP list to one not containing the IP they
	// are currently connecting from.
	ConfirmSelfIP bool `json:"confirm_self_ip,omitempty"`
}

func (s *Server) handleAdminUsersUpdate(w http.ResponseWriter, r *http.Request) {
	ac, ok := s.guardAdmin(w, r)
	if !ok {
		return
	}
	var req adminUpdateReq
	if !decodeAdminBody(w, r, &req) {
		return
	}
	target, exists := s.users.Get(req.Login)
	if !exists {
		writeJSONError(w, http.StatusNotFound, "账号不存在: "+req.Login)
		return
	}
	ip := clientIP(r)
	// §13.6 self-IP warning: changing your own list so it no longer
	// contains your current IP needs an explicit confirmation.
	if req.IPs != nil && req.Login == ac.User && !req.ConfirmSelfIP {
		probe := &users.User{AllowedIPs: *req.IPs}
		if !probe.IPAllowedFor(ip) {
			writeJSON(w, http.StatusConflict, map[string]any{
				"error":   "保存后你将无法从当前电脑登录",
				"code":    "self_ip_warning",
				"current": ip,
			})
			return
		}
	}
	var changes []string
	var warnings []string
	if req.DisplayName != nil && *req.DisplayName != target.DisplayName {
		if err := s.users.SetDisplayName(req.Login, *req.DisplayName); err != nil {
			writeJSONError(w, http.StatusBadRequest, err.Error())
			return
		}
		changes = append(changes, fmt.Sprintf("姓名 %s → %s", target.Display(), *req.DisplayName))
	}
	if req.Role != nil && *req.Role != target.RoleOrDefault() {
		if err := s.users.SetRole(req.Login, *req.Role); err != nil {
			writeJSONError(w, http.StatusBadRequest, err.Error())
			return
		}
		changes = append(changes, fmt.Sprintf("角色 %s → %s", users.RoleLabel(target.RoleOrDefault()), users.RoleLabel(*req.Role)))
	}
	if req.IPs != nil {
		ws, err := s.users.SetAllowedIPs(req.Login, *req.IPs)
		if err != nil {
			writeJSONError(w, http.StatusBadRequest, err.Error())
			return
		}
		warnings = ws
		changes = append(changes, fmt.Sprintf("允许 IP %d 条 → %d 条", len(target.AllowedIPs), len(*req.IPs)))
	}
	if len(changes) > 0 {
		s.auditOp(ac.User, ip, "账号管理", req.Login, "编辑: "+strings.Join(changes, "; "))
	}
	u, _ := s.users.Get(req.Login)
	writeJSON(w, http.StatusOK, map[string]any{
		"user":     s.adminView(u, ac.User, time.Now()),
		"warnings": warnings,
	})
}

type adminLoginReq struct {
	Login string `json:"login"`
}

type adminResetPasswordReq struct {
	Login    string `json:"login"`
	Password string `json:"password"`
}

func (s *Server) handleAdminUsersResetPassword(w http.ResponseWriter, r *http.Request) {
	ac, ok := s.guardAdmin(w, r)
	if !ok {
		return
	}
	var req adminResetPasswordReq
	if !decodeAdminBody(w, r, &req) {
		return
	}
	if err := s.users.SetPassword(req.Login, req.Password, s.cfg.Login.PasswordMinLength); err != nil {
		writeJSONError(w, http.StatusBadRequest, err.Error())
		return
	}
	s.auditOp(ac.User, clientIP(r), "账号管理", req.Login, "重置密码（该账号全部会话已失效）")
	writeJSON(w, http.StatusOK, map[string]any{"ok": true})
}

type adminSetDisabledReq struct {
	Login    string `json:"login"`
	Disabled bool   `json:"disabled"`
}

func (s *Server) handleAdminUsersSetDisabled(w http.ResponseWriter, r *http.Request) {
	ac, ok := s.guardAdmin(w, r)
	if !ok {
		return
	}
	var req adminSetDisabledReq
	if !decodeAdminBody(w, r, &req) {
		return
	}
	if err := s.users.SetDisabled(req.Login, req.Disabled); err != nil {
		writeJSONError(w, http.StatusBadRequest, err.Error())
		return
	}
	action := "启用账号"
	if req.Disabled {
		action = "禁用账号（其全部会话已失效）"
	}
	s.auditOp(ac.User, clientIP(r), "账号管理", req.Login, action)
	writeJSON(w, http.StatusOK, map[string]any{"ok": true})
}

func (s *Server) handleAdminUsersUnlock(w http.ResponseWriter, r *http.Request) {
	ac, ok := s.guardAdmin(w, r)
	if !ok {
		return
	}
	var req adminLoginReq
	if !decodeAdminBody(w, r, &req) {
		return
	}
	if err := s.users.Unlock(req.Login); err != nil {
		writeJSONError(w, http.StatusBadRequest, err.Error())
		return
	}
	s.auditOp(ac.User, clientIP(r), "账号管理", req.Login, "解锁账号")
	writeJSON(w, http.StatusOK, map[string]any{"ok": true})
}

type adminDeleteReq struct {
	Login        string `json:"login"`
	ConfirmLogin string `json:"confirm_login"`
}

func (s *Server) handleAdminUsersDelete(w http.ResponseWriter, r *http.Request) {
	ac, ok := s.guardAdmin(w, r)
	if !ok {
		return
	}
	var req adminDeleteReq
	if !decodeAdminBody(w, r, &req) {
		return
	}
	// §13.6 heavy confirmation: the caller must retype the login
	// name of the account being deleted.
	if req.ConfirmLogin != req.Login || req.Login == "" {
		writeJSONError(w, http.StatusBadRequest, "删除确认不符：请在确认框中输入要删除账号的登录名")
		return
	}
	target, exists := s.users.Get(req.Login)
	if !exists {
		writeJSONError(w, http.StatusNotFound, "账号不存在: "+req.Login)
		return
	}
	if err := s.users.Delete(req.Login); err != nil {
		writeJSONError(w, http.StatusBadRequest, err.Error())
		return
	}
	s.auditOp(ac.User, clientIP(r), "账号管理", req.Login,
		fmt.Sprintf("删除账号 姓名=%s 角色=%s（登录名已退役，不得复用）", target.Display(), users.RoleLabel(target.RoleOrDefault())))
	writeJSON(w, http.StatusOK, map[string]any{"ok": true})
}

func (s *Server) handleAdminUsersRejectedLogins(w http.ResponseWriter, r *http.Request) {
	_, ok := s.guardAdmin(w, r)
	if !ok {
		return
	}
	var req adminLoginReq
	if !decodeAdminBody(w, r, &req) {
		return
	}
	if _, exists := s.users.Get(req.Login); !exists {
		writeJSONError(w, http.StatusNotFound, "账号不存在: "+req.Login)
		return
	}
	// §13.11: only IP-mismatch rejections from the last 7 days feed
	// the one-click add-IP list. (Adding still runs the full
	// uniqueness/range validation through the update endpoint.)
	since := time.Now().Add(-7 * 24 * time.Hour)
	all := s.users.RecentRejected(req.Login, since)
	out := make([]users.RejectedLogin, 0, len(all))
	for _, rj := range all {
		if strings.Contains(rj.Reason, "不在该账号允许列表") || strings.Contains(rj.Reason, "未配置允许 IP") {
			out = append(out, rj)
		}
	}
	writeJSON(w, http.StatusOK, map[string]any{"rejected": out})
}

type accountPasswordReq struct {
	CurrentPassword string `json:"current_password"`
	NewPassword     string `json:"new_password"`
}

// handleAccountPassword is the §13.5.1 self-service password change
// (both roles). Under §13.4 graded invalidation (S4) this is the one
// password change that does NOT kill the caller's current session:
// SetPassword bumps user_version (every OTHER session of the account
// dies), then the current session record is re-stamped to the new
// version so this login carries on.
func (s *Server) handleAccountPassword(w http.ResponseWriter, r *http.Request) {
	ac, ok := s.guardWrite(w, r)
	if !ok {
		return
	}
	var req accountPasswordReq
	if !decodeAdminBody(w, r, &req) {
		return
	}
	if !s.users.VerifyPassword(ac.User, req.CurrentPassword) {
		// S4/S6 follow-up (registered to M3): wrong current
		// passwords on the SELF-service change are rate-limited per
		// session — 5 consecutive misses destroy THIS session (the
		// account's other sessions and the login lockout counters
		// are deliberately untouched: the legitimate owner mistyping
		// on one device must not lock the account).
		if c, err := r.Cookie(sessionCookie); err == nil {
			s.pwFailMu.Lock()
			if s.pwFail == nil {
				s.pwFail = map[string]int{}
			}
			s.pwFail[c.Value]++
			n := s.pwFail[c.Value]
			s.pwFailMu.Unlock()
			if n >= 5 {
				s.sessions.Destroy(c.Value)
				s.pwFailMu.Lock()
				delete(s.pwFail, c.Value)
				s.pwFailMu.Unlock()
				s.auditOp(ac.User, clientIP(r), "账号管理", ac.User, "自助改密连续输错当前密码 5 次，该会话已失效")
				writeJSONError(w, http.StatusUnauthorized, "当前密码连续输错 5 次，该会话已失效，请重新登录")
				return
			}
		}
		writeJSONError(w, http.StatusUnauthorized, "当前密码不正确")
		return
	}
	// A correct current password clears the session's miss count.
	if c, err := r.Cookie(sessionCookie); err == nil {
		s.pwFailMu.Lock()
		delete(s.pwFail, c.Value)
		s.pwFailMu.Unlock()
	}
	if err := s.users.SetPassword(ac.User, req.NewPassword, s.cfg.Login.PasswordMinLength); err != nil {
		writeJSONError(w, http.StatusBadRequest, err.Error())
		return
	}
	// Re-stamp ONLY the session that performed the change (§13.4 S4).
	// The re-stamp is a compare-and-set from the version this session
	// was validated at (C2): if the record's version has moved on for
	// any other reason, it is left alone and dies on its next request.
	// M5: the surviving session's credential material is ROTATED —
	// a fresh session token + CSRF token are issued, the old token
	// stops resolving immediately, and the response carries the new
	// CSRF token (the cookie is re-set on this very response).
	kept := false
	rotated := false
	var newCSRF string
	if u, ok := s.users.Get(ac.User); ok {
		if c, err := r.Cookie(sessionCookie); err == nil {
			if nt, nc, rok := s.sessions.Rotate(c.Value, ac.Session.UserVersion, u.UserVersion); rok {
				kept, rotated, newCSRF = true, true, nc
				s.setSessionCookie(w, nt)
			}
		}
	}
	s.auditOp(ac.User, clientIP(r), "账号管理", ac.User, "自助修改密码（当前会话保留并换发令牌，其余会话已失效）")
	resp := map[string]any{
		"ok": true,
		// The current session survives; the account's OTHER sessions
		// were invalidated by the version bump.
		"session_invalidated":        false,
		"other_sessions_invalidated": true,
		"current_session_kept":       kept,
		"token_rotated":              rotated,
	}
	if rotated {
		resp["csrf_token"] = newCSRF
	}
	writeJSON(w, http.StatusOK, resp)
}
