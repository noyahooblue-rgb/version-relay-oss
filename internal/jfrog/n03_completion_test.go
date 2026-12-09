package jfrog

// N-03(b): step ④' completer — the initiator
// of the task that made the LAST outstanding folder uploaded.
// Several contributing tasks: completer = the last task's
// initiator, InitiatorCount counts the distinct initiators and
// the name list carries them all (completer first).

import (
	"testing"

	"version-relay/internal/users"
)

var n03Files = map[string]string{
	"V1.2.0A/app.bin": "fake-app-binary\n",
	"V1.2.0B/app.bin": "fake-app-binary-2\n",
}

func n03Upload(t *testing.T, fx *fixture, op users.Operator, folders ...string) {
	t.Helper()
	task, _, err := startLayerBy(t, fx.mgr, op, testLayerRel, LayerStartOptions{Folders: &folders})
	if err != nil {
		t.Fatal(err)
	}
	waitTask(t, fx.mgr, task.ID, StateDone)
}

func TestN03UploadCompletionSingleInitiator(t *testing.T) {
	fx := newLayerFixtureCustom(t, n03Files)
	n03Upload(t, fx, users.Operator{Login: "alice", Name: "爱丽丝", IP: "127.0.0.1"}, "V1.2.0A", "V1.2.0B")
	comp, ok := fx.mgr.UploadCompletion(testLayerRel)
	if !ok {
		t.Fatal("UploadCompletion not available for an all-uploaded layer")
	}
	if comp.InitiatorCount != 1 || comp.CompleterLogin != "alice" || comp.CompleterName != "爱丽丝" {
		t.Fatalf("completion = %+v, want completer 爱丽丝/alice, count 1", comp)
	}
	if len(comp.InitiatorNames) != 1 || comp.InitiatorNames[0] != "爱丽丝" {
		t.Fatalf("initiator names = %v, want [爱丽丝]", comp.InitiatorNames)
	}
}

func TestN03UploadCompletionTwoInitiators(t *testing.T) {
	fx := newLayerFixtureCustom(t, n03Files)
	n03Upload(t, fx, users.Operator{Login: "alice", Name: "爱丽丝", IP: "127.0.0.1"}, "V1.2.0A")
	n03Upload(t, fx, users.Operator{Login: "bob", Name: "鲍勃", IP: "127.0.0.1"}, "V1.2.0B")
	comp, ok := fx.mgr.UploadCompletion(testLayerRel)
	if !ok {
		t.Fatal("UploadCompletion not available for an all-uploaded layer")
	}
	// Bob's task finished last and completed the set.
	if comp.CompleterLogin != "bob" || comp.CompleterName != "鲍勃" {
		t.Fatalf("completer = %q/%q, want 鲍勃/bob (the last task's initiator)", comp.CompleterName, comp.CompleterLogin)
	}
	if comp.InitiatorCount != 2 {
		t.Fatalf("initiator count = %d, want 2", comp.InitiatorCount)
	}
	if len(comp.InitiatorNames) != 2 || comp.InitiatorNames[0] != "鲍勃" || comp.InitiatorNames[1] != "爱丽丝" {
		t.Fatalf("initiator names = %v, want [鲍勃 爱丽丝] (completer first)", comp.InitiatorNames)
	}
	if len(comp.InitiatorLogins) != 2 || comp.InitiatorLogins[0] != "bob" || comp.InitiatorLogins[1] != "alice" {
		t.Fatalf("initiator logins = %v, want [bob alice]", comp.InitiatorLogins)
	}
}

func TestN03UploadCompletionSameInitiatorTwoTasks(t *testing.T) {
	fx := newLayerFixtureCustom(t, n03Files)
	n03Upload(t, fx, users.Operator{Login: "alice", Name: "爱丽丝", IP: "127.0.0.1"}, "V1.2.0A")
	n03Upload(t, fx, users.Operator{Login: "alice", Name: "爱丽丝", IP: "127.0.0.1"}, "V1.2.0B")
	comp, ok := fx.mgr.UploadCompletion(testLayerRel)
	if !ok {
		t.Fatal("UploadCompletion not available for an all-uploaded layer")
	}
	if comp.InitiatorCount != 1 || comp.CompleterLogin != "alice" {
		t.Fatalf("completion = %+v, want one initiator (alice) across both tasks", comp)
	}
}

func TestN03UploadCompletionNotAllUploaded(t *testing.T) {
	fx := newLayerFixtureCustom(t, n03Files)
	if _, ok := fx.mgr.UploadCompletion(testLayerRel); ok {
		t.Fatal("UploadCompletion available before any upload")
	}
	n03Upload(t, fx, users.Operator{Login: "alice", Name: "爱丽丝", IP: "127.0.0.1"}, "V1.2.0A")
	if _, ok := fx.mgr.UploadCompletion(testLayerRel); ok {
		t.Fatal("UploadCompletion available while a folder is still not uploaded")
	}
}
