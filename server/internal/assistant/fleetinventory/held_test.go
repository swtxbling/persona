package fleetinventory

import (
	"slices"
	"testing"

	"github.com/nwverse/persona/server/internal/proto"
)

func TestHeldAndPublishedListHelpers(t *testing.T) {
	heldRows := map[string]map[string]proto.Session{}
	held := map[string][]proto.UndeliveredMessage{
		"agent-1": {{ID: "h1", Text: "run checks"}},
	}
	live := proto.Session{MachineID: "box", SessionID: "agent-1", Title: "Runtime agent", Status: proto.StatusWorking}
	seeded := AddHeldRows(&heldRows, "box", []proto.Session{live}, held, func(s proto.Session) proto.Session { return s })
	if len(seeded) != 1 || seeded[0].Title != "Runtime agent" {
		t.Fatalf("seeded = %+v", seeded)
	}
	offline := AddHeldRows(&heldRows, "box", nil, held, func(s proto.Session) proto.Session { return s })
	if len(offline) != 1 || offline[0].SessionID != "agent-1" || offline[0].Title != "Runtime agent" {
		t.Fatalf("offline fallback = %+v", offline)
	}
	cleared := AddHeldRows(&heldRows, "box", nil, nil, func(s proto.Session) proto.Session { return s })
	if len(cleared) != 0 || len(heldRows["box"]) != 0 {
		t.Fatalf("cleared = %+v, cache = %+v", cleared, heldRows)
	}

	awaiting := AwaitingReply([]proto.Session{
		{SessionID: "a", State: proto.StateIdle, AwaitsReply: true},
		{SessionID: "b", State: proto.StateOffline, AwaitsReply: true},
	})
	if len(awaiting) != 1 || awaiting[0].SessionID != "a" {
		t.Fatalf("AwaitingReply = %+v", awaiting)
	}

	stopped := proto.Session{
		Assistant:      true,
		Status:         proto.StatusOffline,
		ReadOnlyReason: "stopped",
		Capabilities:   &proto.SessionCapabilities{Read: true, Send: false, Terminal: true, StopCause: proto.StopUser},
	}
	ClearStoppedAgentFromAssistant(&stopped)
	if !stopped.Capabilities.Send || stopped.Capabilities.Terminal || stopped.ReadOnlyReason != "" {
		t.Fatalf("ClearStoppedAgentFromAssistant did not restore capabilities: %+v", stopped)
	}

	list := []proto.Session{
		{SessionID: "s1", State: proto.StateUnread, Todo: &proto.TodoRef{ID: "t1"}},
		{SessionID: "s2", State: proto.StateNeedsYou},
		{SessionID: "s3", Assistant: true, State: proto.StateUnread},
	}
	ApplySupervisedQuietUnread("box", list, func(_, sid string) bool { return sid == "s1" || sid == "s2" || sid == "s3" })
	if list[0].State != proto.StateIdle || !list[0].Todo.Supervised || list[1].State != proto.StateNeedsYou || list[2].State != proto.StateUnread {
		t.Fatalf("ApplySupervisedQuietUnread = %+v", list)
	}

	hide := map[[2]string]bool{{"box", "hidden-b"}: true, {"box", "hidden-a"}: true, {"other", "z"}: true}
	if ids := HiddenSessionIDs("box", hide); !slices.Equal(ids, []string{"hidden-a", "hidden-b"}) {
		t.Fatalf("HiddenSessionIDs = %v", ids)
	}
	filtered := FilterPublishedRows("box", []proto.Session{
		{SessionID: "keep", Cwd: "/work/ok"},
		{SessionID: "hidden-a", Cwd: "/work/ok"},
		{SessionID: "review", WorkspaceCwd: "/work/rev"},
	}, hide, map[string]bool{"/work/rev": true})
	if len(filtered) != 1 || filtered[0].SessionID != "keep" {
		t.Fatalf("FilterPublishedRows = %+v", filtered)
	}
	archived := FilterArchivedRows("box", []proto.Session{{SessionID: "keep"}, {SessionID: "hidden-b"}}, hide)
	if len(archived) != 1 || archived[0].SessionID != "keep" {
		t.Fatalf("FilterArchivedRows = %+v", archived)
	}

	row := proto.Session{TurnError: "provider error", TurnErrorCode: proto.TurnErrorModelFallbackUnavailable}
	ClassifyTurnError(&row, func(string) bool { return false }, func(string) bool { return false })
	if row.TurnErrorKind != proto.TurnErrorUser {
		t.Fatalf("ClassifyTurnError = %q, want %q", row.TurnErrorKind, proto.TurnErrorUser)
	}
}
