// M5 page shells: the 版本管理员 page, the 空间管理 page and
// (0.8.2 F5) the 审计日志 page are single-page shells rendered
// server-side (identity + CSRF only); all data flows through the
// JSON APIs, which enforce the real permissions (§13.5.1). A
// non-admin opening an admin page gets the shell with an
// explanatory notice — the page route itself is session-level in
// the registry, the data routes are admin-level.
package web

import (
	"fmt"
	"net/http"
	"strings"
	"unicode"

	"version-relay/internal/users"
)

// pageChrome is the shared template data for the M5 pages and the
// top bar: who is logged in (display name first, §13.4), whether
// they are a sysadmin, and the storage hint for the top bar.
type pageChrome struct {
	Version     string
	LoggedIn    bool
	Username    string // login name
	DisplayName string // 姓名 (main display)
	Initial     string // first rune of DisplayName, for the avatar
	IsAdmin     bool
	CSRFToken   string
	MyIP        string
	// Top-bar storage hint (logged-in pages): a short text plus a
	// warning flag driven by the §14 alert level, the low-space
	// flag and the disk-probe failure flag.
	SpaceHint     string
	SpaceHintWarn bool
	// F8 top-bar capsule (§7.1, 0.8.2 UI g2 CR-D route (a)): the
	// number of 0.7.0 transition accounts still uncleaned, counted
	// from the same users store and Transition flag the admin
	// list's transition_count uses. Only computed for sysadmins;
	// 0 hides the capsule.
	TransitionCount int
}

func (s *Server) chrome(r *http.Request) pageChrome {
	c := pageChrome{Version: s.version, MyIP: clientIP(r)}
	rec, ok := s.currentSession(r)
	if !ok {
		return c
	}
	c.LoggedIn = true
	c.Username = rec.Username
	c.CSRFToken = rec.CSRFToken
	c.DisplayName = rec.Username
	if u, ok := s.users.GetByID(rec.UserID); ok && u != nil {
		// §13.9 position 1: the top bar's main display is the
		// person's NAME — u.Display() (DisplayName, falling back
		// to the login name when no name is set). u.Name is the
		// LOGIN name: it belongs in c.Username only (the menu's
		// account line and the __VR_JFROG__ initiator comparison),
		// never in the display field. (0.8.2 defect fix: this code
		// previously copied u.Name into DisplayName, so after an
		// admin renamed an account the chip kept showing the
		// login while every other §13.9 position showed the name.)
		c.DisplayName = u.Display()
		c.IsAdmin = u.Role == users.RoleAdmin
	}
	// The avatar initial is the display name's first rune. It is
	// computed HERE, inline: the previous code computed it in a
	// deferred closure, which never reached the caller — with an
	// unnamed return value, `return c` copies the struct BEFORE
	// deferred functions run, so the chip's avatar rendered empty
	// all along (second latent defect of this function, found by
	// the 0.8.2 defect-fix batch's N-01 test). The name is
	// trimmed first and an ASCII letter uppercased, matching the
	// prototype's avatar rendering (backend walkthrough
	// suggestion 1); ToUpper is a no-op for CJK runes.
	for _, r := range strings.TrimSpace(c.DisplayName) {
		c.Initial = string(unicode.ToUpper(r))
		break
	}
	if c.IsAdmin {
		for _, u := range s.users.List() {
			if u.Transition {
				c.TransitionCount++
			}
		}
	}
	nums := s.space.Numbers()
	if nums.LimitSet && nums.Limit > 0 {
		c.SpaceHint = fmt.Sprintf("已用 %s / %s", humanSize(nums.Used), humanSize(nums.Limit))
	} else {
		c.SpaceHint = fmt.Sprintf("已用 %s（未设上限）", humanSize(nums.Used))
	}
	_, lowSpace, diskUnknown := s.space.DiskStatus()
	c.SpaceHintWarn = s.space.Alert() != "" || lowSpace || diskUnknown
	return c
}

// handleAdminPage serves GET /admin/users (the 版本管理员 page).
func (s *Server) handleAdminPage(w http.ResponseWriter, r *http.Request) {
	if _, ok := s.currentSession(r); !ok {
		http.Redirect(w, r, "/login?next=/admin/users", http.StatusFound)
		return
	}
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	if err := s.tmpl.ExecuteTemplate(w, "admin.html", s.chrome(r)); err != nil {
		fmt.Fprintf(w, "渲染管理员页失败: %s\n", s.sanitizePublic(err.Error()))
	}
}

// handleAuditPage serves GET /admin/audit (the F5 审计日志 page
// shell, contract §8). Same shell pattern as /admin/users: the
// route only requires a session; the data route
// (POST /api/admin/audit/list) is sysadmin-only, and the page
// itself shows non-admins an explanatory notice. The shell was
// registered by ahead of the 0.8.2 UI batch; the template
// body is delivered with UI group 1.
func (s *Server) handleAuditPage(w http.ResponseWriter, r *http.Request) {
	if _, ok := s.currentSession(r); !ok {
		http.Redirect(w, r, "/login?next=/admin/audit", http.StatusFound)
		return
	}
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	if err := s.tmpl.ExecuteTemplate(w, "audit.html", s.chrome(r)); err != nil {
		fmt.Fprintf(w, "渲染审计页失败: %s\n", s.sanitizePublic(err.Error()))
	}
}

// handleSpacePage serves GET /settings/space (the 空间管理 page).
func (s *Server) handleSpacePage(w http.ResponseWriter, r *http.Request) {
	if _, ok := s.currentSession(r); !ok {
		http.Redirect(w, r, "/login?next=/settings/space", http.StatusFound)
		return
	}
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	if err := s.tmpl.ExecuteTemplate(w, "space.html", s.chrome(r)); err != nil {
		fmt.Fprintf(w, "渲染空间管理页失败: %s\n", s.sanitizePublic(err.Error()))
	}
}
