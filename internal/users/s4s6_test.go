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
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"golang.org/x/crypto/bcrypt"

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

func TestS4IPRemovalEvictsOnlyOutListSession(t *testing.T) {
	s, _ := openTemp(t)
	mustCreate(t, s, AccountSpec{DisplayName: "DEMO-USER-A", Login: "demo-user-a", Password: testPW, Role: RoleManager,
		IPs: []IPBinding{{Value: "198.18.0.1"}, {Value: "198.18.0.2"}}})
	m := s4Sessions(t)
	now := time.Now()
	tokA := s4Login(t, s, m, "demo-user-a", "198.18.0.1", now)
	tokB := s4Login(t, s, m, "demo-user-a", "198.18.0.2", now)
	if !s4Alive(m, s, tokA, "198.18.0.1", now) || !s4Alive(m, s, tokB, "198.18.0.2", now) {
		t.Fatal("sessions should start alive")
	}
	// Adding an IP (and a note-only state) kills nobody.
	if _, err := s.AddIP("demo-user-a", IPBinding{Value: "198.18.0.3", Note: "笔记本"}); err != nil {
		t.Fatal(err)
	}
	if !s4Alive(m, s, tokA, "198.18.0.1", now) || !s4Alive(m, s, tokB, "198.18.0.2", now) {
		t.Fatal("adding an IP killed a session (S4: it must not)")
	}
	// Removing 198.18.0.1 evicts ONLY the session logged in from it;
	// the 198.18.0.2 session survives (§13.4 graded rule).
	if _, err := s.RemoveIP("demo-user-a", "198.18.0.1"); err != nil {
		t.Fatal(err)
	}
	if s4Alive(m, s, tokA, "198.18.0.1", now) {
		t.Fatal("session from the removed IP survived")
	}
	if !s4Alive(m, s, tokB, "198.18.0.2", now) {
		t.Fatal("session from a still-listed IP died with its colleague")
	}
}

func TestS4PromotionKeepsSessionDemotionKills(t *testing.T) {
	s, _ := openTemp(t)
	mustCreate(t, s, AccountSpec{DisplayName: "DEMO-USER-B", Login: "demo-user-b", Password: testPW, Role: RoleManager,
		IPs: []IPBinding{{Value: "198.18.0.2"}}})
	// Second sysadmin so demo-user-b's later demotion passes the guard.
	mustCreate(t, s, AccountSpec{DisplayName: "管理员", Login: "admin1", Password: testPW, Role: RoleAdmin,
		IPs: []IPBinding{{Value: "198.18.0.1"}}})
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
	mustCreate(t, s, AccountSpec{DisplayName: "DEMO-USER-A", Login: "demo-user-a", Password: testPW, Role: RoleManager,
		IPs: []IPBinding{{Value: "198.18.0.1"}, {Value: "198.18.0.2"}}})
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
	mustCreate(t, s, AccountSpec{DisplayName: "DEMO-USER-A", Login: "demo-user-a", Password: testPW, Role: RoleManager,
		IPs: []IPBinding{{Value: "198.18.0.1"}}})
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

func TestS6IPv6BindingsRejected(t *testing.T) {
	s, _ := openTemp(t)
	// Every entry point funnels into ParseBinding via
	// ValidateBindings: creation, whole-list save and single add
	// must all refuse pure IPv6 with the Chinese S6 reason.
	for _, v := range []string{"2001:db8::1", "2001:db8::1/128", "2001:db8::/64"} {
		_, err := s.CreateAccount(AccountSpec{DisplayName: "DEMO-USER-B", Login: "demo-user-b", Password: testPW, Role: RoleManager,
			IPs: []IPBinding{{Value: v}}}, 10)
		if !errors.Is(err, ErrIPInvalid) || !strings.Contains(err.Error(), "IPv6") {
			t.Fatalf("CreateAccount with %s err = %v", v, err)
		}
	}
	mustCreate(t, s, AccountSpec{DisplayName: "DEMO-USER-A", Login: "demo-user-a", Password: testPW, Role: RoleManager,
		IPs: []IPBinding{{Value: "198.18.0.1"}}})
	if _, err := s.SetAllowedIPs("demo-user-a", []IPBinding{{Value: "2001:db8::9"}}); !errors.Is(err, ErrIPInvalid) {
		t.Fatalf("SetAllowedIPs IPv6 err = %v", err)
	}
	if _, err := s.AddIP("demo-user-a", IPBinding{Value: "2001:db8::9"}); !errors.Is(err, ErrIPInvalid) {
		t.Fatalf("AddIP IPv6 err = %v", err)
	}
	// The refused edits left the stored list untouched.
	u, _ := s.Get("demo-user-a")
	if len(u.AllowedIPs) != 1 || u.AllowedIPs[0].Value != "198.18.0.1" {
		t.Fatalf("bindings after refused IPv6 edits = %+v", u.AllowedIPs)
	}
}

func TestS6MappedBindingFoldsToIPv4(t *testing.T) {
	s, _ := openTemp(t)
	// §13.3: the ::ffff: spelling binds as plain IPv4, in canonical
	// stored form, and participates in IPv4 uniqueness.
	mustCreate(t, s, AccountSpec{DisplayName: "DEMO-USER-A", Login: "demo-user-a", Password: testPW, Role: RoleManager,
		IPs: []IPBinding{{Value: "::ffff:198.18.0.7"}}})
	u, _ := s.Get("demo-user-a")
	if len(u.AllowedIPs) != 1 || u.AllowedIPs[0].Value != "198.18.0.7" {
		t.Fatalf("mapped binding stored as %+v", u.AllowedIPs)
	}
	_, err := s.CreateAccount(AccountSpec{DisplayName: "DEMO-USER-B", Login: "demo-user-b", Password: testPW, Role: RoleManager,
		IPs: []IPBinding{{Value: "198.18.0.7"}}}, 10)
	if !errors.Is(err, ErrIPConflict) {
		t.Fatalf("plain-IPv4 twin of a mapped binding err = %v", err)
	}
	// And the mapped source logs in (also covered end-to-end by
	// TestM25MappedIPv4Login).
	if r := s.AttemptLogin("demo-user-a", testPW, "::ffff:198.18.0.7", 5, time.Minute, time.Now()); r.Outcome != LoginOK {
		t.Fatalf("mapped login = %v (%s)", r.Outcome, r.Reason)
	}
}

func TestS6LegacyIPv6BindingIsInert(t *testing.T) {
	// A users.json written before S6 (or by hand) can still contain
	// an IPv6 binding: it must behave as if it were not bindable at
	// all — it matches nothing, so the account cannot log in through
	// it (§13.3: 既有 IPv6 绑定按不可绑定处理）. The field has no
	// real IPv6 bindings, so nothing needs migrating.
	dir := t.TempDir()
	hash, err := bcrypt.GenerateFromPassword([]byte(testPW), BcryptCost)
	if err != nil {
		t.Fatal(err)
	}
	data, _ := json.Marshal(map[string]any{
		"version": 2,
		"users": []map[string]any{{
			"name": "legacy6", "password_hash": string(hash), "user_version": 1,
			"id": "ulegacy6", "display_name": "旧数据", "role": "manager",
			"allowed_ips": []map[string]any{{"value": "2001:db8::1"}},
		}},
	})
	path := filepath.Join(dir, "users.json")
	if err := os.WriteFile(path, data, 0o600); err != nil {
		t.Fatal(err)
	}
	s, err := Open(path)
	if err != nil {
		t.Fatal(err)
	}
	u, ok := s.Get("legacy6")
	if !ok {
		t.Fatal("legacy account missing")
	}
	if u.IPAllowedFor("2001:db8::1") {
		t.Fatal("legacy IPv6 binding still matches its own address")
	}
	if r := s.AttemptLogin("legacy6", testPW, "2001:db8::1", 5, time.Minute, time.Now()); r.Outcome == LoginOK {
		t.Fatal("login succeeded through a legacy IPv6 binding")
	}
}
