package users

// plan-0.8.0 §13.10 additions for S4/S6:
//   S4 — graded session invalidation (§13.4): demotion / rename /
//        disable / administrator password reset kill sessions;
//        promotion and IP additions do not; an IP removal evicts
//        only the sessions whose login IP left the list.
//   S6 — IPv6 narrowing (§13.3): bindings are IPv4-only (the
//        ::ffff: mapped form folds to IPv4); legacy stored IPv6
//        bindings are inert ("不可绑定").
//
// Session assertions run a real session.Manager against
// storeUserCheck — the mirror of the web layer's userCheck.

import (
	"path/filepath"
	"testing"
	"time"

	"version-relay/internal/session"
)

func s4Sessions(t *testing.T) *session.Manager {
	t.Helper()
	m, err := session.New(filepath.Join(t.TempDir(), "sessions.json"), time.Hour, time.Hour)
	if err != nil {
		t.Fatal(err)
	}
	return m
}

func s4Login(t *testing.T, s *Store, m *session.Manager, login, ip string, now time.Time) string {
	t.Helper()
	res := s.AttemptLogin(login, testPW, ip, 5, time.Minute, now)
	if res.Outcome != LoginOK {
		t.Fatalf("login %s from %s = %v (%s)", login, ip, res.Outcome, res.Reason)
	}
	token, _, err := m.CreateFor(login, res.User.ID, res.User.Display(), res.User.UserVersion, ip, now)
	if err != nil {
		t.Fatal(err)
	}
	return token
}

func s4Alive(m *session.Manager, s *Store, token, ip string, now time.Time) bool {
	_, ok := m.Validate(token, ip, true, now, storeUserCheck(s))
	return ok
}

func TestS4PromotionKeepsSessionDemotionKills(t *testing.T) {
	s, _ := openTemp(t)
	mustCreate(t, s, AccountSpec{DisplayName: "DEMO-USER-B", Login: "demo-user-b", Password: testPW, Role: RoleManager})
	// Second sysadmin so demo-user-b's later demotion passes the guard.
	mustCreate(t, s, AccountSpec{DisplayName: "管理员", Login: "admin1", Password: testPW, Role: RoleAdmin})
	m := s4Sessions(t)
	now := time.Now()
	tok := s4Login(t, s, m, "demo-user-b", "198.18.0.2", now)
	if err := s.SetRole("demo-user-b", RoleAdmin); err != nil {
		t.Fatal(err)
	}
	if !s4Alive(m, s, tok, "198.18.0.2", now) {
		t.Fatal("promotion killed the session (S4: it must not)")
	}
	if err := s.SetRole("demo-user-b", RoleManager); err != nil {
		t.Fatal(err)
	}
	if s4Alive(m, s, tok, "198.18.0.2", now) {
		t.Fatal("demotion left the session alive (S4: it must die)")
	}
}

func TestS4AdminPasswordResetKillsAllSessions(t *testing.T) {
	s, _ := openTemp(t)
	mustCreate(t, s, AccountSpec{DisplayName: "DEMO-USER-A", Login: "demo-user-a", Password: testPW, Role: RoleManager})
	m := s4Sessions(t)
	now := time.Now()
	tokA := s4Login(t, s, m, "demo-user-a", "198.18.0.1", now)
	tokB := s4Login(t, s, m, "demo-user-a", "198.18.0.2", now)
	// SetPassword is the store path behind BOTH the admin reset
	// endpoint and the CLI — the §13.4 kill-all tier.
	if err := s.SetPassword("demo-user-a", "reset-by-admin-1", 10); err != nil {
		t.Fatal(err)
	}
	if s4Alive(m, s, tokA, "198.18.0.1", now) || s4Alive(m, s, tokB, "198.18.0.2", now) {
		t.Fatal("a session survived an administrator password reset")
	}
}

func TestS4RenameKillsSession(t *testing.T) {
	s, _ := openTemp(t)
	mustCreate(t, s, AccountSpec{DisplayName: "DEMO-USER-A", Login: "demo-user-a", Password: testPW, Role: RoleManager})
	m := s4Sessions(t)
	now := time.Now()
	tok := s4Login(t, s, m, "demo-user-a", "198.18.0.1", now)
	if err := s.SetDisplayName("demo-user-a", "DEMO-USER-A丰"); err != nil {
		t.Fatal(err)
	}
	if s4Alive(m, s, tok, "198.18.0.1", now) {
		t.Fatal("rename left the session alive (§13.4 kill-all tier)")
	}
}
