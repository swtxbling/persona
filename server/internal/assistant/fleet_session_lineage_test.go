package assistant

import (
	"context"
	"encoding/json"
	"testing"

	"github.com/nwverse/persona/server/internal/proto"
)

func TestDecorateInventoryStampsOriginOnNonAssistantRows(t *testing.T) {
	ft := newFleetTest(t)
	s := ft.s
	ft.d.add("box", "Box")
	machine, _ := s.fleetMachine("mac")

	ft.d.setSessions("mac", []proto.Session{
		{SessionID: "asst-1", Cwd: machine.assistantCwd(), Agent: "claude", Status: proto.StatusIdle, Title: "Routine chat"},
		{SessionID: "task-agent", Cwd: "/code/app", PaneID: "p1", Agent: "claude", Status: proto.StatusIdle, Title: "Nightly check"},
		{SessionID: "ext-agent", Cwd: "/code/app", PaneID: "p2", Agent: "claude", Status: proto.StatusIdle, Title: "Extension worker"},
		{SessionID: "plain-agent", Cwd: "/code/app", PaneID: "p3", Agent: "claude", Status: proto.StatusIdle, Title: "Manual session"},
		{SessionID: "shared-id", Cwd: "/code/app", PaneID: "p4", Agent: "claude", Status: proto.StatusIdle, Title: "Local manual"},
	})

	ctx := context.Background()
	s.originSet(ctx, "mac", "asst-1", OriginTask, "sched-a", "")
	s.originSet(ctx, "mac", "task-agent", OriginTask, "sched-b", "")
	s.originSet(ctx, "mac", "ext-agent", OriginExtension, "example-ext", "example-ext")
	s.originSet(ctx, "box", "shared-id", OriginTask, "sched-remote", "")

	rows := map[string]proto.Session{}
	for _, row := range s.decoratedUnarchived("mac") {
		rows[row.SessionID] = row
	}

	if r := rows["asst-1"]; !r.Assistant || r.Origin != OriginTask || r.OriginRef != "sched-a" || r.OpenedBy != "" {
		t.Fatalf("assistant row = assistant:%v origin:%q ref:%q opened_by:%q", r.Assistant, r.Origin, r.OriginRef, r.OpenedBy)
	}
	if r := rows["task-agent"]; r.Assistant || r.Origin != OriginTask || r.OriginRef != "sched-b" || r.OpenedBy != "" || r.Title != "Nightly check" {
		t.Fatalf("task non-assistant row = assistant:%v origin:%q ref:%q opened_by:%q title:%q", r.Assistant, r.Origin, r.OriginRef, r.OpenedBy, r.Title)
	}
	if r := rows["ext-agent"]; r.Assistant || r.Origin != OriginExtension || r.OriginRef != "example-ext" || r.OpenedBy != "example-ext" {
		t.Fatalf("extension non-assistant row = assistant:%v origin:%q ref:%q opened_by:%q", r.Assistant, r.Origin, r.OriginRef, r.OpenedBy)
	}
	if r := rows["plain-agent"]; r.Assistant || r.Origin != "" || r.OriginRef != "" || r.OpenedBy != "" {
		t.Fatalf("unrecorded non-assistant row = assistant:%v origin:%q ref:%q opened_by:%q", r.Assistant, r.Origin, r.OriginRef, r.OpenedBy)
	}
	if r := rows["shared-id"]; r.Assistant || r.Origin != "" || r.OriginRef != "" || r.OpenedBy != "" {
		t.Fatalf("other-machine origin leaked onto mac row: origin:%q ref:%q opened_by:%q", r.Origin, r.OriginRef, r.OpenedBy)
	}

	// Verify wire serialization emits existing origin keys when populated and omits them when empty.
	extWire := marshalSessionMap(t, rows["ext-agent"])
	if extWire["origin"] != OriginExtension || extWire["origin_ref"] != "example-ext" || extWire["opened_by"] != "example-ext" {
		t.Fatalf("ext-agent wire = %v", extWire)
	}
	plainWire := marshalSessionMap(t, rows["plain-agent"])
	for _, key := range []string{"origin", "origin_ref", "opened_by"} {
		if _, present := plainWire[key]; present {
			t.Fatalf("plain-agent wire unexpectedly serialized %q: %v", key, plainWire)
		}
	}

	// Verify snapshot diffing notices OpenedBy changes on their own.
	old := map[string]SessionView{"ext-agent": {MachineID: "mac", SessionID: "ext-agent", Origin: OriginExtension, OriginRef: "example-ext", OpenedBy: "example-ext"}}
	now := map[string]SessionView{"ext-agent": {MachineID: "mac", SessionID: "ext-agent", Origin: OriginExtension, OriginRef: "example-ext"}}
	if got := changedMachines(old, now); len(got) != 1 || got[0] != "mac" {
		t.Fatalf("changedMachines on OpenedBy clear = %v, want [mac]", got)
	}
}

func TestDecorateInventoryBackfillsParentFromSpawnFrom(t *testing.T) {
	ft := newFleetTestNoStore(t)
	s := ft.s
	ft.d.add("box", "Box")

	// Record a durable subagent link to ensure decorateSubagents takes precedence over SpawnFrom.
	s.recordSubagentLink("mac", "from-subagent", "box", "auth-parent", proto.SubagentOriginDispatch)

	raw := []proto.Session{
		{SessionID: "same-child", Cwd: "/code/app", Status: proto.StatusWorking, SpawnFrom: "td-1@mac/parent-local"},
		{SessionID: "cross-child", Cwd: "/code/app", Status: proto.StatusWorking, SpawnFrom: "td-1@box/parent-remote"},
		{SessionID: "preset-parent", Cwd: "/code/app", Status: proto.StatusWorking, ParentSessionID: "native-parent", SpawnFrom: "td-1@box/other-parent"},
		{SessionID: "from-subagent", Cwd: "/code/app", Status: proto.StatusWorking, SpawnFrom: "td-1@mac/stale-parent"},
		{SessionID: "self-ref", Cwd: "/code/app", Status: proto.StatusWorking, SpawnFrom: "td-1@mac/self-ref"},
		{SessionID: "bad-no-at", Cwd: "/code/app", Status: proto.StatusWorking, SpawnFrom: "td-1-only"},
		{SessionID: "bad-no-todo", Cwd: "/code/app", Status: proto.StatusWorking, SpawnFrom: "@mac/parent-local"},
		{SessionID: "bad-no-slash", Cwd: "/code/app", Status: proto.StatusWorking, SpawnFrom: "td-1@mac-only"},
		{SessionID: "bad-empty-sid", Cwd: "/code/app", Status: proto.StatusWorking, SpawnFrom: "td-1@mac/"},
		{SessionID: "bad-empty-mid", Cwd: "/code/app", Status: proto.StatusWorking, SpawnFrom: "td-1@/parent-local"},
	}
	decorated := s.decorateInventory("mac", raw, true)
	rows := make(map[string]proto.Session, len(decorated))
	for _, row := range decorated {
		rows[row.SessionID] = row
		if row.SpawnFrom != "" {
			t.Fatalf("%s kept SpawnFrom %q after decoration", row.SessionID, row.SpawnFrom)
		}
	}

	if r := rows["same-child"]; r.ParentSessionID != "parent-local" || r.ParentMachineID() != "" {
		t.Fatalf("same-child = parent:%q parent_machine:%q", r.ParentSessionID, r.ParentMachineID())
	}
	sameWire := marshalSessionMap(t, rows["same-child"])
	if sameWire["parent_session_id"] != "parent-local" {
		t.Fatalf("same-child wire parent_session_id = %v", sameWire["parent_session_id"])
	}
	if _, present := sameWire["parent_machine_id"]; present {
		t.Fatalf("same-child wire unexpectedly set parent_machine_id: %v", sameWire["parent_machine_id"])
	}
	if _, present := sameWire["spawn_from"]; present {
		t.Fatalf("same-child wire unexpectedly serialized spawn_from: %v", sameWire["spawn_from"])
	}

	if r := rows["cross-child"]; r.ParentSessionID != "parent-remote" || r.ParentMachineID() != "box" {
		t.Fatalf("cross-child = parent:%q parent_machine:%q", r.ParentSessionID, r.ParentMachineID())
	}
	crossWire := marshalSessionMap(t, rows["cross-child"])
	if crossWire["parent_session_id"] != "parent-remote" || crossWire["parent_machine_id"] != "box" {
		t.Fatalf("cross-child wire = parent:%v machine:%v", crossWire["parent_session_id"], crossWire["parent_machine_id"])
	}
	if _, present := crossWire["spawn_from"]; present {
		t.Fatalf("cross-child wire unexpectedly serialized spawn_from: %v", crossWire["spawn_from"])
	}

	if r := rows["preset-parent"]; r.ParentSessionID != "native-parent" || r.ParentMachineID() != "" {
		t.Fatalf("preset-parent overwritten = parent:%q parent_machine:%q", r.ParentSessionID, r.ParentMachineID())
	}
	if r := rows["from-subagent"]; r.ParentSessionID != "auth-parent" || r.ParentMachineID() != "box" {
		t.Fatalf("from-subagent overwritten = parent:%q parent_machine:%q", r.ParentSessionID, r.ParentMachineID())
	}

	for _, id := range []string{"self-ref", "bad-no-at", "bad-no-todo", "bad-no-slash", "bad-empty-sid", "bad-empty-mid"} {
		if r := rows[id]; r.ParentSessionID != "" || r.ParentMachineID() != "" {
			t.Fatalf("%s unexpectedly backfilled parent:%q parent_machine:%q", id, r.ParentSessionID, r.ParentMachineID())
		}
	}
}

func TestParseSpawnFromParent(t *testing.T) {
	for _, tc := range []struct {
		raw     string
		machine string
		session string
		ok      bool
	}{
		{"td-1@mac/p1", "mac", "p1", true},
		{"td-1@box/parent@sub", "box", "parent@sub", true},
		{"", "", "", false},
		{"td-1", "", "", false},
		{"@mac/p1", "", "", false},
		{"td-1@mac", "", "", false},
		{"td-1@mac/", "", "", false},
		{"td-1@/p1", "", "", false},
	} {
		m, sid, ok := parseSpawnFromParent(tc.raw)
		if ok != tc.ok || m != tc.machine || sid != tc.session {
			t.Errorf("parseSpawnFromParent(%q) = (%q, %q, %v), want (%q, %q, %v)",
				tc.raw, m, sid, ok, tc.machine, tc.session, tc.ok)
		}
	}
}

func marshalSessionMap(t *testing.T, row proto.Session) map[string]any {
	t.Helper()
	b, err := json.Marshal(row)
	if err != nil {
		t.Fatalf("marshal session %s: %v", row.SessionID, err)
	}
	var out map[string]any
	if err := json.Unmarshal(b, &out); err != nil {
		t.Fatalf("unmarshal session %s: %v", row.SessionID, err)
	}
	return out
}
