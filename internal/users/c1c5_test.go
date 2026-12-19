package users

// S4/S6 incremental-confirmation conditions, store/session
// level (the C1 endpoint test lives in internal/web):
//   C2 — the self-service password change sequence (bump → racing
//        requests → CAS re-stamp) keeps the current session.
//   C3 — empty or inert-only IP lists reject live sessions; status
//        and the last-admin guard count only USABLE bindings; the
//        transition flag is read live; a second process removing
//        every IP kills sessions through the live re-check (no
//        version bump involved).
//   C4 — an IP-evicted session is truly deleted: re-adding the IP
//        does not resurrect it.
//   C5 — mapped-range prefix floor after folding; a session created
//        from a ::ffff: source stores the canonical IPv4 login IP
//        and is evicted with its IPv4 binding.

import (
	"encoding/json"
	"os"
	"path/filepath"
	"sync"
	"testing"
	"time"

	"golang.org/x/crypto/bcrypt"
)

// writeUsersFile hand-writes a v2 users.json (legacy data shapes the
// public API can no longer produce: inert IPv6 bindings, transition
// flags).
func writeUsersFile(t *testing.T, users []map[string]any) string {
	t.Helper()
	hash, err := bcrypt.GenerateFromPassword([]byte(testPW), BcryptCost)
	if err != nil {
		t.Fatal(err)
	}
	for _, u := range users {
		u["password_hash"] = string(hash)
		if _, ok := u["user_version"]; !ok {
			u["user_version"] = 1
		}
	}
	data, err := json.Marshal(map[string]any{"version": 2, "users": users})
	if err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(t.TempDir(), "users.json")
	if err := os.WriteFile(path, data, 0o600); err != nil {
		t.Fatal(err)
	}
	return path
}

func TestC2RestampRaceKeepsCurrentSession(t *testing.T) {
	s, _ := openTemp(t)
	mustCreate(t, s, AccountSpec{DisplayName: "DEMO-USER-A", Login: "demo-user-a", Password: testPW, Role: RoleManager})
	m := s4Sessions(t)
	now := time.Now()
	tok := s4Login(t, s, m, "demo-user-a", "198.18.0.1", now)  // the changing session
	tok2 := s4Login(t, s, m, "demo-user-a", "198.18.0.1", now) // another session of the same account
	before, _ := s.Get("demo-user-a")

	// The handler sequence (internal/web handleAccountPassword): the
	// current password was verified, now SetPassword bumps the
	// version. Until the re-stamp lands, the current session sits in
	// the mismatch window.
	if err := s.SetPassword("demo-user-a", "self-new-pass-1", 10); err != nil {
		t.Fatal(err)
	}
	// Ten concurrent requests from the SAME session race the window:
	// every one is rejected, none may destroy the record.
	var wg sync.WaitGroup
	oks := make([]bool, 10)
	for i := range oks {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			_, oks[i] = m.Validate(tok, "198.18.0.1", true, now, storeUserCheck(s))
		}(i)
	}
	wg.Wait()
	for i, ok := range oks {
		if ok {
			t.Fatalf("racing request %d validated inside the bump window", i)
		}
	}
	// The re-stamp (CAS from the validated version) still lands…
	after, _ := s.Get("demo-user-a")
	if !m.Restamp(tok, before.UserVersion, after.UserVersion) {
		t.Fatal("re-stamp failed — racing requests destroyed the current session (C2)")
	}
	// …and after the change completes the current session is valid.
	if !s4Alive(m, s, tok, "198.18.0.1", now) {
		t.Fatal("current session dead after the self password change completed")
	}
	// The other session was never re-stamped: permanently invalid.
	if s4Alive(m, s, tok2, "198.18.0.1", now) || s4Alive(m, s, tok2, "198.18.0.1", now) {
		t.Fatal("the account's other session survived the self password change")
	}
}

func TestC5MappedSessionIPCanonical(t *testing.T) {
	s, _ := openTemp(t)
	mustCreate(t, s, AccountSpec{DisplayName: "DEMO-USER-A", Login: "demo-user-a", Password: testPW, Role: RoleManager})
	m := s4Sessions(t)
	now := time.Now()
	u, _ := s.Get("demo-user-a")
	// The peer presented itself in mapped form; the stored login IP
	// must be the folded canonical IPv4 (C5②).
	token, rec, err := m.CreateFor("demo-user-a", u.ID, u.Display(), u.UserVersion, "::ffff:198.18.0.1", now)
	if err != nil {
		t.Fatal(err)
	}
	if rec.IP != "198.18.0.1" {
		t.Fatalf("stored login IP = %q, want canonical 198.18.0.1", rec.IP)
	}
	// Either spelling validates while the binding exists.
	if _, ok := m.Validate(token, "::ffff:198.18.0.1", true, now, storeUserCheck(s)); !ok {
		t.Fatal("mapped-spelling request rejected")
	}
	if _, ok := m.Validate(token, "198.18.0.1", true, now, storeUserCheck(s)); !ok {
		t.Fatal("plain-spelling request rejected")
	}
}
