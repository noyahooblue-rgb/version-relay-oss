package users

// M2.5 review evidence: P1 (a second process — the CLI —
// disabling an account is picked up by the service process through
// the mtime reload, and live sessions die), P2 (a flood of failures
// from a non-listed IP touches neither the victim's live session nor
// its user_version), P5 (immutable IDs are never reused across a
// delete + create cycle).

import (
	"path/filepath"
	"testing"
	"time"

	"version-relay/internal/session"
)

// storeUserCheck mirrors the web layer's session freshness check
// (internal/web auth.go userCheck): the account must exist, be
// enabled, match the session's immutable ID, still allow the
// user_version is what the session is compared against.
func storeUserCheck(s *Store) session.UserCheck {
	return func(userID, username, sessionIP string) (int, bool) {
		u, ok := s.Get(username)
		if !ok || u.Disabled {
			return 0, false
		}
		if userID != "" && u.ID != userID {
			return 0, false
		}
		return u.UserVersion, true
	}
}

func TestM25CrossProcessDisableKillsSession(t *testing.T) {
	path := filepath.Join(t.TempDir(), "users.json")
	// Store A is the long-running service process.
	svc, err := Open(path)
	if err != nil {
		t.Fatal(err)
	}
	mustCreate(t, svc, AccountSpec{DisplayName: "DEMO-USER-A", Login: "demo-user-a", Password: testPW, Role: RoleManager})
	u, _ := svc.Get("demo-user-a")

	sessions, err := session.New(filepath.Join(t.TempDir(), "sessions.json"), time.Hour, time.Hour)
	if err != nil {
		t.Fatal(err)
	}
	now := time.Now()
	token, _, err := sessions.CreateFor("demo-user-a", u.ID, u.Display(), u.UserVersion, "198.18.0.1", now)
	if err != nil {
		t.Fatal(err)
	}
	check := storeUserCheck(svc)
	if _, ok := sessions.Validate(token, "198.18.0.1", true, now, check); !ok {
		t.Fatal("session invalid before the CLI action")
	}

	// Store B is a second process (the `user` CLI) opening the same
	// account file; it disables the account.
	cli, err := Open(path)
	if err != nil {
		t.Fatal(err)
	}
	if err := cli.SetDisabled("demo-user-a", true); err != nil {
		t.Fatal(err)
	}

	// Store A has no in-process signal: it must notice through the
	// file (mtime/size reload on Get, §5.1) and the session must die.
	if _, ok := sessions.Validate(token, "198.18.0.1", true, now, check); ok {
		t.Fatal("session survived a disable performed by another process")
	}
}

func TestM25ForeignFloodLeavesSessionAndVersion(t *testing.T) {
	s, _ := openTemp(t)
	mustCreate(t, s, AccountSpec{DisplayName: "DEMO-USER-A", Login: "demo-user-a", Password: testPW, Role: RoleManager})
	now := time.Now()
	// The victim logs in from the bound IP and holds a live session.
	res := s.AttemptLogin("demo-user-a", testPW, "198.18.0.1", 5, time.Minute, now)
	if res.Outcome != LoginOK {
		t.Fatalf("victim login = %v", res.Outcome)
	}
	sessions, err := session.New(filepath.Join(t.TempDir(), "sessions.json"), time.Hour, time.Hour)
	if err != nil {
		t.Fatal(err)
	}
	token, _, err := sessions.CreateFor("demo-user-a", res.User.ID, res.User.Display(), res.User.UserVersion, "198.18.0.1", now)
	if err != nil {
		t.Fatal(err)
	}
	// Twenty failed attempts against the same login name from
	// another IP with wrong passwords. Since redesign v2 there is no
	// IP gate, so they hit the password check and the (IP + account)
	// lock / source rate limiter — none may succeed.
	for i := 0; i < 20; i++ {
		if r := s.AttemptLogin("demo-user-a", "bad-password", "198.18.0.2", 5, time.Minute, now); r.Outcome == LoginOK {
			t.Fatalf("flood attempt %d logged in", i)
		}
	}
	// The live session still validates and the account's
	// user_version never moved.
	if _, ok := sessions.Validate(token, "198.18.0.1", true, now, storeUserCheck(s)); !ok {
		t.Fatal("victim session died from a foreign-IP flood")
	}
	u, _ := s.Get("demo-user-a")
	if u.UserVersion != res.User.UserVersion {
		t.Fatalf("user_version moved: %d → %d", res.User.UserVersion, u.UserVersion)
	}
	// The flood locked only (foreign IP + account): the victim can
	// still log in from their own computer.
	if r := s.AttemptLogin("demo-user-a", testPW, "198.18.0.1", 5, time.Minute, now); r.Outcome != LoginOK {
		t.Fatalf("victim locked out by a foreign flood: %v (%s)", r.Outcome, r.Reason)
	}
}

func TestM25IDsNeverReused(t *testing.T) {
	s, _ := openTemp(t)
	mustCreate(t, s, AccountSpec{DisplayName: "甲", Login: "usera", Password: testPW, Role: RoleManager})
	a, _ := s.Get("usera")
	if a.ID == "" {
		t.Fatal("account A has no immutable ID")
	}
	if err := s.Delete("usera"); err != nil {
		t.Fatal(err)
	}
	// A brand-new account under a different login name must receive
	// a fresh immutable ID, never A's recycled one (§13.4: sessions
	// bind the ID, so reuse would resurrect dead sessions).
	mustCreate(t, s, AccountSpec{DisplayName: "乙", Login: "userb", Password: testPW, Role: RoleManager})
	b, _ := s.Get("userb")
	if b.ID == "" || b.ID == a.ID {
		t.Fatalf("ID reused across delete+create: A=%q B=%q", a.ID, b.ID)
	}
}
