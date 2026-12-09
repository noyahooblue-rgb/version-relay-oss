package audit

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"
)

// The CLI audit points (account / cleanup / JFrog-target
// commands) and the web layer all append through DailyWriter;
// WriteRecord must land each JSON record as ONE Write so
// concurrent appenders can never interleave half-lines
// (confirmation batch, audit item). This test hammers one
// writer from many goroutines and requires every line of the
// resulting file to parse as a complete Record, with none lost.
func TestDailyWriterConcurrentRecordsWholeLines(t *testing.T) {
	dir := t.TempDir()
	w, err := NewDailyWriter(dir, "audit-")
	if err != nil {
		t.Fatal(err)
	}
	const goroutines, perG = 8, 50
	var wg sync.WaitGroup
	for g := 0; g < goroutines; g++ {
		wg.Add(1)
		go func(g int) {
			defer wg.Done()
			for i := 0; i < perG; i++ {
				w.WriteRecord(Record{
					Login: "carol", Name: "卡罗（示例）", IP: "192.0.2.12",
					Action: "封版", Object: "DEMO-演示项目/20261016/功能版本", Result: "成功",
				})
			}
		}(g)
	}
	wg.Wait()
	w.Close()

	path := filepath.Join(dir, "audit-"+time.Now().Format("2006-01-02")+".log")
	raw, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	lines := strings.Split(strings.TrimRight(string(raw), "\n"), "\n")
	if len(lines) != goroutines*perG {
		t.Fatalf("lines = %d, want %d (records lost or merged)", len(lines), goroutines*perG)
	}
	for i, ln := range lines {
		var rec Record
		if err := json.Unmarshal([]byte(ln), &rec); err != nil {
			t.Fatalf("line %d does not parse as one JSON record (interleaved write?): %v\n%s", i, err, ln)
		}
		if rec.Login != "carol" || rec.Action != "封版" {
			t.Fatalf("line %d = %+v, want the written record intact", i, rec)
		}
	}
}
