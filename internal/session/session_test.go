package session

import (
	"path/filepath"
	"testing"
	"time"
)

func newMgr(t *testing.T, ttl, idle time.Duration) (*Manager, string) {
	t.Helper()
	path := filepath.Join(t.TempDir(), "sessions.json")
	m, err := New(path, ttl, idle)
	if err != nil {
		t.Fatal(err)
	}
	return m, path
}

func checkV(v int) UserCheck {
	return func(string, string, string) (int, bool) { return v, true }
}

func TestCreateValidateDestroy(t *testing.T) {
	m, _ := newMgr(t, 12*time.Hour, 2*time.Hour)
	now := time.Now()
	token, rec, err := m.Create("alice", 3, "198.18.0.1", now)
	if err != nil {
		t.Fatal(err)
	}
	if token == rec.IDHash || len(token) < 32 {
		t.Fatal("token must be random material, not its stored hash")
	}
	got, ok := m.Validate(token, "198.18.0.1", true, now, checkV(3))
	if !ok || got.Username != "alice" {
		t.Fatalf("validate = %+v, %v", got, ok)
	}
	if !CheckCSRF(got, got.CSRFToken) || CheckCSRF(got, "wrong") || CheckCSRF(got, "") {
		t.Fatal("CSRF check broken")
	}
	m.Destroy(token)
	if _, ok := m.Validate(token, "198.18.0.1", true, now, checkV(3)); ok {
		t.Fatal("destroyed session still valid")
	}
}

func TestValidateGuards(t *testing.T) {
	m, _ := newMgr(t, time.Hour, 10*time.Minute)
	now := time.Now()
	token, _, err := m.Create("bob", 1, "198.18.0.1", now)
	if err != nil {
		t.Fatal(err)
	}
	// IP binding: a different source IP kills the session.
	if _, ok := m.Validate(token, "198.18.0.2", true, now, checkV(1)); ok {
		t.Fatal("session accepted from a different IP")
	}
	if _, ok := m.Validate(token, "198.18.0.1", true, now, checkV(1)); ok {
		t.Fatal("IP-killed session resurrected")
	}
	// With binding off, other IPs pass.
	token2, _, _ := m.Create("bob", 1, "198.18.0.1", now)
	if _, ok := m.Validate(token2, "198.18.0.2", false, now, checkV(1)); !ok {
		t.Fatal("unbound session rejected from another IP")
	}
	// user_version moved on (password change / disable): invalid.
	token3, _, _ := m.Create("bob", 1, "198.18.0.1", now)
	if _, ok := m.Validate(token3, "198.18.0.1", true, now, checkV(2)); ok {
		t.Fatal("session survived a user_version bump")
	}
	// Account gone or disabled: invalid.
	token4, _, _ := m.Create("bob", 1, "198.18.0.1", now)
	gone := func(string, string, string) (int, bool) { return 0, false }
	if _, ok := m.Validate(token4, "198.18.0.1", true, now, gone); ok {
		t.Fatal("session survived account removal")
	}
}

func TestExpiryAndPersistence(t *testing.T) {
	m, path := newMgr(t, time.Hour, 10*time.Minute)
	now := time.Now()
	tokIdle, _, _ := m.Create("carol", 1, "198.18.0.1", now)
	if _, ok := m.Validate(tokIdle, "198.18.0.1", true, now.Add(11*time.Minute), checkV(1)); ok {
		t.Fatal("idle-expired session accepted")
	}
	tokAbs, _, _ := m.Create("carol", 1, "198.18.0.1", now)
	// Stay active (each touch inside the 10-minute idle window) but
	// cross the 1-hour absolute TTL.
	for step := 1; step <= 6; step++ {
		at := now.Add(time.Duration(step*9) * time.Minute)
		if _, ok := m.Validate(tokAbs, "198.18.0.1", true, at, checkV(1)); !ok {
			t.Fatalf("active session died at +%dmin, before TTL", step*9)
		}
	}
	if _, ok := m.Validate(tokAbs, "198.18.0.1", true, now.Add(61*time.Minute), checkV(1)); ok {
		t.Fatal("session accepted past absolute TTL")
	}
	// Persistence: a fresh Manager over the same file still knows the
	// session (service restart must not log users out, §5.2).
	tokKeep, rec, _ := m.Create("dave", 5, "198.18.0.7", now)
	_ = rec
	m2, err := New(path, time.Hour, 10*time.Minute)
	if err != nil {
		t.Fatal(err)
	}
	if _, ok := m2.Validate(tokKeep, "198.18.0.7", true, now, checkV(5)); !ok {
		t.Fatal("session lost across manager reload")
	}
	// The file must not contain the raw token.
	if _, ok := m2.byHash[tokKeep]; ok {
		t.Fatal("raw token used as storage key")
	}
}
