package apitoken

import (
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestAPITokenLifecycleAndNoPlaintextOnDisk(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "api_tokens.json")
	st, err := Open(path)
	if err != nil {
		t.Fatal(err)
	}
	now := time.Date(2026, 12, 6, 10, 0, 0, 0, time.UTC)
	st.SetNowForTest(func() time.Time { return now })

	// Create token with ingest+read scopes, IP allowlist, 30d TTL.
	rec, plain, err := st.Create(CreateSpec{
		Name:       "demo-ci-bot",
		Scopes:     []string{ScopeIngest, ScopeRead},
		AllowedIPs: []string{"198.18.0.0/24", "192.0.2.1"},
		TTLDays:    30,
		CreatedBy:  "admin",
	})
	if err != nil {
		t.Fatal(err)
	}
	if !strings.HasPrefix(plain, "vr1_") {
		t.Fatalf("unexpected token prefix: %s", plain)
	}

	// Plaintext MUST NOT exist on disk!
	raw, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(raw), plain) {
		t.Fatal("token plaintext leaked to disk storage!")
	}

	// Valid call.
	if got, code, status := st.Verify(plain, "198.18.0.42", ScopeIngest); status != http.StatusOK || code != "" || got.Name != "demo-ci-bot" {
		t.Fatalf("valid verify failed: got=%+v code=%s status=%d", got, code, status)
	}
	// Missing token -> 401.
	if _, code, status := st.Verify("", "198.18.0.42", ScopeRead); status != http.StatusUnauthorized || code != "token_required" {
		t.Fatalf("missing token: code=%s status=%d", code, status)
	}
	// Wrong IP -> 403.
	if _, code, status := st.Verify(plain, "198.51.100.9", ScopeRead); status != http.StatusForbidden || code != "ip_not_allowed" {
		t.Fatalf("disallowed IP: code=%s status=%d", code, status)
	}
	// Insufficient scope -> 403.
	if _, code, status := st.Verify(plain, "198.18.0.42", ScopeSeal); status != http.StatusForbidden || code != "scope_denied" {
		t.Fatalf("missing scope: code=%s status=%d", code, status)
	}
	// Expired -> 401.
	st.SetNowForTest(func() time.Time { return now.Add(31 * 24 * time.Hour) })
	if _, code, status := st.Verify(plain, "198.18.0.42", ScopeRead); status != http.StatusUnauthorized || code != "token_expired" {
		t.Fatalf("expired token: code=%s status=%d", code, status)
	}
	// Reset clock and revoke -> immediate 401.
	st.SetNowForTest(func() time.Time { return now.Add(time.Hour) })
	if _, err := st.Revoke(rec.ID); err != nil {
		t.Fatal(err)
	}
	if _, code, status := st.Verify(plain, "198.18.0.42", ScopeRead); status != http.StatusUnauthorized || code != "token_revoked" {
		t.Fatalf("revoked token: code=%s status=%d", code, status)
	}
	// Max TTL > 365 rejected.
	if _, _, err := st.Create(CreateSpec{Name: "too-long", Scopes: []string{ScopeRead}, TTLDays: 400}); err == nil {
		t.Fatal("expected TTL > 365 days to be rejected")
	}
}
