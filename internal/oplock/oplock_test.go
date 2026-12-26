package oplock

import (
	"context"
	"errors"
	"testing"
	"time"
)

const layer = "DEMO-演示项目/2026Q4/功能版本"
const version = layer + "/V1.2.0A"

func TestLayerOf(t *testing.T) {
	cases := []struct {
		rel  string
		want string
		ok   bool
	}{
		{"", "", false},
		{"a", "", false},
		{"a/b", "", false},
		{"a/b/c", "a/b/c", true},
		{"a/b/c/d/e", "a/b/c", true},
	}
	for _, c := range cases {
		got, ok := LayerOf(c.rel)
		if got != c.want || ok != c.ok {
			t.Errorf("LayerOf(%q) = %q,%v; want %q,%v", c.rel, got, ok, c.want, c.ok)
		}
	}
	if !IsLayerPath("a/b/c") || IsLayerPath("a/b") || IsLayerPath("a/b/c/d") {
		t.Error("IsLayerPath wrong")
	}
}

func TestBeginOpRefusesActiveTask(t *testing.T) {
	m := New(nil)
	m.RegisterTask("t1", version)
	if _, err := m.BeginOp(layer, "解封"); err == nil {
		t.Fatal("BeginOp over a layer with a non-terminal task must refuse")
	}
	// A sibling layer is unaffected.
	rel, err := m.BeginOp("DEMO-演示项目/2026Q4/正式版本", "解封")
	if err != nil {
		t.Fatalf("sibling layer op refused: %v", err)
	}
	rel()
	m.UnregisterTask("t1")
	rel2, err := m.BeginOp(layer, "解封")
	if err != nil {
		t.Fatalf("BeginOp after task terminal must pass: %v", err)
	}
	rel2()
}

func TestBeginOpMutualExclusionAndStartCheck(t *testing.T) {
	m := New(nil)
	rel, err := m.BeginOp(layer, "封版")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := m.BeginOp(layer, "删除"); err == nil {
		t.Fatal("second op on same layer must refuse")
	}
	if _, err := m.BeginOp("DEMO-演示项目/2026Q4", "删除"); err == nil {
		t.Fatal("ancestor op over a busy layer must refuse")
	}
	if err := m.CheckTaskStart("t9", version); err == nil {
		t.Fatal("task start under an op must refuse")
	}
	if _, ok := m.OpUnder(version); !ok {
		t.Fatal("OpUnder must see the op")
	}
	rel()
	if err := m.CheckTaskStart("t9", version); err != nil {
		t.Fatalf("task start after release must pass: %v", err)
	}
}

func TestCommitGateFreezeAndDrain(t *testing.T) {
	frozen := map[string]bool{}
	m := New(func(l string) bool { return frozen[l] })

	// Commit lands while unfrozen.
	done := make(chan func(), 1)
	go func() {
		rel, fr := m.BeginCommit(version)
		if fr {
			t.Error("commit refused while unfrozen")
		}
		done <- rel
	}()
	rel := <-done
	if got := m.InFlightCommits(layer); got != 1 {
		t.Fatalf("in-flight = %d, want 1", got)
	}
	// Seal freezes the layer, then waits for the commit to drain.
	frozen[layer] = true
	drained := make(chan struct{})
	go func() { m.WaitCommitsDrained(layer); close(drained) }()
	select {
	case <-drained:
		t.Fatal("drained before the in-flight commit released")
	case <-time.After(50 * time.Millisecond):
	}
	// A commit arriving after the freeze is refused at the gate.
	if _, fr := m.BeginCommit(version); !fr {
		t.Fatal("commit after freeze must be refused")
	}
	rel()
	select {
	case <-drained:
	case <-time.After(2 * time.Second):
		t.Fatal("WaitCommitsDrained did not return after release")
	}
	// Paths above the type layer never gate.
	if _, fr := m.BeginCommit("a/b"); fr {
		t.Fatal("shallow path must not gate")
	}
}

func TestWaitOpWaitsForOverlappingOps(t *testing.T) {
	m := New(nil)
	ctx := context.Background()
	rel, err := m.BeginOp("P/B/正式版本", "删除")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := m.WaitOp(ctx, "P/B/正式版本/V1", "入库", 20*time.Millisecond); !errors.Is(err, ErrOpBusy) {
		t.Fatalf("a taken scope must time out as busy: %v", err)
	}
	got := make(chan error, 1)
	go func() {
		r, err := m.WaitOp(ctx, "P/B/正式版本/V1", "入库", 10*time.Second)
		if err == nil {
			defer r()
		}
		got <- err
	}()
	time.Sleep(20 * time.Millisecond)
	rel()
	if err := <-got; err != nil {
		t.Fatalf("the wait must end with the other op: %v", err)
	}
	// Two versions of one layer do not wait for each other; a running
	// JFrog task is no obstacle either.
	m.RegisterTask("t1", "P/B/正式版本/V2")
	r1, err := m.WaitOp(ctx, "P/B/正式版本/V1", "入库", time.Millisecond)
	if err != nil {
		t.Fatal(err)
	}
	r2, err := m.WaitOp(ctx, "P/B/正式版本/V2", "入库", time.Millisecond)
	if err != nil {
		t.Fatal(err)
	}
	r1()
	r2()
	gone, cancel := context.WithCancel(ctx)
	hold, _ := m.BeginOp("P/C/正式版本", "删除")
	defer hold()
	cancel()
	if _, err := m.WaitOp(gone, "P/C/正式版本", "封版", time.Minute); !errors.Is(err, ErrOpBusy) {
		t.Fatalf("a gone client must not wait: %v", err)
	}
}
