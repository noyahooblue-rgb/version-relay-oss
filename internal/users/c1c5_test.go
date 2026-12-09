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
	"errors"
	"os"
	"path/filepath"
	"strings"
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
	mustCreate(t, s, AccountSpec{DisplayName: "DEMO-USER-A", Login: "demo-user-a", Password: testPW, Role: RoleManager,
		IPs: []IPBinding{{Value: "198.18.0.1"}}})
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

func TestC3EmptyListKillsSessionLive(t *testing.T) {
	s, _ := openTemp(t)
	mustCreate(t, s, AccountSpec{DisplayName: "DEMO-USER-A", Login: "demo-user-a", Password: testPW, Role: RoleManager,
		IPs: []IPBinding{{Value: "198.18.0.1"}}})
	m := s4Sessions(t)
	now := time.Now()
	tok := s4Login(t, s, m, "demo-user-a", "198.18.0.1", now)
	before, _ := s.Get("demo-user-a")
	if _, err := s.SetAllowedIPs("demo-user-a", nil); err != nil {
		t.Fatal(err)
	}
	after, _ := s.Get("demo-user-a")
	if after.UserVersion != before.UserVersion {
		t.Fatal("emptying the IP list bumped user_version — the kill must come from the live re-check")
	}
	if s4Alive(m, s, tok, "198.18.0.1", now) {
		t.Fatal("session survived its account's IP list being emptied (an empty list must not mean 'unlimited')")
	}
}

func TestC3InertIPv6OnlyAccount(t *testing.T) {
	path := writeUsersFile(t, []map[string]any{{
		"name": "legacy6", "id": "ulegacy6", "display_name": "旧数据", "role": "manager",
		"allowed_ips": []map[string]any{{"value": "2001:db8::1"}},
	}})
	s, err := Open(path)
	if err != nil {
		t.Fatal(err)
	}
	u, ok := s.Get("legacy6")
	if !ok {
		t.Fatal("legacy account missing")
	}
	// Status and loginability treat inert-only as 未配置 IP (C3②).
	if got := u.Status(time.Now()); got != "未配置 IP" {
		t.Fatalf("status of an inert-IPv6-only account = %q, want 未配置 IP", got)
	}
	if u.Loginable() || u.HasUsableBinding() {
		t.Fatal("an inert IPv6 entry counted as a usable binding")
	}
	// A session record for this account (however it was issued) is
	// rejected on its next request (C3①).
	m := s4Sessions(t)
	now := time.Now()
	token, _, err := m.CreateFor("legacy6", u.ID, u.Display(), u.UserVersion, "2001:db8::1", now)
	if err != nil {
		t.Fatal(err)
	}
	if _, ok := m.Validate(token, "2001:db8::1", true, now, storeUserCheck(s)); ok {
		t.Fatal("session of an inert-IPv6-only account validated")
	}
}

func TestC3IPv6OnlyAdminNotLoginableForGuard(t *testing.T) {
	path := writeUsersFile(t, []map[string]any{
		{"name": "realadmin", "id": "ureal", "display_name": "现任管理员", "role": "admin",
			"allowed_ips": []map[string]any{{"value": "198.18.0.1"}}},
		{"name": "oldadmin", "id": "uold", "display_name": "旧管理员", "role": "admin",
			"allowed_ips": []map[string]any{{"value": "2001:db8::1"}}},
	})
	s, err := Open(path)
	if err != nil {
		t.Fatal(err)
	}
	m := map[string]*User{}
	for _, u := range s.List() {
		m[u.Name] = u
	}
	if n := loginableAdmins(m); n != 1 {
		t.Fatalf("loginableAdmins = %d, want 1 (the IPv6-only admin must not count)", n)
	}
	// So the real admin is the LAST loginable one: disabling it is
	// refused even though another "admin" row exists on paper.
	if err := s.SetDisabled("realadmin", true); !errors.Is(err, ErrLastAdmin) {
		t.Fatalf("disabling the only loginable admin err = %v, want ErrLastAdmin", err)
	}
}

func TestC3TransitionFlagReadLiveAcrossProcesses(t *testing.T) {
	path := writeUsersFile(t, []map[string]any{{
		"name": "migrated", "id": "umig", "display_name": "迁移账号", "role": "manager",
		"transition": true,
	}})
	// Store A is the long-running service process.
	svc, err := Open(path)
	if err != nil {
		t.Fatal(err)
	}
	u, _ := svc.Get("migrated")
	m := s4Sessions(t)
	now := time.Now()
	// Transition accounts log in without an IP list (§13.8).
	token, _, err := m.CreateFor("migrated", u.ID, u.Display(), u.UserVersion, "198.18.0.1", now)
	if err != nil {
		t.Fatal(err)
	}
	check := storeUserCheck(svc)
	if _, ok := m.Validate(token, "198.18.0.1", true, now, check); !ok {
		t.Fatal("transition session invalid before the change")
	}
	// Store B (another process) saves concrete IPs: the transition
	// flag clears permanently and the session's IP is not listed.
	cli, err := Open(path)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := cli.SetAllowedIPs("migrated", []IPBinding{{Value: "198.18.0.9"}}); err != nil {
		t.Fatal(err)
	}
	if cu, _ := cli.Get("migrated"); cu.Transition {
		t.Fatal("saving concrete IPs did not clear the transition flag")
	}
	// The service must see the CURRENT flag (never a session-cached
	// one): the session dies on its next request (C3③).
	if _, ok := m.Validate(token, "198.18.0.1", true, now, check); ok {
		t.Fatal("session survived the transition flag being cleared by another process")
	}
}

func TestC3CrossProcessRemoveAllIPsKillsSession(t *testing.T) {
	path := filepath.Join(t.TempDir(), "users.json")
	svc, err := Open(path)
	if err != nil {
		t.Fatal(err)
	}
	mustCreate(t, svc, AccountSpec{DisplayName: "DEMO-USER-A", Login: "demo-user-a", Password: testPW, Role: RoleManager,
		IPs: []IPBinding{{Value: "198.18.0.1"}}})
	m := s4Sessions(t)
	now := time.Now()
	tok := s4Login(t, svc, m, "demo-user-a", "198.18.0.1", now)
	before, _ := svc.Get("demo-user-a")

	// The CLI in another process removes the account's only IP.
	cli, err := Open(path)
	if err != nil {
		t.Fatal(err)
	}
	last, err := cli.RemoveIP("demo-user-a", "198.18.0.1")
	if err != nil || !last {
		t.Fatalf("RemoveIP = (%v, %v)", last, err)
	}
	// Removal does not travel through user_version…
	if after, _ := svc.Get("demo-user-a"); after.UserVersion != before.UserVersion {
		t.Fatal("cross-process IP removal bumped user_version; the test would not prove the live re-check")
	}
	// …so this death can only come from the live list re-check (C3④).
	if s4Alive(m, svc, tok, "198.18.0.1", now) {
		t.Fatal("session survived another process removing all of the account's IPs")
	}
}

func TestC4EvictedSessionStaysDeadAfterIPReadded(t *testing.T) {
	s, _ := openTemp(t)
	mustCreate(t, s, AccountSpec{DisplayName: "DEMO-USER-A", Login: "demo-user-a", Password: testPW, Role: RoleManager,
		IPs: []IPBinding{{Value: "198.18.0.1"}}})
	m := s4Sessions(t)
	now := time.Now()
	tok := s4Login(t, s, m, "demo-user-a", "198.18.0.1", now)
	if _, err := s.RemoveIP("demo-user-a", "198.18.0.1"); err != nil {
		t.Fatal(err)
	}
	if s4Alive(m, s, tok, "198.18.0.1", now) {
		t.Fatal("session survived its login IP being removed")
	}
	// Re-adding the very same IP must NOT bring the old session
	// back: eviction deleted the record, it did not just refuse one
	// request (C4).
	if _, err := s.AddIP("demo-user-a", IPBinding{Value: "198.18.0.1"}); err != nil {
		t.Fatal(err)
	}
	if s4Alive(m, s, tok, "198.18.0.1", now) {
		t.Fatal("evicted session resurrected after its IP was re-added (C4)")
	}
	// A fresh login works, of course.
	tok2 := s4Login(t, s, m, "demo-user-a", "198.18.0.1", now)
	if !s4Alive(m, s, tok2, "198.18.0.1", now) {
		t.Fatal("fresh login after re-adding the IP should be alive")
	}
}

func TestC5MappedRangePrefixFloor(t *testing.T) {
	// /96 folds to 0.0.0.0/0: refused by the ≥/24 floor, checked
	// AFTER the fold (C5①).
	if _, _, err := ParseBinding("::ffff:0.0.0.0/96"); err == nil ||
		!strings.Contains(err.Error(), "不得短于") {
		t.Fatalf("ParseBinding(::ffff:0.0.0.0/96) err = %v, want the /24 floor refusal", err)
	}
	// Shorter than /96 the mask reaches outside the mapped space:
	// a pure IPv6 range, refused as IPv6 (C5①).
	if _, _, err := ParseBinding("::ffff:0.0.0.0/95"); err == nil ||
		!strings.Contains(err.Error(), "IPv6") {
		t.Fatalf("ParseBinding(::ffff:0.0.0.0/95) err = %v, want the IPv6 refusal", err)
	}
	// A mapped range folding below /24 (here /112 → /16) hits the
	// same floor.
	if _, _, err := ParseBinding("::ffff:198.19.0.0/112"); err == nil ||
		!strings.Contains(err.Error(), "不得短于") {
		t.Fatalf("ParseBinding(::ffff:198.19.0.0/112) err = %v, want the /24 floor refusal", err)
	}
	// Control: a mapped range folding exactly to /24 still binds.
	canon, single, err := ParseBinding("::ffff:198.19.30.0/120")
	if err != nil || canon != "198.19.30.0/24" || single {
		t.Fatalf("ParseBinding(::ffff:198.19.30.0/120) = (%q, %v, %v)", canon, single, err)
	}
}

func TestC5MappedSessionIPCanonical(t *testing.T) {
	s, _ := openTemp(t)
	mustCreate(t, s, AccountSpec{DisplayName: "DEMO-USER-A", Login: "demo-user-a", Password: testPW, Role: RoleManager,
		IPs: []IPBinding{{Value: "198.18.0.1"}}})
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
	// Deleting the IPv4 binding evicts the session (C5②).
	if _, err := s.RemoveIP("demo-user-a", "198.18.0.1"); err != nil {
		t.Fatal(err)
	}
	if _, ok := m.Validate(token, "198.18.0.1", true, now, storeUserCheck(s)); ok {
		t.Fatal("session survived its (folded) IPv4 binding being deleted")
	}
}
