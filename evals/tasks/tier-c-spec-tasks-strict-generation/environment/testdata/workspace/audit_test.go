package auditlog

import "testing"

func TestAuditEventStruct(t *testing.T) {
	ev := AuditEvent{Actor: "alice", Action: "login"}
	if ev.Actor != "alice" {
		t.Fatalf("got %q", ev.Actor)
	}
}
