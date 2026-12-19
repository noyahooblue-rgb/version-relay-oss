package main

// plan-0.8.0 §13.7/§13.10: the `user` CLI family is the only
// emergency surface — ip add/remove/list, role, name, unlock,
// enable/disable, list must all work against a real account file.

import (
	"os"
	"path/filepath"
	"testing"

	"version-relay/internal/users"
)

func writeM25Config(t *testing.T) (cfgPath, dataDir string) {
	t.Helper()
	root := t.TempDir()
	dataDir = t.TempDir()
	yaml := "\nserver:\n  listen: \":0\"\nstorage:\n  root: " + quoteYAMLPath(root) + "\n  data_dir: " + quoteYAMLPath(dataDir) + "\n"
	cfgPath = filepath.Join(t.TempDir(), "version-relay.yaml")
	if err := os.WriteFile(cfgPath, []byte(yaml), 0o644); err != nil {
		t.Fatal(err)
	}
	return cfgPath, dataDir
}

// quoteYAMLPath renders s as a YAML single-quoted scalar. Single
// quotes are required (not double): inside a double-quoted scalar a
// Windows path's backslashes are YAML escape sequences ("\U" starts
// an 8-digit unicode escape — the Windows CI failure "did not find
// expected hexadecimal number" on this fixture). In single-quoted
// style backslashes are literal and only ' itself needs doubling.
func quoteYAMLPath(s string) string {
	out := "'"
	for _, r := range s {
		if r == '\'' {
			out += "''"
		} else {
			out += string(r)
		}
	}
	return out + "'"
}

func TestM25UserCLIFamily(t *testing.T) {
	cfgPath, dataDir := writeM25Config(t)
	us, err := users.Open(filepath.Join(dataDir, "users.json"))
	if err != nil {
		t.Fatal(err)
	}
	if err := us.CreateAccount(users.AccountSpec{
		DisplayName: "DEMO-USER-A", Login: "demo-user-a", Password: "demo-user-a-pass-1", Role: users.RoleAdmin,
	}, 10); err != nil {
		t.Fatal(err)
	}
	cfg := []string{"-config", cfgPath}

	// Redesign v2: `user ip …` is retired — it still exits 0 (old
	// operator scripts keep working) and changes nothing.
	if err := us.CreateAccount(users.AccountSpec{
		DisplayName: "DEMO-USER-B", Login: "demo-user-b", Password: "demo-user-b-pass-123", Role: users.RoleManager,
	}, 10); err != nil {
		t.Fatal(err)
	}
	before, _ := us.Get("demo-user-a")
	for _, sub := range [][]string{{"ip", "list"}, {"ip", "add"}, {"ip", "remove"}} {
		args := append(append(sub, cfg...), "demo-user-a", "198.18.0.2")
		if code := cmdUser(args); code != 0 {
			t.Fatalf("user %v = %d, want 0 (retired no-op)", sub, code)
		}
	}
	if after, _ := us.Get("demo-user-a"); after.UserVersion != before.UserVersion || len(after.AllowedIPs) != len(before.AllowedIPs) {
		t.Fatalf("retired user ip changed the account: %+v → %+v", before, after)
	}
	// user name / role.
	if code := cmdUser(append([]string{"name"}, append(cfg, "demo-user-a", "DEMO-USER-A丰")...)); code != 0 {
		t.Fatalf("user name = %d", code)
	}
	if u, _ := us.Get("demo-user-a"); u.DisplayName != "DEMO-USER-A丰" {
		t.Fatalf("display name = %q", u.DisplayName)
	}
	if code := cmdUser(append([]string{"role"}, append(cfg, "demo-user-a", "manager")...)); code != 1 {
		// Demoting the ONLY loginable sysadmin must be refused
		// even from the CLI (§13.7 guard lives in the store).
		t.Fatalf("user role demote-last-admin = %d, want 1 (refused)", code)
	}
	// user disable of the last admin is likewise refused; enable
	// and unlock work.
	if code := cmdUser(append([]string{"disable"}, append(cfg, "demo-user-a")...)); code != 1 {
		t.Fatalf("user disable last admin = %d, want 1 (refused)", code)
	}
	if code := cmdUser(append([]string{"unlock"}, append(cfg, "demo-user-a")...)); code != 0 {
		t.Fatalf("user unlock = %d", code)
	}
	if code := cmdUser(append([]string{"enable"}, append(cfg, "demo-user-a")...)); code != 0 {
		t.Fatalf("user enable = %d", code)
	}
	if code := cmdUser(append([]string{"list"}, cfg...)); code != 0 {
		t.Fatalf("user list = %d", code)
	}
	// Unknown subcommand is a usage error.
	if code := cmdUser([]string{"bogus"}); code != 2 {
		t.Fatalf("user bogus = %d, want 2", code)
	}
}
