package web

// F5 audit viewer (0.8.2): a read-only admin page over
// the operation log (§8.3, internal/audit). The reader never
// writes to the log files it reads; the view itself IS audited
// ("审计查看") so a privileged read leaves a trace — the audit
// line is written after the read, so it never appears in the
// page it describes.
//
// Query 口径 (S8-2 — replaces the
// pre-0.8.2 limit-truncation semantics): default window is the
// last 7 days; one query spans at most 90 days (audit.MaxRange,
// beyond → 400 audit_range_too_long); results are paged at
// audit.DefaultPageSize rows per page via "page" (1-based), with
// "total" reporting the full match count. Filters: user (login
// or display name), action and object keyword substrings.

import (
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"time"

	"version-relay/internal/audit"
)

type auditListReq struct {
	// From / To are RFC3339 timestamps. Missing bounds default
	// per the S8-2 window rules in handleAdminAuditList.
	From   string `json:"from"`
	To     string `json:"to"`
	User   string `json:"user"`   // substring, login or display name
	Action string `json:"action"` // substring
	Object string `json:"object"` // substring, object/path keyword
	Page   int    `json:"page"`   // 1-based; 0/absent = first page
}

func (s *Server) handleAdminAuditList(w http.ResponseWriter, r *http.Request) {
	// permAdmin: guardAdmin — guardWrite plus the sysadmin role.
	// (The route registry is declarative only; the handler itself
	// enforces the role, like every other admin endpoint.)
	ac, ok := s.guardAdmin(w, r)
	if !ok {
		return
	}
	var req auditListReq
	if err := json.NewDecoder(io.LimitReader(r.Body, 1<<20)).Decode(&req); err != nil {
		writeJSONError(w, http.StatusBadRequest, "请求体不是合法 JSON")
		return
	}
	now := time.Now()
	from, to := now.Add(-audit.DefaultRange), now
	if req.From != "" {
		v, err := time.Parse(time.RFC3339, req.From)
		if err != nil {
			writeJSONError(w, http.StatusBadRequest, "from 不是合法时间（RFC3339）")
			return
		}
		from = v
	}
	if req.To != "" {
		v, err := time.Parse(time.RFC3339, req.To)
		if err != nil {
			writeJSONError(w, http.StatusBadRequest, "to 不是合法时间（RFC3339）")
			return
		}
		to = v
	}
	if req.From == "" && req.To != "" {
		// Only an upper bound: the default 7-day window ends there.
		from = to.Add(-audit.DefaultRange)
	}
	if to.Before(from) {
		writeCodedError(w, http.StatusBadRequest, "bad_request", "时间范围不合法：to 早于 from", "")
		return
	}
	if to.Sub(from) > audit.MaxRange {
		writeCodedError(w, http.StatusBadRequest, "audit_range_too_long",
			"查询范围超过最长 90 天，请缩小范围后分段查询",
			fmt.Sprintf("本次范围 %.1f 天", to.Sub(from).Hours()/24))
		return
	}
	page := req.Page
	if page <= 0 {
		page = 1
	}
	f := audit.Filter{
		From: from, To: to,
		User: req.User, Action: req.Action, Object: req.Object,
		Page: page,
	}
	entries, total, err := audit.ReadEntries(s.auditDir, f)
	if err != nil {
		writeJSONError(w, http.StatusInternalServerError, err.Error())
		return
	}
	s.auditOp(ac.User, clientIP(r), "审计查看", "-", fmt.Sprintf("共 %d 条，返回第 %d 页 %d 条", total, page, len(entries)))
	writeJSON(w, http.StatusOK, map[string]any{
		"entries":   entries,
		"total":     total,
		"page":      page,
		"page_size": audit.DefaultPageSize,
		"truncated": page*audit.DefaultPageSize < total,
	})
}
