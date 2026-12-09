package users

// plan-0.8.0 §13.10 test group (M2.5): IP binding rules, uniqueness,
// transition lifecycle, login order, last-admin guard, tombstones,
// migration, identity validation.

import (
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"golang.org/x/crypto/bcrypt"
)

func mustCreate(t *testing.T, s *Store, spec AccountSpec) {
	t.Helper()
	if _, err := s.CreateAccount(spec, 10); err != nil {
		t.Fatalf("CreateAccount(%s): %v", spec.Login, err)
	}
}

func TestM25ParseBinding(t *testing.T) {
	cases := []struct {
		raw     string
		canon   string
		single  bool
		wantErr bool
	}{
		{"198.19.30.5", "198.19.30.5", true, false},
		{"::ffff:198.19.30.5", "198.19.30.5", true, false}, // §13.10: mapped → IPv4
		{"198.19.30.5/32", "198.19.30.5", true, false},     // /32 = single IP
		{"198.19.30.0/24", "198.19.30.0/24", false, false},
		{"::ffff:198.19.30.0/120", "198.19.30.0/24", false, false}, // mapped range → IPv4 /24
		// S6 (§13.3): pure IPv6 bindings are refused this
		// phase — single, /128 and ranges alike.
		{"2001:db8::1", "", false, true},
		{"2001:db8::1/128", "", false, true},
		{"2001:db8::/64", "", false, true},
		{"2001:db8::/32", "", false, true},
		{"198.19.30.5/24", "", false, true}, // host bits set
		{"0.0.0.0/0", "", false, true},      // §13.10: /0 refused
		{"198.19.0.0/16", "", false, true},  // shorter than /24
		{"127.0.0.1", "", false, true},      // §13.10: loopback refused
		{"::1", "", false, true},
		{"127.0.0.0/24", "", false, true},
		{"0.0.0.0", "", false, true},         // unspecified
		{"::", "", false, true},              // unspecified
		{"224.0.0.1", "", false, true},       // multicast
		{"255.255.255.255", "", false, true}, // broadcast
		{"not-an-ip", "", false, true},
		{"", "", false, true},
	}
	for _, c := range cases {
		canon, single, err := ParseBinding(c.raw)
		if c.wantErr {
			if err == nil {
				t.Errorf("ParseBinding(%q) = %q, want error", c.raw, canon)
			}
			continue
		}
		if err != nil || canon != c.canon || single != c.single {
			t.Errorf("ParseBinding(%q) = (%q, %v, %v), want (%q, %v, nil)", c.raw, canon, single, err, c.canon, c.single)
		}
	}
}

func TestM25SingleIPUniqueness(t *testing.T) {
	s, _ := openTemp(t)
	mustCreate(t, s, AccountSpec{DisplayName: "DEMO-USER-A", Login: "demo-user-a", Password: testPW, Role: RoleManager,
		IPs: []IPBinding{{Value: "198.18.0.5", Note: "工位"}}})
	// §13.10: the same single IP for a second person is refused and
	// the message names the owner.
	_, err := s.CreateAccount(AccountSpec{DisplayName: "DEMO-USER-B", Login: "demo-user-b", Password: testPW, Role: RoleManager,
		IPs: []IPBinding{{Value: "198.18.0.5"}}}, 10)
	if !errors.Is(err, ErrIPConflict) || !strings.Contains(err.Error(), "这个 IP 已经是 DEMO-USER-A 的") {
		t.Fatalf("duplicate IP err = %v", err)
	}
	// §13.10: the /32 spelling of the same address is also refused.
	_, err = s.CreateAccount(AccountSpec{DisplayName: "DEMO-USER-B", Login: "demo-user-b", Password: testPW, Role: RoleManager,
		IPs: []IPBinding{{Value: "198.18.0.5/32"}}}, 10)
	if !errors.Is(err, ErrIPConflict) {
		t.Fatalf("/32 duplicate err = %v", err)
	}
	// §13.3: a disabled account's IPs still occupy their slots, and
	// the conflict message says so.
	if err := s.SetDisabled("demo-user-a", true); err != nil {
		t.Fatal(err)
	}
	_, err = s.CreateAccount(AccountSpec{DisplayName: "DEMO-USER-B", Login: "demo-user-b", Password: testPW, Role: RoleManager,
		IPs: []IPBinding{{Value: "198.18.0.5"}}}, 10)
	if !errors.Is(err, ErrIPConflict) || !strings.Contains(err.Error(), "已禁用") {
		t.Fatalf("disabled-owner conflict err = %v", err)
	}
}

func TestM25RangeWarnings(t *testing.T) {
	s, _ := openTemp(t)
	// §13.10: saving a range binding warns but succeeds.
	w, err := s.CreateAccount(AccountSpec{DisplayName: "DEMO-USER-B", Login: "demo-user-b", Password: testPW, Role: RoleManager,
		IPs: []IPBinding{{Value: "198.18.1.0/24"}}}, 10)
	if err != nil {
		t.Fatal(err)
	}
	if len(w) == 0 || !strings.Contains(w[0], "建议改成单个 IP") {
		t.Fatalf("range warnings = %v", w)
	}
	// A single IP inside someone else's range: overlap warning, no block.
	w, err = s.CreateAccount(AccountSpec{DisplayName: "DEMO-USER-C", Login: "demo-user-c", Password: testPW, Role: RoleManager,
		IPs: []IPBinding{{Value: "198.18.1.7"}}}, 10)
	if err != nil {
		t.Fatal(err)
	}
	found := false
	for _, x := range w {
		if strings.Contains(x, "DEMO-USER-B") {
			found = true
		}
	}
	if !found {
		t.Fatalf("single-in-range warnings = %v, want one naming DEMO-USER-B", w)
	}
	// Overlapping ranges warn too.
	w, err = s.CreateAccount(AccountSpec{DisplayName: "DEMO-USER-D", Login: "demo-user-d", Password: testPW, Role: RoleManager,
		IPs: []IPBinding{{Value: "198.18.1.128/25"}}}, 10)
	if err != nil {
		t.Fatal(err)
	}
	if len(w) < 2 {
		t.Fatalf("overlap warnings = %v, want risk + overlap", w)
	}
}

func writeLegacyUsers(t *testing.T, dir, login, password string) string {
	t.Helper()
	hash, err := bcrypt.GenerateFromPassword([]byte(password), BcryptCost)
	if err != nil {
		t.Fatal(err)
	}
	legacy := map[string]any{"users": []map[string]any{{
		"name": login, "password_hash": string(hash), "user_version": 1,
	}}}
	data, _ := json.Marshal(legacy)
	path := filepath.Join(dir, "users.json")
	if err := os.WriteFile(path, data, 0o600); err != nil {
		t.Fatal(err)
	}
	return path
}

func TestM25MigrationAndTransitionLifecycle(t *testing.T) {
	dir := t.TempDir()
	path := writeLegacyUsers(t, dir, "oldzhang", testPW)
	s, err := Open(path)
	if err != nil {
		t.Fatal(err)
	}
	migrated, err := s.Migrate()
	if err != nil || !migrated {
		t.Fatalf("Migrate = %v, %v", migrated, err)
	}
	u, ok := s.Get("oldzhang")
	if !ok {
		t.Fatal("migrated user missing")
	}
	// §13.8/§13.10: name = login, transition set, ID assigned.
	if u.DisplayName != "oldzhang" || !u.Transition || u.ID == "" {
		t.Fatalf("migrated user = %+v", u)
	}
	if n := s.TransitionCount(); n != 1 {
		t.Fatalf("TransitionCount = %d", n)
	}
	// Transition accounts log in from anywhere.
	now := time.Now()
	if r := s.AttemptLogin("oldzhang", testPW, "198.19.18.9", 5, time.Minute, now); r.Outcome != LoginOK {
		t.Fatalf("transition login = %v (%s)", r.Outcome, r.Reason)
	}
	// Saving concrete IPs turns strict permanently (§13.8).
	if _, err := s.SetAllowedIPs("oldzhang", []IPBinding{{Value: "198.19.17.9"}}); err != nil {
		t.Fatal(err)
	}
	u, _ = s.Get("oldzhang")
	if u.Transition {
		t.Fatal("transition flag survived the first concrete IP save")
	}
	if r := s.AttemptLogin("oldzhang", testPW, "198.19.18.9", 5, time.Minute, now); r.Outcome != LoginIPMismatch {
		t.Fatalf("strict login from foreign IP = %v", r.Outcome)
	}
	if r := s.AttemptLogin("oldzhang", testPW, "198.19.17.9", 5, time.Minute, now); r.Outcome != LoginOK {
		t.Fatalf("strict login from bound IP = %v", r.Outcome)
	}
	// §13.10: CLI-removing all IPs → 未配置 IP, never back to
	// transition.
	last, err := s.RemoveIP("oldzhang", "198.19.17.9")
	if err != nil || !last {
		t.Fatalf("RemoveIP last = %v, %v", last, err)
	}
	u, _ = s.Get("oldzhang")
	if u.Transition || u.Status(now) != "未配置 IP" {
		t.Fatalf("after removing all IPs: transition=%v status=%q", u.Transition, u.Status(now))
	}
	if r := s.AttemptLogin("oldzhang", testPW, "198.19.17.9", 5, time.Minute, now); r.Outcome != LoginNoIP {
		t.Fatalf("no-IP login = %v", r.Outcome)
	}
	// Migrate is idempotent.
	if again, err := s.Migrate(); err != nil || again {
		t.Fatalf("second Migrate = %v, %v", again, err)
	}
}

func TestM25NewAccountsStrict(t *testing.T) {
	s, _ := openTemp(t)
	// §13.10: a fresh account (Add) has no IPs and cannot log in.
	if err := s.Add("newbie", testPW, 10); err != nil {
		t.Fatal(err)
	}
	now := time.Now()
	if r := s.AttemptLogin("newbie", testPW, "198.18.0.1", 5, time.Minute, now); r.Outcome != LoginNoIP {
		t.Fatalf("fresh account login = %v", r.Outcome)
	}
	// §13.10: creating an account with zero IPs is refused; new
	// accounts are never in transition.
	if _, err := s.CreateAccount(AccountSpec{DisplayName: "空", Login: "empty", Password: testPW, Role: RoleManager}, 10); err == nil {
		t.Fatal("CreateAccount without IPs accepted")
	}
	mustCreate(t, s, AccountSpec{DisplayName: "DEMO-USER-B", Login: "demo-user-b", Password: testPW, Role: RoleManager,
		IPs: []IPBinding{{Value: "198.18.0.1"}}})
	u, _ := s.Get("demo-user-b")
	if u.Transition {
		t.Fatal("new account created in transition")
	}
}

func TestM25ForeignIPNeverLocksAccount(t *testing.T) {
	s, _ := openTemp(t)
	mustCreate(t, s, AccountSpec{DisplayName: "DEMO-USER-A", Login: "demo-user-a", Password: testPW, Role: RoleManager,
		IPs: []IPBinding{{Value: "198.18.0.1"}}})
	now := time.Now()
	// §13.10: endless wrong passwords from a foreign IP — every one
	// is an IP mismatch; the account itself is never locked.
	for i := 0; i < 10; i++ {
		if r := s.AttemptLogin("demo-user-a", "bad-password", "198.18.0.2", 5, time.Minute, now); r.Outcome != LoginIPMismatch {
			t.Fatalf("attempt %d = %v (%s)", i, r.Outcome, r.Reason)
		}
	}
	if r := s.AttemptLogin("demo-user-a", testPW, "198.18.0.1", 5, time.Minute, now); r.Outcome != LoginOK {
		t.Fatalf("login after foreign-IP flood = %v", r.Outcome)
	}
	// The rejections were recorded for the admin page (§13.11).
	rj := s.RecentRejected("demo-user-a", now.Add(-time.Hour))
	if len(rj) == 0 || rj[0].IP != "198.18.0.2" {
		t.Fatalf("RecentRejected = %+v", rj)
	}
}

func TestM25SourceRateLimit(t *testing.T) {
	s, _ := openTemp(t)
	mustCreate(t, s, AccountSpec{DisplayName: "DEMO-USER-A", Login: "demo-user-a", Password: testPW, Role: RoleManager,
		IPs: []IPBinding{{Value: "198.18.0.1"}}})
	now := time.Now()
	// Threshold is 20 failures (max(20, 4*maxFailures)); the 21st
	// attempt from the flooding source is rate-limited and its
	// audit write is suppressed.
	var last Result
	for i := 0; i < 21; i++ {
		last = s.AttemptLogin("demo-user-a", "bad", "198.19.16.6", 5, time.Minute, now)
	}
	if last.Outcome != LoginRateLimited || !last.SuppressAudit {
		t.Fatalf("21st flood attempt = %+v", last)
	}
	// Other sources are unaffected.
	if r := s.AttemptLogin("demo-user-a", testPW, "198.18.0.1", 5, time.Minute, now); r.Outcome != LoginOK {
		t.Fatalf("bound-IP login during foreign flood = %v", r.Outcome)
	}
}

func TestM25MappedIPv4Login(t *testing.T) {
	s, _ := openTemp(t)
	mustCreate(t, s, AccountSpec{DisplayName: "DEMO-USER-A", Login: "demo-user-a", Password: testPW, Role: RoleManager,
		IPs: []IPBinding{{Value: "198.18.0.7"}}})
	// §13.10: an IPv4-mapped source hits the IPv4 binding.
	if r := s.AttemptLogin("demo-user-a", testPW, "::ffff:198.18.0.7", 5, time.Minute, time.Now()); r.Outcome != LoginOK {
		t.Fatalf("mapped login = %v (%s)", r.Outcome, r.Reason)
	}
}

func TestM25Tombstone(t *testing.T) {
	s, _ := openTemp(t)
	mustCreate(t, s, AccountSpec{DisplayName: "DEMO-USER-A", Login: "demo-user-a", Password: testPW, Role: RoleManager,
		IPs: []IPBinding{{Value: "198.18.0.1"}}})
	if err := s.Delete("demo-user-a"); err != nil {
		t.Fatal(err)
	}
	// §13.10: the deleted login name can never be registered again.
	if err := s.Add("demo-user-a", testPW, 10); !errors.Is(err, ErrNameRetired) {
		t.Fatalf("re-Add err = %v", err)
	}
	if _, err := s.CreateAccount(AccountSpec{DisplayName: "新人", Login: "demo-user-a", Password: testPW, Role: RoleManager,
		IPs: []IPBinding{{Value: "198.18.0.2"}}}, 10); !errors.Is(err, ErrNameRetired) {
		t.Fatalf("re-Create err = %v", err)
	}
}

func TestM25LastAdminGuard(t *testing.T) {
	s, _ := openTemp(t)
	mustCreate(t, s, AccountSpec{DisplayName: "管理员", Login: "admin1", Password: testPW, Role: RoleAdmin,
		IPs: []IPBinding{{Value: "198.18.0.1"}}})
	mustCreate(t, s, AccountSpec{DisplayName: "DEMO-USER-B", Login: "demo-user-b", Password: testPW, Role: RoleManager,
		IPs: []IPBinding{{Value: "198.18.0.2"}}})
	// §13.10: disable / delete / demote / strip-IPs of the last
	// loginable sysadmin are all refused.
	if err := s.SetDisabled("admin1", true); !errors.Is(err, ErrLastAdmin) {
		t.Fatalf("disable last admin err = %v", err)
	}
	if err := s.Delete("admin1"); !errors.Is(err, ErrLastAdmin) {
		t.Fatalf("delete last admin err = %v", err)
	}
	if err := s.SetRole("admin1", RoleManager); !errors.Is(err, ErrLastAdmin) {
		t.Fatalf("demote last admin err = %v", err)
	}
	if _, err := s.SetAllowedIPs("admin1", nil); !errors.Is(err, ErrLastAdmin) {
		t.Fatalf("strip last admin IPs err = %v", err)
	}
	// With a second admin in place the same operations succeed.
	mustCreate(t, s, AccountSpec{DisplayName: "管理员二", Login: "admin2", Password: testPW, Role: RoleAdmin,
		IPs: []IPBinding{{Value: "198.18.0.3"}}})
	if err := s.SetDisabled("admin1", true); err != nil {
		t.Fatalf("disable with second admin: %v", err)
	}
	// §13.10 (rescue): CLI enable brings the disabled admin back.
	if err := s.SetDisabled("admin1", false); err != nil {
		t.Fatalf("enable rescue: %v", err)
	}
	// §13.10 (rescue): a locked sysadmin is freed by Unlock. Lock
	// admin1 via wrong passwords from his own bound IP.
	now := time.Now()
	for i := 0; i < 5; i++ {
		s.AttemptLogin("admin1", "bad-password", "198.18.0.1", 5, time.Minute, now)
	}
	if r := s.AttemptLogin("admin1", testPW, "198.18.0.1", 5, time.Minute, now); r.Outcome != LoginLocked {
		t.Fatalf("admin1 should be locked, got %v", r.Outcome)
	}
	if err := s.Unlock("admin1"); err != nil {
		t.Fatal(err)
	}
	if r := s.AttemptLogin("admin1", testPW, "198.18.0.1", 5, time.Minute, now); r.Outcome != LoginOK {
		t.Fatalf("admin1 after unlock = %v", r.Outcome)
	}
}

func TestM25TransitionAdminGuard(t *testing.T) {
	// §13.10: right after the upgrade everyone is in transition;
	// transition admins count as loginable for the guard.
	dir := t.TempDir()
	path := writeLegacyUsers(t, dir, "boss", testPW)
	s, err := Open(path)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := s.Migrate(); err != nil {
		t.Fatal(err)
	}
	if err := s.SetRole("boss", RoleAdmin); err != nil {
		t.Fatal(err)
	}
	if err := s.SetDisabled("boss", true); !errors.Is(err, ErrLastAdmin) {
		t.Fatalf("disable transition last admin err = %v", err)
	}
	if err := s.Delete("boss"); !errors.Is(err, ErrLastAdmin) {
		t.Fatalf("delete transition last admin err = %v", err)
	}
}

func TestM25DisplayNameValidation(t *testing.T) {
	s, _ := openTemp(t)
	// §13.10: a newline in a name is refused (it could forge audit
	// lines); so are control characters and >32 runes.
	for _, bad := range []string{"DEMO-USER-A\n伪造行", "张\t三", "", strings.Repeat("张", 33)} {
		if _, err := s.CreateAccount(AccountSpec{DisplayName: bad, Login: "x1", Password: testPW, Role: RoleManager,
			IPs: []IPBinding{{Value: "198.18.0.1"}}}, 10); err == nil {
			t.Fatalf("display name %q accepted", bad)
		}
	}
	mustCreate(t, s, AccountSpec{DisplayName: "DEMO-USER-A", Login: "demo-user-a", Password: testPW, Role: RoleManager,
		IPs: []IPBinding{{Value: "198.18.0.1"}}})
	if err := s.SetDisplayName("demo-user-a", "DEMO-USER-B\n注入"); err == nil {
		t.Fatal("rename with newline accepted")
	}
}

func TestM25GradedVersionBumps(t *testing.T) {
	// §13.4/§13.10 as revised by S4: user_version bumps
	// are GRADED. Only the kill-all changes bump — rename, role
	// DEMOTION, (password and disable are covered elsewhere). A role
	// PROMOTION does not bump (permissions resolve live per request),
	// and IP-list edits never bump (eviction is enforced by the
	// live login-IP re-check at session validation, tested in
	// s4s6_test.go). This test replaces the M2.5-era assertion that
	// every profile change bumped.
	s, _ := openTemp(t)
	mustCreate(t, s, AccountSpec{DisplayName: "DEMO-USER-A", Login: "demo-user-a", Password: testPW, Role: RoleManager,
		IPs: []IPBinding{{Value: "198.18.0.1"}}})
	// A second sysadmin, so demo-user-a's later demotion is not refused
	// by the last-admin guard.
	mustCreate(t, s, AccountSpec{DisplayName: "管理员二", Login: "admin2", Password: testPW, Role: RoleAdmin,
		IPs: []IPBinding{{Value: "198.18.0.3"}}})
	version := func() int { u, _ := s.Get("demo-user-a"); return u.UserVersion }
	v0 := version()
	if err := s.SetDisplayName("demo-user-a", "DEMO-USER-A丰"); err != nil {
		t.Fatal(err)
	}
	if version() != v0+1 {
		t.Fatal("rename did not bump user_version")
	}
	if err := s.SetRole("demo-user-a", RoleAdmin); err != nil {
		t.Fatal(err)
	}
	if version() != v0+1 {
		t.Fatal("role PROMOTION bumped user_version (S4: it must not)")
	}
	if _, err := s.SetAllowedIPs("demo-user-a", []IPBinding{{Value: "198.18.0.9"}}); err != nil {
		t.Fatal(err)
	}
	if version() != v0+1 {
		t.Fatal("IP change bumped user_version (S4: it must not)")
	}
	if err := s.SetRole("demo-user-a", RoleManager); err != nil {
		t.Fatal(err)
	}
	if version() != v0+2 {
		t.Fatal("role DEMOTION did not bump user_version")
	}
}

func TestM25TwoAdminIPUniquenessAcrossSet(t *testing.T) {
	// SetAllowedIPs runs the same uniqueness check as creation.
	s, _ := openTemp(t)
	mustCreate(t, s, AccountSpec{DisplayName: "DEMO-USER-A", Login: "demo-user-a", Password: testPW, Role: RoleManager,
		IPs: []IPBinding{{Value: "198.18.0.5"}}})
	mustCreate(t, s, AccountSpec{DisplayName: "DEMO-USER-B", Login: "demo-user-b", Password: testPW, Role: RoleManager,
		IPs: []IPBinding{{Value: "198.18.0.6"}}})
	if _, err := s.SetAllowedIPs("demo-user-b", []IPBinding{{Value: "198.18.0.5"}}); !errors.Is(err, ErrIPConflict) {
		t.Fatalf("SetAllowedIPs conflict err = %v", err)
	}
}
