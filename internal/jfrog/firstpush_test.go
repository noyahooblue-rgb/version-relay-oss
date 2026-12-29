package jfrog

import (
	"maps"
	"testing"
	"time"
)

func TestFirstPushes(t *testing.T) {
	at := func(day int) time.Time { return time.Date(2027, 1, day, 9, 0, 0, 0, time.UTC) }
	f := func(name, outcome string, day int) FolderResult {
		return FolderResult{Name: name, Outcome: outcome, FinishedAt: at(day)}
	}
	layer := "DEMO-PROJ/P2701/正式版本"
	m := &Manager{tasks: map[string]*Task{
		"later":   {LayerRel: layer, Folders: []FolderResult{f("SP33", OutcomeUploaded, 9)}},
		"first":   {LayerRel: layer, Folders: []FolderResult{f("SP33", OutcomeUploaded, 5), f("SP34", OutcomeFailed, 5)}},
		"running": {LayerRel: layer, Folders: []FolderResult{{Name: "SP35"}}},
		"old":     {Folders: []FolderResult{f("SP1", OutcomeUploaded, 1)}},
	}}
	want := map[string]int64{layer + "/SP33": at(5).UnixNano()}
	if got := m.FirstPushes(); !maps.Equal(got, want) {
		t.Fatalf("first pushes = %v, want %v", got, want)
	}
}
