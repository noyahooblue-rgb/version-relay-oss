package ioprio

import (
	"runtime"
	"testing"
)

func TestRC5B8StatsCountKinds(t *testing.T) {
	before := Snapshot()
	ran := 0
	Background("stats-a", func() { ran++ })
	Background("stats-a", func() { ran++ })
	Background("stats-b", func() { ran++ })
	st := Snapshot()
	if ran != 3 || st.Entered["stats-a"] != before.Entered["stats-a"]+2 || st.Entered["stats-b"] != before.Entered["stats-b"]+1 {
		t.Fatalf("ran %d, stats %+v", ran, st)
	}
	if runtime.GOOS == "linux" || runtime.GOOS == "windows" {
		if st.Lowered < before.Lowered+3 {
			t.Fatalf("priority lowered %d times, want 3 more than %d (failed %d)", st.Lowered, before.Lowered, st.Failed)
		}
	}
}
