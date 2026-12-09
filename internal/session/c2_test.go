package session

// C2 (S4/S6 incremental-confirmation condition): a pure
// user_version mismatch rejects the request WITHOUT deleting the
// record — the self-service password change bumps the version and
// then re-stamps its own session, and a request racing that window
// must not destroy the record first. Restamp is a compare-and-set.

import (
	"testing"
	"time"
)

func TestC2VersionMismatchRejectsWithoutDeleting(t *testing.T) {
	m, _ := newMgr(t, time.Hour, 10*time.Minute)
	now := time.Now()
	token, _, err := m.Create("bob", 1, "198.18.0.1", now)
	if err != nil {
		t.Fatal(err)
	}
	// The store has moved to version 2 (e.g. a password change whose
	// re-stamp has not landed yet): the request is rejected…
	if _, ok := m.Validate(token, "198.18.0.1", true, now, checkV(2)); ok {
		t.Fatal("session validated against a moved-on user_version")
	}
	// …but the record must still be there: once the version lines up
	// again (the re-stamp), the same session validates.
	if _, ok := m.Validate(token, "198.18.0.1", true, now, checkV(1)); !ok {
		t.Fatal("record was deleted by a mere version mismatch (C2)")
	}
}

func TestC2RestampCompareAndSet(t *testing.T) {
	m, _ := newMgr(t, time.Hour, 10*time.Minute)
	now := time.Now()
	token, _, err := m.Create("bob", 1, "198.18.0.1", now)
	if err != nil {
		t.Fatal(err)
	}
	// Wrong expected version: no move.
	if m.Restamp(token, 9, 2) {
		t.Fatal("restamp with a stale old version succeeded")
	}
	if _, ok := m.Validate(token, "198.18.0.1", true, now, checkV(1)); !ok {
		t.Fatal("session disturbed by a failed restamp")
	}
	// Correct CAS: 1 → 2.
	if !m.Restamp(token, 1, 2) {
		t.Fatal("restamp with the current version failed")
	}
	if _, ok := m.Validate(token, "198.18.0.1", true, now, checkV(2)); !ok {
		t.Fatal("session not at the re-stamped version")
	}
	// The same CAS cannot be replayed once the version has moved.
	if m.Restamp(token, 1, 3) {
		t.Fatal("restamp replayed after the version moved on")
	}
	// Unknown token: false, no panic.
	if m.Restamp("no-such-token", 2, 3) {
		t.Fatal("restamp of an unknown token succeeded")
	}
}
