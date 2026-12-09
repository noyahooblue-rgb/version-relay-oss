package web

// P6 determinate seal progress over HTTP (0.8.2 封版进度批):
// /api/seal/status must expose progress_done / progress_total
// while the seal runs (0 < done < total readable mid-seal) and
// land on done == total == file_count with folder_count attached
// at completion; /api/seal/layer-status must carry the same
// progress while the layer is sealing. The seal is slowed
// deterministically with the hashing read limit (large files,
// low rate) instead of sleeps or timing luck.

import (
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"version-relay/internal/hashman"
)

func TestV082SealProgressOverHTTP(t *testing.T) {
	srv, root, _ := newM2Server(t, "")
	// Layer fixture: the seeded V1.0.0-demo （说明.txt) plus
	// 3 × 3 MiB files across two version folders → 4 files,
	// 2 folders. File sizes dwarf the rate limiter's per-file
	// burst (1 s of rate), so each file takes ~2 s per pass.
	layerAbs := filepath.Join(root, filepath.FromSlash(layerRelOf))
	blob := make([]byte, 3<<20)
	for i := range blob {
		blob[i] = byte(i * 7)
	}
	for _, name := range []string{"big-a.bin", "big-b.bin"} {
		if err := os.WriteFile(filepath.Join(layerAbs, "V1.0.0-demo", name), blob, 0o644); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.MkdirAll(filepath.Join(layerAbs, "V1.1.0-demo"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(layerAbs, "V1.1.0-demo", "big-c.bin"), blob, 0o644); err != nil {
		t.Fatal(err)
	}

	hashman.SetReadLimit(1 << 20) // 1 MiB/s
	defer hashman.SetReadLimit(0)

	cookie := login(t, srv)
	csrf := csrfFor(t, srv, cookie)
	post := func(target, body string) map[string]any {
		t.Helper()
		rec := authedReq(t, srv, target, strings.NewReader(body), cookie, writeHeaders(cookie, csrf))
		if rec.Code != http.StatusOK && rec.Code != http.StatusAccepted {
			t.Fatalf("POST %s = %d: %s", target, rec.Code, rec.Body.String())
		}
		return decodeJSON(t, rec)
	}

	started := post("/api/seal", fmt.Sprintf(`{"path":%q}`, layerRelOf))
	taskID, _ := started["task_id"].(string)
	if taskID == "" {
		t.Fatalf("seal start = %v", started)
	}

	var final map[string]any
	sawMid := false
	sawLayerProgress := false
	lastDone := -1.0
	deadline := time.Now().Add(120 * time.Second)
	for i := 0; ; i++ {
		if time.Now().After(deadline) {
			t.Fatalf("seal task never finished; last status = %v", final)
		}
		st := post("/api/seal/status", fmt.Sprintf(`{"task_id":%q}`, taskID))
		switch st["state"] {
		case "done":
			final = st
		case "failed":
			t.Fatalf("seal task failed: %v", st)
		case "running":
			done, okD := st["progress_done"].(float64)
			total, okT := st["progress_total"].(float64)
			if !okD || !okT {
				t.Fatalf("running status lacks progress fields: %v", st)
			}
			// Before the seal goroutine collects the file set the
			// total is legitimately 0 (not yet known — the UI
			// stays indeterminate); once announced it must stay 4.
			if total != 0 && total != 4 {
				t.Fatalf("progress_total = %v, want 0 (unannounced) or 4", total)
			}
			if total == 0 && lastDone >= 0 {
				t.Fatalf("progress_total fell back to 0 after being announced: %v", st)
			}
			if total == 4 {
				if done < lastDone {
					t.Fatalf("progress_done went backwards: %v after %v", done, lastDone)
				}
				lastDone = done
				if done > 0 && done < total {
					sawMid = true
				}
			}
			if i%3 == 0 {
				ls := post("/api/seal/layer-status", fmt.Sprintf(`{"path":%q}`, layerRelOf))
				if ls["state"] == "sealing" {
					// B-1 (backend walkthrough): the running
					// task's id rides along so a page landing
					// mid-seal can join the seal/status poll
					// instead of freezing on this snapshot.
					if tid, _ := ls["task_id"].(string); tid != taskID {
						t.Fatalf("sealing layer-status task_id = %v, want %q (B-1)", ls["task_id"], taskID)
					}
					ld, okD := ls["progress_done"].(float64)
					lt, okT := ls["progress_total"].(float64)
					if !okD || !okT {
						t.Fatalf("sealing layer-status lacks progress fields: %v", ls)
					}
					if lt != 0 && (lt != 4 || ld < 0 || ld > lt) {
						t.Fatalf("layer-status progress = %v / %v, want within 0..4 / 4", ld, lt)
					}
					if lt == 4 {
						sawLayerProgress = true
					}
				}
			}
		default:
			t.Fatalf("unexpected task state: %v", st)
		}
		if final != nil {
			break
		}
		time.Sleep(100 * time.Millisecond)
	}

	if !sawMid {
		t.Fatal("never observed a running sample with 0 < progress_done < progress_total")
	}
	if !sawLayerProgress {
		t.Fatal("never observed progress fields on layer-status while sealing")
	}
	if final["progress_done"] != 4.0 || final["progress_total"] != 4.0 {
		t.Fatalf("final progress = %v / %v, want 4 / 4", final["progress_done"], final["progress_total"])
	}
	if final["file_count"] != 4.0 {
		t.Fatalf("final file_count = %v, want 4", final["file_count"])
	}
	if final["folder_count"] != 2.0 {
		t.Fatalf("final folder_count = %v, want 2", final["folder_count"])
	}
	// After completion the layer-status no longer carries the
	// running progress fields (no task is running any more).
	ls := post("/api/seal/layer-status", fmt.Sprintf(`{"path":%q}`, layerRelOf))
	if ls["state"] != "sealed" {
		t.Fatalf("layer state after seal = %v, want sealed", ls["state"])
	}
	if _, ok := ls["progress_total"]; ok {
		t.Fatalf("layer-status after completion still carries progress: %v", ls)
	}
	if _, ok := ls["task_id"]; ok {
		t.Fatalf("layer-status after completion still carries task_id: %v", ls)
	}
}
