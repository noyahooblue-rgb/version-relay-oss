package web

// M5 walk-fix item 6: the admin list must carry locked_until
// for a locked account (the 「已锁定」 capsule stays text-only
// in the UI; the expiry is hover detail — UI v2 fix 2), and
// must omit it for accounts that are not locked.

import (
	"encoding/json"
	"net/http"
	"testing"
	"time"

	"version-relay/internal/users"
)

func TestM5AdminViewLockedUntil(t *testing.T) {
	srv, _ := newM25Server(t)
	now := time.Now()
	// Lock worker1: maxFailures bad logins from inside its
	// bound range (192.0.2.0/24).
	for i := 0; i < 3; i++ {
		r := srv.Users().AttemptLogin(m25WorkerLogin, "wrong-password", "192.0.2.55", 3, 15*time.Minute, now)
		if r.Outcome == users.LoginLocked {
			break
		}
	}
	if r := srv.Users().AttemptLogin(m25WorkerLogin, m25WorkerPass, "192.0.2.55", 3, 15*time.Minute, now); r.Outcome != users.LoginLocked {
		t.Fatalf("worker should be locked, got %v", r.Outcome)
	}

	ac, acsrf := loginAsM25(t, srv, m25AdminLogin, m25AdminPass)
	rec := adminCall(t, srv, "/api/admin/users/list", `{}`, ac, acsrf)
	if rec.Code != http.StatusOK {
		t.Fatalf("admin list = %d: %s", rec.Code, rec.Body.String())
	}
	var body struct {
		Users []adminUserView `json:"users"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &body); err != nil {
		t.Fatal(err)
	}
	var worker, admin *adminUserView
	for i := range body.Users {
		switch body.Users[i].Login {
		case m25WorkerLogin:
			worker = &body.Users[i]
		case m25AdminLogin:
			admin = &body.Users[i]
		}
	}
	if worker == nil || admin == nil {
		t.Fatalf("list missing accounts: %+v", body.Users)
	}
	if worker.Status != "已锁定" {
		t.Fatalf("worker status = %q, want 已锁定", worker.Status)
	}
	if worker.LockedUntil == nil {
		t.Fatal("locked account view lacks locked_until")
	}
	if worker.LockedUntil.Before(now) || worker.LockedUntil.After(now.Add(16*time.Minute)) {
		t.Fatalf("locked_until = %v, want within (now, now+16m]", worker.LockedUntil)
	}
	if admin.LockedUntil != nil {
		t.Fatalf("unlocked admin view carries locked_until = %v", admin.LockedUntil)
	}
	// The raw JSON must omit the field entirely for the
	// unlocked account (omitempty), so the frontend can tell
	// "not locked" from a zero time.
	var raw struct {
		Users []map[string]any `json:"users"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &raw); err != nil {
		t.Fatal(err)
	}
	for _, m := range raw.Users {
		if m["login"] == m25AdminLogin {
			if _, ok := m["locked_until"]; ok {
				t.Fatal("raw JSON for unlocked account contains locked_until")
			}
		}
	}
}
