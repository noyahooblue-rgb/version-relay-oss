package jfrog

// plan-0.8.0 §6 / §13.5.1: the stop-permission enforcement point.
// Only the task's initiator or a system administrator may stop a
// task; everyone else is refused server-side.

import (
	"strings"
	"testing"

	"version-relay/internal/users"
)

func TestN05M25CheckStopPermission(t *testing.T) {
	m := &Manager{tasks: map[string]*Task{}}
	m.tasks["t1"] = &Task{ID: "t1", User: "demo-user-a", UserID: "u-zhang", UserName: "DEMO-USER-A", State: StateRunning}
	m.tasks["legacy"] = &Task{ID: "legacy", User: "demo-user-b", State: StateRunning} // pre-M2.5: no ID

	// The initiator (matched by immutable ID) may stop.
	if err := m.CheckStopPermission("t1", users.Operator{UserID: "u-zhang", Login: "demo-user-a"}, false); err != nil {
		t.Fatalf("initiator refused: %v", err)
	}
	// A system administrator may stop anyone's task.
	if err := m.CheckStopPermission("t1", users.Operator{UserID: "u-admin", Login: "admin1"}, true); err != nil {
		t.Fatalf("admin refused: %v", err)
	}
	// Another version manager may not — and the refusal names the
	// initiator to contact.
	err := m.CheckStopPermission("t1", users.Operator{UserID: "u-li", Login: "demo-user-b"}, false)
	if err == nil || !strings.Contains(err.Error(), "DEMO-USER-A") {
		t.Fatalf("third party err = %v", err)
	}
	// Legacy task (no ID): the initiator matches by login name.
	if err := m.CheckStopPermission("legacy", users.Operator{Login: "demo-user-b"}, false); err != nil {
		t.Fatalf("legacy initiator refused: %v", err)
	}
	if err := m.CheckStopPermission("legacy", users.Operator{Login: "demo-user-c"}, false); err == nil {
		t.Fatal("legacy third party allowed")
	}
	// Unknown task.
	if err := m.CheckStopPermission("nope", users.Operator{Login: "admin1"}, true); err == nil {
		t.Fatal("unknown task allowed")
	}
}
