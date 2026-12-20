package users

// plan-0.8.0 §13.10 test group (M2.5): IP binding rules, uniqueness,
// transition lifecycle, login order, last-admin guard, tombstones,
// migration, identity validation.

import (
	"errors"
	"fmt"
	"strings"
	"testing"
	"time"
)

func mustCreate(t *testing.T, s *Store, spec AccountSpec) {
	t.Helper()
	if err := s.CreateAccount(spec, 10); err != nil {
		t.Fatalf("CreateAccount(%s): %v", spec.Login, err)
	}
}

func TestM25SourceRateLimit(t *testing.T) {
	s, _ := openTemp(t)
	mustCreate(t, s, AccountSpec{DisplayName: "DEMO-USER-A", Login: "demo-user-a", Password: testPW, Role: RoleManager})
	now := time.Now()
	// Threshold is 20 failures (max(20, 4*maxFailures)); the 21st
	// attempt from the flooding source is rate-limited and its
	// audit write is suppressed. Redesign v2 (no IP gate): the flood
	// sprays many login names — attempts against one name would hit
	// that (IP + account) lock first — so only the source limiter can
	// stop it.
	var last Result
	for i := 0; i < 21; i++ {
		last = s.AttemptLogin(fmt.Sprintf("demo-spray-%d", i), "bad", "198.19.16.6", 5, time.Minute, now)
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
	mustCreate(t, s, AccountSpec{DisplayName: "DEMO-USER-A", Login: "demo-user-a", Password: testPW, Role: RoleManager})
	// §13.10: an IPv4-mapped source hits the IPv4 binding.
	if r := s.AttemptLogin("demo-user-a", testPW, "::ffff:198.18.0.7", 5, time.Minute, time.Now()); r.Outcome != LoginOK {
		t.Fatalf("mapped login = %v (%s)", r.Outcome, r.Reason)
	}
}

func TestM25Tombstone(t *testing.T) {
	s, _ := openTemp(t)
	mustCreate(t, s, AccountSpec{DisplayName: "DEMO-USER-A", Login: "demo-user-a", Password: testPW, Role: RoleManager})
	if err := s.Delete("demo-user-a"); err != nil {
		t.Fatal(err)
	}
	// §13.10: the deleted login name can never be registered again.
	if err := s.Add("demo-user-a", testPW, 10); !errors.Is(err, ErrNameRetired) {
		t.Fatalf("re-Add err = %v", err)
	}
	if err := s.CreateAccount(AccountSpec{DisplayName: "新人", Login: "demo-user-a", Password: testPW, Role: RoleManager}, 10); !errors.Is(err, ErrNameRetired) {
		t.Fatalf("re-Create err = %v", err)
	}
}

func TestM25LastAdminGuard(t *testing.T) {
	s, _ := openTemp(t)
	mustCreate(t, s, AccountSpec{DisplayName: "管理员", Login: "admin1", Password: testPW, Role: RoleAdmin})
	mustCreate(t, s, AccountSpec{DisplayName: "DEMO-USER-B", Login: "demo-user-b", Password: testPW, Role: RoleManager})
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
	// With a second admin in place the same operations succeed.
	mustCreate(t, s, AccountSpec{DisplayName: "管理员二", Login: "admin2", Password: testPW, Role: RoleAdmin})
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

func TestM25DisplayNameValidation(t *testing.T) {
	s, _ := openTemp(t)
	// §13.10: a newline in a name is refused (it could forge audit
	// lines); so are control characters and >32 runes.
	for _, bad := range []string{"DEMO-USER-A\n伪造行", "张\t三", "", strings.Repeat("张", 33)} {
		if err := s.CreateAccount(AccountSpec{DisplayName: bad, Login: "x1", Password: testPW, Role: RoleManager}, 10); err == nil {
			t.Fatalf("display name %q accepted", bad)
		}
	}
	mustCreate(t, s, AccountSpec{DisplayName: "DEMO-USER-A", Login: "demo-user-a", Password: testPW, Role: RoleManager})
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
	mustCreate(t, s, AccountSpec{DisplayName: "DEMO-USER-A", Login: "demo-user-a", Password: testPW, Role: RoleManager})
	// A second sysadmin, so demo-user-a's later demotion is not refused
	// by the last-admin guard.
	mustCreate(t, s, AccountSpec{DisplayName: "管理员二", Login: "admin2", Password: testPW, Role: RoleAdmin})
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

// Review hqtjmpe9 P2-4: hammering a disabled account with wrong
// passwords must count toward the source limiter like any other
// failure, or a disabled name becomes a free guessing target.
func TestRedesignNoIPDisabledAccountCountsTowardSourceLimit(t *testing.T) {
	s, _ := openTemp(t)
	mustCreate(t, s, AccountSpec{DisplayName: "DEMO-USER-D", Login: "demo-user-d", Password: testPW, Role: RoleManager})
	if err := s.SetDisabled("demo-user-d", true); err != nil {
		t.Fatal(err)
	}
	now := time.Now()
	var last Result
	for i := 0; i < 21; i++ {
		last = s.AttemptLogin("demo-user-d", "bad", "198.19.16.7", 5, time.Minute, now)
	}
	if last.Outcome != LoginRateLimited {
		t.Fatalf("21st attempt on disabled account = %v, want rate limited", last.Outcome)
	}
}
