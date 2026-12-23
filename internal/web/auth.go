// Authentication, sessions and write-path guards (plan §5).
//
// Read paths stay login-free (M1 behaviour); every write goes through
// guardWrite: session (absolute/idle expiry, IP binding,
// user_version freshness) → CSRF token → same-origin check. Login is
// rate-limited by the account store (§5.4) and always re-signs the
// session ID (§5.2). Security-relevant events go to the operation audit
// log (§8.3) with the acting username.
package web

import (
	"fmt"
	"net"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"time"

	"version-relay/internal/audit"
	"version-relay/internal/config"
	"version-relay/internal/session"
	"version-relay/internal/users"
)

const sessionCookie = "vr_session"

// clientIP extracts the peer IP (the service is reached directly on the
// intranet; forwarding headers are not trusted), folded to canonical
// form: an IPv4-mapped IPv6 peer ("::ffff:198.19.14.5") is the same
// computer as "198.19.14.5" everywhere — login checks, session binding,
// audit (§13.3, C5).
func clientIP(r *http.Request) string {
	ip, _, err := net.SplitHostPort(r.RemoteAddr)
	if err != nil {
		ip = r.RemoteAddr
	}
	return users.NormalizeIPString(ip)
}

// auditOp writes one operation-log record (§8.3 + plan-0.8.0
// §13.9 item 12): login, display name, IP, action, path, result.
// The name is resolved from the account store at write time — a
// rename kills the account's sessions (§13.4), so for any live
// actor this equals the name frozen in their session. Session
// IDs and passwords are never logged.
//
// From 0.8.2 (S8-1) the record is one
// JSON line (audit.Record): field boundaries are structural, so
// the S1 escaping the old space-separated format needed — a name
// or path with spaces shifting columns or forging fields — no
// longer applies to new lines. The reader still parses the old
// escaped text lines best-effort.
func (s *Server) auditOp(username, ip, action, path, result string) {
	if username == "" {
		username = "-"
	}
	name := username
	if u, ok := s.users.Get(username); ok {
		name = u.Display()
	}
	s.auditLog.WriteRecord(audit.Record{
		Login: username, Name: name, IP: ip,
		Action: action, Object: path, Result: result,
	})
	if isSearchWriteAction(action) {
		s.searchDirty(path) // rc5 §6.1: every audited write re-indexes its path
	}
}

// isPureIPv6 reports whether ip is an IPv6 address that is NOT the
// IPv4-mapped form (§13.3, S6): pure-IPv6 sources may browse and
// download, but login and write operations are refused with the
// IPv4 hint below.
func isPureIPv6(ip string) bool {
	p := net.ParseIP(ip)
	return p != nil && p.To4() == nil
}

// ipv6OnlyMsg is the S6 refusal text for pure-IPv6 sources.
const ipv6OnlyMsg = "当前来源是 IPv6 地址，本站登录与写操作只支持 IPv4，请用 IPv4 地址访问"

// userCheck adapts the account store to session validation: a session
// dies when its account disappears, is disabled, its immutable ID no
// longer matches (deleted + name retired, §13.4), its user_version
// moved on (the §13.4 kill-all changes: administrator password reset,
// disable, role demotion, rename). Role is resolved live by
// guardWrite, which is why promotions need no invalidation at all.
// Redesign v2 (12-19): the per-account allowed-IP gate is gone, so the
// session's login IP is no longer re-tested against a list here
// (session.bind_ip still pins a session to its login IP).
func (s *Server) userCheck(userID, username, sessionIP string) (int, bool) {
	u, ok := s.users.Get(username)
	if !ok || u.Disabled {
		return 0, false
	}
	if userID != "" && u.ID != userID {
		return 0, false
	}
	return u.UserVersion, true
}

// currentSession resolves the request's session cookie, if any.
func (s *Server) currentSession(r *http.Request) (*session.Record, bool) {
	c, err := r.Cookie(s.sessionCookieName())
	if err != nil {
		return nil, false
	}
	return s.sessions.Validate(c.Value, clientIP(r), s.cfg.Session.BindIP, time.Now(), s.userCheck)
}

// sessionCookieName is vr_session, plus the service name when this is a
// further installation on the machine: browsers send a host's cookies to
// every port, so with one name signing in to one product would sign the
// user out of the other.
func (s *Server) sessionCookieName() string {
	if n := s.cfg.Instance.ServiceName; n != "" && n != config.DefaultServiceName {
		return sessionCookie + "_" + n
	}
	return sessionCookie
}

func (s *Server) setSessionCookie(w http.ResponseWriter, token string) {
	http.SetCookie(w, &http.Cookie{
		Name:     s.sessionCookieName(),
		Value:    token,
		Path:     "/",
		HttpOnly: true,
		SameSite: http.SameSiteLaxMode,
		MaxAge:   s.cfg.Session.TTLHours * 3600,
	})
}

func (s *Server) clearSessionCookie(w http.ResponseWriter) {
	http.SetCookie(w, &http.Cookie{
		Name:     s.sessionCookieName(),
		Value:    "",
		Path:     "/",
		HttpOnly: true,
		SameSite: http.SameSiteLaxMode,
		MaxAge:   -1,
	})
}

// checkSameOrigin is the second CSRF line (§5.3): when Origin (or, in
// its absence, Referer) is present it must name this host; when both are
// absent the request did not come from a browser flow and is refused —
// the explicit token remains the primary defence either way.
func checkSameOrigin(r *http.Request) bool {
	for _, h := range []string{"Origin", "Referer"} {
		v := r.Header.Get(h)
		if v == "" {
			continue
		}
		u, err := url.Parse(v)
		if err != nil || u.Host == "" {
			return false
		}
		return strings.EqualFold(u.Host, r.Host)
	}
	return false
}

// authContext is the authenticated identity behind a write request.
// Name is the display name frozen in the session at login (§13.4);
// Role is resolved live from the account store on every request
// (§13.4, S4: a promotion takes effect immediately; a demotion kills
// the session outright, so a live session never overstates its role).
type authContext struct {
	User    string // login name
	UserID  string // immutable internal ID (§13.4)
	Name    string // display name frozen at login
	Role    string // users.RoleManager | users.RoleAdmin
	Session *session.Record
}

// Operator freezes this identity for a record written from ip
// (§13.4: identity is fixed at action time).
func (ac *authContext) Operator(ip string) users.Operator {
	return users.Operator{UserID: ac.UserID, Login: ac.User, Name: ac.Name, IP: ip}
}

// IsAdmin reports whether the actor is a system administrator.
func (ac *authContext) IsAdmin() bool { return ac.Role == users.RoleAdmin }

// requireAdmin enforces a §13.5.1 sysadmin-only row on the server
// side (hidden buttons are not a control). It answers the request
// itself when refusing.
func (s *Server) requireAdmin(w http.ResponseWriter, r *http.Request, ac *authContext) bool {
	if ac.IsAdmin() {
		return true
	}
	s.auditOp(ac.User, clientIP(r), "权限拒绝", r.URL.Path, "需要系统管理员权限，当前角色: "+users.RoleLabel(ac.Role))
	writeCodedError(w, http.StatusForbidden, "admin_required", "只有系统管理员可以执行此操作", "")
	return false
}

// guardWrite enforces the full §5 write-path guard chain and returns
// the acting identity. On failure it has already answered the request.
func (s *Server) guardWrite(w http.ResponseWriter, r *http.Request) (*authContext, bool) {
	ip := clientIP(r)
	if isPureIPv6(ip) {
		// §13.3 (S6): pure-IPv6 sources are read-only by policy.
		writeCodedError(w, http.StatusForbidden, "ipv6_readonly", ipv6OnlyMsg, "")
		return nil, false
	}
	rec, ok := s.currentSession(r)
	if !ok {
		writeJSONError(w, http.StatusUnauthorized, "未登录或会话已失效，请先登录")
		return nil, false
	}
	if !session.CheckCSRF(rec, r.Header.Get("X-CSRF-Token")) {
		s.auditOp(rec.Username, ip, "写操作拒绝", r.URL.Path, "CSRF 令牌缺失或不正确")
		writeCodedError(w, http.StatusForbidden, "csrf_invalid", "CSRF 令牌缺失或不正确", "")
		return nil, false
	}
	if !checkSameOrigin(r) {
		s.auditOp(rec.Username, ip, "写操作拒绝", r.URL.Path, "Origin/Referer 同源校验失败")
		writeCodedError(w, http.StatusForbidden, "origin_invalid", "请求来源校验失败", "")
		return nil, false
	}
	ac := &authContext{User: rec.Username, UserID: rec.UserID, Name: rec.DisplayName, Role: users.RoleManager, Session: rec}
	if u, ok := s.users.Get(rec.Username); ok {
		ac.Role = u.RoleOrDefault()
		if ac.UserID == "" {
			ac.UserID = u.ID
		}
		if ac.Name == "" {
			ac.Name = u.Display()
		}
	}
	return ac, true
}

// ---------- login / logout ----------

type loginData struct {
	Error string
	Next  string
}

func (s *Server) handleLoginPage(w http.ResponseWriter, r *http.Request) {
	if _, ok := s.currentSession(r); ok {
		http.Redirect(w, r, "/browse/", http.StatusFound)
		return
	}
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	_ = s.tmpl.ExecuteTemplate(w, "login.html", loginData{Next: sanitizeNext(r.URL.Query().Get("next"))})
}

// sanitizeNext keeps post-login redirects strictly on this site.
// Only a single-leading-slash relative path is accepted; //, /\, backslashes
// in the path, control characters, percent-encoded path bypasses (%2F%2F, %5C,
// multi-encoded forms), malformed escapes in the raw input, and scheme/host
// URLs fall back to /browse/. Query strings and fragments are preserved so
// legitimate parameters (e.g. /share/?dir=a%2F%2Fb) and literal percent paths
// (e.g. /browse/DEMO-P/50%25off/) are not falsely rejected.
func sanitizeNext(next string) string {
	const fallback = "/browse/"
	if next == "" || !strings.HasPrefix(next, "/") {
		return fallback
	}
	for i := 0; i < len(next); i++ {
		b := next[i]
		if b < 0x20 || b == 0x7f {
			return fallback
		}
	}
	checkPathBytes := func(s string) bool {
		if !strings.HasPrefix(s, "/") || strings.HasPrefix(s, "//") {
			return false
		}
		for i := 0; i < len(s); i++ {
			b := s[i]
			if b < 0x20 || b == 0x7f || b == '\\' {
				return false
			}
		}
		return true
	}
	u, err := url.Parse(next)
	if err != nil || u.Scheme != "" || u.Host != "" || u.Opaque != "" || u.User != nil {
		return fallback
	}
	if !strings.HasPrefix(u.Path, "/") || strings.HasPrefix(u.Path, "//") {
		return fallback
	}
	pathPart := next
	if idx := strings.IndexAny(next, "?#"); idx >= 0 {
		pathPart = next[:idx]
	}
	if !checkPathBytes(pathPart) {
		return fallback
	}
	lowerPath := strings.ToLower(pathPart)
	if strings.Contains(lowerPath, "%2f%2f") || strings.Contains(lowerPath, "%5c") {
		return fallback
	}
	cur := pathPart
	for round := 0; round < 5; round++ {
		dec, err := url.PathUnescape(cur)
		if err != nil {
			// Literal '%' after decoding (e.g. 50%25off -> 50%off) cannot be
			// decoded further; stop instead of rejecting a valid path.
			break
		}
		if dec == cur {
			break
		}
		if !checkPathBytes(dec) {
			return fallback
		}
		cur = dec
	}
	return next
}

// unifiedLoginError is the ONE message every bad-credentials login
// failure shows (§13.2): it never reveals whether the login name
// exists. Redesign v2: the source computer no longer matters, so the
// message no longer mentions it.
func unifiedLoginError() string {
	return "登录名或密码不正确。忘记密码请联系系统管理员重置。"
}

func (s *Server) handleLogin(w http.ResponseWriter, r *http.Request) {
	ip := clientIP(r)
	if isPureIPv6(ip) {
		// §13.3 (S6): pure-IPv6 sources cannot log in at all; this
		// refusal carries its own actionable message instead of the
		// unified one — the fix is in the user's hands (use IPv4).
		s.auditOp("-", ip, "登录拒绝", "/login", "纯 IPv6 来源，登录只支持 IPv4")
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		w.WriteHeader(http.StatusForbidden)
		_ = s.tmpl.ExecuteTemplate(w, "login.html", loginData{Error: ipv6OnlyMsg})
		return
	}
	if !checkSameOrigin(r) {
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		w.WriteHeader(http.StatusForbidden)
		_ = s.tmpl.ExecuteTemplate(w, "login.html", loginData{Error: "请求来源校验失败"})
		return
	}
	if err := r.ParseForm(); err != nil {
		writePlainError(w, http.StatusBadRequest, "表单解析失败")
		return
	}
	name := r.FormValue("username")
	password := r.FormValue("password")
	next := sanitizeNext(r.FormValue("next"))

	fail := func(status int, msg string) {
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		w.WriteHeader(status)
		_ = s.tmpl.ExecuteTemplate(w, "login.html", loginData{Error: s.sanitizePublic(msg), Next: next})
	}

	// Pure-account exponential delay (§5.4): sleep it off (bounded),
	// then verify normally — a correct password is never refused by it.
	if d := s.users.LoginDelay(name, time.Now()); d > 0 {
		if d > 3*time.Second {
			d = 3 * time.Second
		}
		select {
		case <-time.After(d):
		case <-r.Context().Done():
			return
		}
	}

	res := s.users.AttemptLogin(name, password, ip,
		s.cfg.Login.MaxFailures,
		time.Duration(s.cfg.Login.LockMinutes)*time.Minute,
		time.Now())
	switch res.Outcome {
	case users.LoginLocked:
		s.auditOp(name, ip, "登录失败", "/login", "账号已锁定")
		mins := int(res.LockRemain.Minutes()) + 1
		fail(http.StatusTooManyRequests, fmt.Sprintf("登录失败次数过多，账号已锁定，请约 %d 分钟后再试（或请管理员用 userunlock 解锁）", mins))
		return
	case users.LoginOK:
		// Re-sign the session ID: destroy whatever session the request
		// carried, then issue a fresh one (§5.2 session-fixation guard).
		if c, err := r.Cookie(s.sessionCookieName()); err == nil {
			s.sessions.Destroy(c.Value)
		}
		token, _, err := s.sessions.CreateFor(res.User.Name, res.User.ID, res.User.Display(), res.User.UserVersion, ip, time.Now())
		if err != nil {
			fail(http.StatusInternalServerError, "创建会话失败: "+err.Error())
			return
		}
		s.setSessionCookie(w, token)
		s.auditOp(res.User.Name, ip, "登录成功", "/login", "成功")
		http.Redirect(w, r, next, http.StatusFound)
		return
	default:
		// BadCredentials / Disabled / IPMismatch / NoIP /
		// RateLimited — one unified message (§13.2); the audit
		// records the TRUE reason, unless the write itself is
		// rate-limited (SuppressAudit).
		if !res.SuppressAudit {
			reason := res.Reason
			if reason == "" {
				reason = "用户名或密码不正确"
			}
			s.auditOp(name, ip, "登录失败", "/login", reason)
		} else {
			// S2 (§11 M3): rate-limit-suppressed rejections are
			// aggregated per source + window into one summary line
			// instead of being written (or dropped) one by one.
			reason := res.Reason
			if reason == "" {
				reason = "用户名或密码不正确"
			}
			s.rejAgg.add(name, ip, reason, time.Now())
		}
		fail(http.StatusUnauthorized, unifiedLoginError())
		return
	}
}

// rejectAggregator implements hardening item S2 (plan-0.8.0 §11
// M3): login attempts whose audit write is suppressed by the
// per-source rate limiter are not dropped on the floor — they are
// counted PER SOURCE IP (the limiter itself is per-source) and
// flushed as ONE summary line per flush window (the cleanup tick,
// ~10 minutes, and at Close), so a flood stays visible without
// 刷屏 the audit log line by line. The summary's result text names
// the accounts involved (first three + 等）.
type rejectAggregator struct {
	mu      sync.Mutex
	pending map[string]*rejectAggEntry // key: source IP
}

type rejectAggEntry struct {
	ip, reason  string
	users       []string // distinct, in first-seen order, capped at 3
	count       int
	first, last time.Time
}

func newRejectAggregator() *rejectAggregator {
	return &rejectAggregator{pending: map[string]*rejectAggEntry{}}
}

func (a *rejectAggregator) add(user, ip, reason string, now time.Time) {
	a.mu.Lock()
	defer a.mu.Unlock()
	e := a.pending[ip]
	if e == nil {
		e = &rejectAggEntry{ip: ip, first: now}
		a.pending[ip] = e
	}
	e.count++
	e.last = now
	e.reason = reason
	seen := false
	for _, u := range e.users {
		if u == user {
			seen = true
		}
	}
	if !seen && len(e.users) < 3 {
		e.users = append(e.users, user)
	}
}

// flush writes one summary line per pending source and clears the
// window.
func (s *Server) flushRejectAgg() {
	a := s.rejAgg
	a.mu.Lock()
	entries := a.pending
	a.pending = map[string]*rejectAggEntry{}
	a.mu.Unlock()
	for _, e := range entries {
		s.auditOp("-", e.ip, "登录失败汇总", "/login",
			fmt.Sprintf("限速窗口 %s~%s 内共 %d 次被拒登录（涉及账号: %s；最后原因: %s）",
				e.first.Format("15:04:05"), e.last.Format("15:04:05"), e.count,
				strings.Join(e.users, ","), e.reason))
	}
}

func (s *Server) handleLogout(w http.ResponseWriter, r *http.Request) {
	ip := clientIP(r)
	rec, ok := s.currentSession(r)
	if ok {
		// Logout is a form POST from the browse page; its CSRF token
		// rides in the form field (§5.3).
		if err := r.ParseForm(); err == nil &&
			session.CheckCSRF(rec, r.FormValue("csrf_token")) && checkSameOrigin(r) {
			if c, err := r.Cookie(s.sessionCookieName()); err == nil {
				s.sessions.Destroy(c.Value)
			}
			s.auditOp(rec.Username, ip, "退出登录", "/logout", "成功")
		} else {
			s.auditOp(rec.Username, ip, "退出登录拒绝", "/logout", "CSRF 或来源校验失败")
		}
	}
	s.clearSessionCookie(w)
	http.Redirect(w, r, "/browse/", http.StatusFound)
}
