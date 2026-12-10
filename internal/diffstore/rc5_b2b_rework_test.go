package diffstore

import (
	"crypto/sha256"
	"database/sql"
	"os"
	"path/filepath"
	"testing"
)

// Review qm7zsdrk #390 P2-6a: diff-fsck is a read-only check. It must
// not change vr.db (no schema creation, no user_version write), even
// when the file is not what this exe would write.
func TestRC5B2FsckIsReadOnly(t *testing.T) {
	dataDir := t.TempDir()
	diffDir := filepath.Join(dataDir, "diff")
	_ = os.MkdirAll(diffDir, 0o755)
	dbPath := filepath.Join(dataDir, "vr.db")
	// A SQLite file without our schema (user_version 0): a read-write
	// open would create the tables and stamp the version.
	raw, err := sql.Open("sqlite", dbPath)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := raw.Exec("CREATE TABLE other(x INTEGER)"); err != nil {
		t.Fatal(err)
	}
	raw.Close()
	sum := func() [32]byte {
		b, err := os.ReadFile(dbPath)
		if err != nil {
			t.Fatal(err)
		}
		return sha256.Sum256(b)
	}
	before := sum()
	problems, err := Fsck(diffDir)
	if err == nil && len(problems) == 0 {
		t.Fatal("a database without the diff schema passed diff-fsck")
	}
	if sum() != before {
		t.Fatal("diff-fsck modified vr.db")
	}
	for _, side := range []string{"-wal", "-journal"} {
		if fi, err := os.Stat(dbPath + side); err == nil && fi.Size() > 0 {
			t.Errorf("diff-fsck wrote %s (%d bytes)", side, fi.Size())
		}
	}
}
