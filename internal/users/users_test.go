package users

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

const testPW = "correct-horse-42"

func openTemp(t *testing.T) (*Store, string) {
	t.Helper()
	path := filepath.Join(t.TempDir(), "users.json")
	s, err := Open(path)
	if err != nil {
		t.Fatal(err)
	}
	return s, path
}

func TestAddLoginAndNoPlaintext(t *testing.T) {
	s, path := openTemp(t)
	if err := s.Add("alice", testPW, 10); err != nil {
		t.Fatal(err)
	}
	// §13.2: an account needs its login source IP bound first.
	if _, err := s.SetAllowedIPs("alice", []IPBinding{{Value: "198.18.0.1"}}); err != nil {
		t.Fatal(err)
	}
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(data), testPW) {
		t.Fatal("users.json contains the plaintext password")
	}
	if !strings.Contains(string(data), "$2a$12$") && !strings.Contains(string(data), "$2b$12$") {
		t.Fatalf("users.json does not contain a bcrypt cost-12 hash: %s", data)
	}
	now := time.Now()
	if r := s.AttemptLogin("alice", testPW, "198.18.0.1", 5, 15*time.Minute, now); r.Outcome != LoginOK {
		t.Fatalf("correct login outcome = %v", r.Outcome)
	}
	if r := s.AttemptLogin("alice", "wrong-password", "198.18.0.1", 5, 15*time.Minute, now); r.Outcome != LoginBadCredentials {
		t.Fatalf("wrong login outcome = %v", r.Outcome)
	}
	if r := s.AttemptLogin("nobody", testPW, "198.18.0.1", 5, 15*time.Minute, now); r.Outcome != LoginBadCredentials {
		t.Fatalf("unknown user outcome = %v (must be indistinguishable)", r.Outcome)
	}
	u, ok := s.Get("alice")
	if !ok || u.LastLoginAt.IsZero() {
		t.Fatal("last login time not recorded")
	}
}

func TestValidationRules(t *testing.T) {
	s, _ := openTemp(t)
	for _, name := range []string{"", "has space", "中文名", "a/b", strings.Repeat("x", 33)} {
		if err := s.Add(name, testPW, 10); err == nil {
			t.Fatalf("invalid username %q accepted", name)
		}
	}
	if err := s.Add("bob", "short", 10); err == nil {
		t.Fatal("short password accepted")
	}
	if err := s.Add("bob", "bob", 10); err == nil {
		t.Fatal("password == username accepted (also too short)")
	}
	if err := s.Add("carol-long-name", "carol-long-name", 10); err == nil {
		t.Fatal("password == username accepted")
	}
	if err := s.Add("dave", testPW, 10); err != nil {
		t.Fatal(err)
	}
	if err := s.Add("dave", testPW, 10); err == nil {
		t.Fatal("duplicate user accepted")
	}
	if err := s.SetPassword("ghost", testPW, 10); err == nil {
		t.Fatal("passwd on missing user accepted")
	}
	if err := s.Delete("ghost"); err == nil {
		t.Fatal("delete on missing user accepted")
	}
}

func TestLockUnlockAndJointDimension(t *testing.T) {
	s, _ := openTemp(t)
	if err := s.Add("erin", testPW, 10); err != nil {
		t.Fatal(err)
	}
	if _, err := s.SetAllowedIPs("erin", []IPBinding{{Value: "198.18.0.9"}, {Value: "198.18.0.10"}}); err != nil {
		t.Fatal(err)
	}
	now := time.Now()
	const ipA, ipB = "198.18.0.9", "198.18.0.10"
	for i := 0; i < 3; i++ {
		if r := s.AttemptLogin("erin", "bad-password", ipA, 3, 15*time.Minute, now); r.Outcome != LoginBadCredentials {
			t.Fatalf("failure %d outcome = %v", i, r.Outcome)
		}
	}
	// Locked on (ipA + erin): even the correct password is refused.
	if r := s.AttemptLogin("erin", testPW, ipA, 3, 15*time.Minute, now); r.Outcome != LoginLocked {
		t.Fatalf("locked outcome = %v", r.Outcome)
	}
	// The joint dimension does not lock other source IPs.
	if r := s.AttemptLogin("erin", testPW, ipB, 3, 15*time.Minute, now); r.Outcome != LoginOK {
		t.Fatalf("other-IP login outcome = %v", r.Outcome)
	}
	// The lock expires with time.
	if r := s.AttemptLogin("erin", testPW, ipA, 3, 15*time.Minute, now.Add(16*time.Minute)); r.Outcome != LoginOK {
		t.Fatalf("post-expiry login outcome = %v", r.Outcome)
	}
	// Re-lock, then the CLI fallback unlock clears it immediately.
	for i := 0; i < 3; i++ {
		s.AttemptLogin("erin", "bad-password", ipA, 3, 15*time.Minute, now)
	}
	if r := s.AttemptLogin("erin", testPW, ipA, 3, 15*time.Minute, now); r.Outcome != LoginLocked {
		t.Fatalf("re-lock outcome = %v", r.Outcome)
	}
	if err := s.Unlock("erin"); err != nil {
		t.Fatal(err)
	}
	if r := s.AttemptLogin("erin", testPW, ipA, 3, 15*time.Minute, now); r.Outcome != LoginOK {
		t.Fatalf("post-unlock login outcome = %v", r.Outcome)
	}
}

func TestAccountDelayDimension(t *testing.T) {
	s, _ := openTemp(t)
	if err := s.Add("frank", testPW, 10); err != nil {
		t.Fatal(err)
	}
	if _, err := s.SetAllowedIPs("frank", []IPBinding{{Value: "198.18.1.0/24"}}); err != nil {
		t.Fatal(err)
	}
	now := time.Now()
	if d := s.LoginDelay("frank", now); d != 0 {
		t.Fatalf("initial delay = %v", d)
	}
	s.AttemptLogin("frank", "bad-password", "198.18.1.1", 100, time.Minute, now)
	d1 := s.LoginDelay("frank", now)
	if d1 <= 0 {
		t.Fatal("delay after one failure is zero")
	}
	s.AttemptLogin("frank", "bad-password", "198.18.1.2", 100, time.Minute, now)
	d2 := s.LoginDelay("frank", now)
	if d2 <= d1 {
		t.Fatalf("delay did not grow: %v -> %v", d1, d2)
	}
	// Delay is not a lock: once it passes, a correct password succeeds
	// even with a huge failure budget (no joint lock configured here).
	if r := s.AttemptLogin("frank", testPW, "198.18.1.3", 100, time.Minute, now.Add(time.Minute)); r.Outcome != LoginOK {
		t.Fatalf("login after delay outcome = %v", r.Outcome)
	}
	if d := s.LoginDelay("frank", now.Add(time.Minute)); d != 0 {
		t.Fatalf("delay after success = %v (success must clear it)", d)
	}
}

func TestVersionBumpsAndReload(t *testing.T) {
	s, path := openTemp(t)
	if err := s.Add("gina", testPW, 10); err != nil {
		t.Fatal(err)
	}
	if _, err := s.SetAllowedIPs("gina", []IPBinding{{Value: "198.18.0.1"}}); err != nil {
		t.Fatal(err)
	}
	u1, _ := s.Get("gina")
	if err := s.SetPassword("gina", "another-password-1", 10); err != nil {
		t.Fatal(err)
	}
	u2, _ := s.Get("gina")
	if u2.UserVersion != u1.UserVersion+1 {
		t.Fatalf("passwd did not bump version: %d -> %d", u1.UserVersion, u2.UserVersion)
	}
	if err := s.SetDisabled("gina", true); err != nil {
		t.Fatal(err)
	}
	u3, _ := s.Get("gina")
	if !u3.Disabled || u3.UserVersion != u2.UserVersion+1 {
		t.Fatalf("disable did not bump version: %+v", u3)
	}
	now := time.Now()
	if r := s.AttemptLogin("gina", "another-password-1", "198.18.0.1", 5, time.Minute, now); r.Outcome != LoginDisabled {
		t.Fatalf("disabled login outcome = %v", r.Outcome)
	}
	// A second Store handle (e.g. the CLI process) sees the same data,
	// and the first handle picks up the second's changes via mtime.
	s2, err := Open(path)
	if err != nil {
		t.Fatal(err)
	}
	if _, ok := s2.Get("gina"); !ok {
		t.Fatal("second handle does not see gina")
	}
	if err := s2.Add("henry", testPW, 10); err != nil {
		t.Fatal(err)
	}
	if _, ok := s.Get("henry"); !ok {
		t.Fatal("first handle did not reload after external write")
	}
	if err := s.Delete("gina"); err != nil {
		t.Fatal(err)
	}
	if _, ok := s.Get("gina"); ok {
		t.Fatal("deleted user still visible")
	}
}
