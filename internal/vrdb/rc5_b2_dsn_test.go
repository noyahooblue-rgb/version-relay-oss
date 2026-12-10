package vrdb

import (
	"os"
	"path/filepath"
	"testing"
)

// rc5 batch 2 rework (review qm7zsdrk #390, P2-5b): a data_dir with
// '#', '?', '%', spaces or CJK must not cut the pragmas off the DSN or
// open a different file.
func TestRC5B2OpenPathWithSpecialChars(t *testing.T) {
	for _, name := range []string{"a#b", "a?b", "a%20b", "数据 目录", "x?_pragma=journal_mode(DELETE)"} {
		t.Run(name, func(t *testing.T) {
			dir := filepath.Join(t.TempDir(), name)
			if err := os.MkdirAll(dir, 0o755); err != nil {
				t.Skipf("filesystem refuses %q: %v", name, err)
			}
			p := filepath.Join(dir, FileName)
			db, err := Open(p)
			if err != nil {
				t.Fatal(err)
			}
			defer db.Close()
			if m := JournalMode(db); m != "wal" {
				t.Errorf("journal_mode = %q, want wal", m)
			}
			var bt int
			if err := db.QueryRow("PRAGMA busy_timeout").Scan(&bt); err != nil || bt != 5000 {
				t.Errorf("busy_timeout = %d (%v), want 5000", bt, err)
			}
			if fi, err := os.Stat(p); err != nil || fi.Size() == 0 {
				t.Errorf("database not at %s: %v", p, err)
			}
			entries, _ := os.ReadDir(filepath.Dir(dir))
			if len(entries) != 1 {
				var names []string
				for _, e := range entries {
					names = append(names, e.Name())
				}
				t.Errorf("stray files next to the data dir: %v", names)
			}
		})
	}
}
