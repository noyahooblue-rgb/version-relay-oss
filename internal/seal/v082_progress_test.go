package seal

// P6 determinate seal progress (0.8.2 封版进度批): SealLayerBy's
// progress callback must report the collected file count as the
// denominator, advance monotonically through BOTH hash passes
// (folded into the file count), and land exactly on the total
// when the seal completes.

import (
	"testing"

	"version-relay/internal/users"
)

func TestP6V082SealProgressCallback(t *testing.T) {
	ss, root := newLayerStore(t)
	seedLayer(t, root) // 2 folders (2+1 files) + 1 root loose file = 4 files

	type sample struct{ done, total int }
	var samples []sample
	rec, _, err := ss.SealLayerBy(testLayer, users.Operator{Login: "alice"}, func(done, total int) {
		samples = append(samples, sample{done, total})
	})
	if err != nil {
		t.Fatalf("seal: %v", err)
	}
	if rec.FileCount != 4 || len(rec.Folders) != 2 {
		t.Fatalf("record = %d files / %d folders, want 4 / 2", rec.FileCount, len(rec.Folders))
	}
	if len(samples) == 0 {
		t.Fatal("progress callback never fired")
	}
	if samples[0] != (sample{0, 4}) {
		t.Fatalf("first sample = %v, want {0 4} (total announced up front)", samples[0])
	}
	mid := false
	for i, s := range samples {
		if s.total != 4 {
			t.Fatalf("sample %d total = %d, want 4 in every sample", i, s.total)
		}
		if i > 0 && s.done < samples[i-1].done {
			t.Fatalf("sample %d done went backwards: %v after %v", i, s, samples[i-1])
		}
		if s.done > s.total {
			t.Fatalf("sample %d done exceeds total: %v", i, s)
		}
		if s.done > 0 && s.done < s.total {
			mid = true
		}
	}
	if !mid {
		t.Fatalf("no mid-seal sample with 0 < done < total: %v", samples)
	}
	if last := samples[len(samples)-1]; last.done != last.total {
		t.Fatalf("final sample = %v, want done == total", last)
	}
}

// A nil progress callback (the SealLayer wrapper and every
// pre-P6 caller) must seal exactly as before.
func TestV082SealProgressNilCallback(t *testing.T) {
	ss, root := newLayerStore(t)
	seedLayer(t, root)
	rec, _, err := ss.SealLayerBy(testLayer, users.Operator{Login: "alice"}, nil)
	if err != nil {
		t.Fatalf("seal with nil progress: %v", err)
	}
	if rec.FileCount != 4 {
		t.Fatalf("file_count = %d, want 4", rec.FileCount)
	}
}
