package session

import (
	"os"
	"path/filepath"
	"testing"
	"time"
)

// A power cut can leave sessions.json damaged (it is replaced without a
// sync). The ops manual says a lost session file rebuilds itself; a
// damaged one has to as well, or the service does not come back up.
func TestDamagedFileMeansNobodyIsSignedIn(t *testing.T) {
	for name, body := range map[string]string{
		"zeros":        string(make([]byte, 512)),
		"cut off":      `[{"id_hash":"ab","username":"ali`,
		"wrong shape":  `{"id_hash":1}`,
		"half decoded": `[{"id_hash":"ab","created_at":"2999-01-01T00:00:00Z","last_seen_at":"2999-01-01T00:00:00Z"},{"id_hash":7}]`,
		"null entry":   `[null]`,
	} {
		t.Run(name, func(t *testing.T) {
			path := filepath.Join(t.TempDir(), "sessions.json")
			if err := os.WriteFile(path, []byte(body), 0o600); err != nil {
				t.Fatal(err)
			}
			m, err := New(path, time.Hour, time.Hour)
			if err != nil {
				t.Fatalf("the service would not start: %v", err)
			}
			if len(m.byHash) != 0 {
				t.Fatalf("sessions out of a damaged file: %d", len(m.byHash))
			}
			now := time.Now()
			token, _, err := m.Create("alice", 1, "198.51.100.1", now)
			if err != nil {
				t.Fatal(err)
			}
			again, err := New(path, time.Hour, time.Hour)
			if err != nil {
				t.Fatalf("the file was not replaced by a good one: %v", err)
			}
			if _, ok := again.Validate(token, "198.51.100.1", true, now, checkV(1)); !ok {
				t.Fatal("a session made after the damage is lost at the next start")
			}
		})
	}
}
