package node

import (
	"context"
	"encoding/json"
	"errors"
	"slices"
	"strings"
	"testing"

	"github.com/nwverse/persona/server/internal/identity"
	"github.com/nwverse/persona/server/internal/proto"
)

func TestWriteAssistantUrgentJumpsAheadOfNormalQueueAndPreservesOrder(t *testing.T) {
	n, p, f := queueTestProc(t, "normal-1", "normal-2")
	f.queueAtOnce = true

	urgent1 := assistantInput{text: "urgent-1", content: []map[string]any{{"type": "text", "text": "urgent-1"}}}
	queued, err := n.writeAssistantUrgent(context.Background(), p, urgent1, false)
	if err != nil || !queued {
		t.Fatalf("writeAssistantUrgent(1) = (queued=%v, err=%v), want (true, nil)", queued, err)
	}
	if got := queuedNow(p); !slices.Equal(got, []string{"urgent-1", "normal-1", "normal-2"}) {
		t.Fatalf("queue after urgent-1 = %q, want [urgent-1 normal-1 normal-2]", got)
	}

	// Second urgent message stays behind earlier urgent-1 (FIFO among urgent) and ahead of normal messages.
	urgent2 := assistantInput{text: "urgent-2", content: []map[string]any{{"type": "text", "text": "urgent-2"}}}
	queued, err = n.writeAssistantUrgent(context.Background(), p, urgent2, false)
	if err != nil || !queued {
		t.Fatalf("writeAssistantUrgent(2) = (queued=%v, err=%v), want (true, nil)", queued, err)
	}
	if got := queuedNow(p); !slices.Equal(got, []string{"urgent-1", "urgent-2", "normal-1", "normal-2"}) {
		t.Fatalf("queue after urgent-2 = %q, want [urgent-1 urgent-2 normal-1 normal-2]", got)
	}
}

func TestWriteAssistantUrgentSendNowInterruptsAndPreservesNormalQueue(t *testing.T) {
	n, p, f := queueTestProc(t, "normal-1", "normal-2")
	f.queueAtOnce = true
	f.sendNow = "sent"

	urgent := assistantInput{text: "urgent-now", content: []map[string]any{{"type": "text", "text": "urgent-now"}}}
	queued, err := n.writeAssistantUrgent(context.Background(), p, urgent, true)
	if err != nil || queued {
		t.Fatalf("writeAssistantUrgent(sendNow) = (queued=%v, err=%v), want (false, nil)", queued, err)
	}
	reqs := f.requests()
	var sawInterruptSendNow bool
	for _, r := range reqs {
		if r["subtype"] == "interrupt" && r["send_now"] == true {
			sawInterruptSendNow = true
		}
	}
	if !sawInterruptSendNow {
		t.Fatalf("expected interrupt control with send_now=true, got %+v", reqs)
	}
	// Cancelled normal messages must be re-enqueued behind urgent-now.
	lines := f.userLines()
	var texts []string
	for _, l := range lines {
		texts = append(texts, l.text)
	}
	// Initial normal-1, normal-2, then urgent-now, then re-enqueued normal-1, normal-2.
	if len(texts) < 5 || texts[2] != "urgent-now" || texts[3] != "normal-1" || texts[4] != "normal-2" {
		t.Fatalf("unexpected write order: %q", texts)
	}
}

func TestWriteAssistantUrgentUnsupportedControlDoesNotDropOrKill(t *testing.T) {
	n, p, f := queueTestProc(t, "normal-1")
	f.refuse = "unknown control subtype"

	urgent := assistantInput{text: "urgent-1", content: []map[string]any{{"type": "text", "text": "urgent-1"}}}
	_, err := n.writeAssistantUrgent(context.Background(), p, urgent, false)
	if !errors.Is(err, errUrgentQueueUnsupported) {
		t.Fatalf("err = %v, want errUrgentQueueUnsupported", err)
	}
	if !p.alive() {
		t.Fatal("unsupported control killed the running process")
	}
	if got := queuedNow(p); !slices.Equal(got, []string{"normal-1"}) {
		t.Fatalf("existing queued message lost: %q", got)
	}
}

func TestNodeSessionA2ASendUrgentQueueAndInterrupt(t *testing.T) {
	t.Run("busy runtime session interrupted without StopUser and accepts urgent send after settle", func(t *testing.T) {
		n, hub := runtimeNode(t)
		assistantHub(hub)
		host := dialRuntime(t, n, assistantRuntimeHello())
		sid := startedAssistant(t, n, host)
		cwd := identity.AssistantDir(n.home)

		if err := host.peer.Notify("runtime.sessions", map[string]any{
			"sessions": []map[string]any{{
				"session_id": sid,
				"cwd":        cwd,
				"status":     proto.StatusWorking,
			}},
		}); err != nil {
			t.Fatal(err)
		}
		waitFor(t, "runtime assistant listed working", func() bool {
			row, ok := listed(t, n)[sid]
			return ok && row.Status == proto.StatusWorking
		})

		// Default (no urgent priority): still refused with a2a_session_busy.
		if _, err := nodeCall(t, n, "session.a2a.send", map[string]any{
			"session_id":    sid,
			"text":          "normal while busy",
			"client_msg_id": "a2a-norm-1",
		}); rpcCode(err) != "a2a_session_busy" {
			t.Fatalf("default busy send err = %v, want a2a_session_busy", err)
		}

		// Urgent interrupt: forwards session.interrupt to runtime, does NOT set StopUser, returns a2a_turn_interrupted.
		beforeInt := len(host.got("session.interrupt"))
		if _, err := nodeCall(t, n, "session.a2a.send", map[string]any{
			"session_id":    sid,
			"text":          "urgent interrupt",
			"client_msg_id": "a2a-urg-1",
			"a2a_priority":  "urgent",
			"a2a_interrupt": true,
		}); rpcCode(err) != "a2a_turn_interrupted" {
			t.Fatalf("urgent interrupt err = %v, want a2a_turn_interrupted", err)
		}
		if len(host.got("session.interrupt")) != beforeInt+1 {
			t.Fatalf("runtime did not receive session.interrupt: %v", host.got("session.interrupt"))
		}
		if cause := n.stopCause(sid); cause == proto.StopUser {
			t.Fatalf("urgent interrupt must not record StopUser (got %q)", cause)
		}

		// Once runtime settles to idle after interrupt, urgent send delivers cleanly.
		if err := host.peer.Notify("runtime.sessions", map[string]any{
			"sessions": []map[string]any{{
				"session_id": sid,
				"cwd":        cwd,
				"status":     proto.StatusIdle,
			}},
		}); err != nil {
			t.Fatal(err)
		}
		waitFor(t, "runtime assistant listed idle after interrupt", func() bool {
			row, ok := listed(t, n)[sid]
			return ok && row.Status == proto.StatusIdle
		})
		beforeSend := len(host.got("session.send"))
		if _, err := nodeCall(t, n, "session.a2a.send", map[string]any{
			"session_id":    sid,
			"text":          "urgent after settle",
			"client_msg_id": "a2a-urg-1",
			"a2a_priority":  "urgent",
		}); err != nil {
			t.Fatalf("urgent send after interrupted settle failed: %v", err)
		}
		got := host.got("session.send")
		if len(got) != beforeSend+1 || !strings.Contains(string(got[len(got)-1]), "urgent after settle") {
			t.Fatalf("runtime did not receive urgent message after settle: %v", got)
		}
	})

	t.Run("busy headless claude accepts urgent front-queue and send_now via session.a2a.send", func(t *testing.T) {
		n, _ := runtimeNode(t)
		f := &fakeClaudeIn{taken: map[string]bool{}, queueAtOnce: true, sendNow: "sent"}
		cwd := identity.AssistantDir(n.home)
		p := &assistantProc{id: queueTestID, cwd: cwd, agent: "claude", stdin: f, exited: make(chan struct{}), busy: true}
		f.p = p
		n.mu.Lock()
		n.procs[queueTestID] = p
		n.mu.Unlock()
		writeQueued(t, n, p, f, "normal-queued")
		n.state.put(queueTestID, sessionState{Launcher: "claude", Cwd: cwd, OriginKnown: true})

		// Urgent queue-front (no interrupt): returns queued=true and jumps ahead of normal-queued.
		raw, err := nodeCall(t, n, "session.a2a.send", map[string]any{
			"session_id":    queueTestID,
			"text":          "urgent-front",
			"client_msg_id": "a2a-cl-1",
			"a2a_priority":  "urgent",
		})
		if err != nil {
			t.Fatalf("urgent front-queue via session.a2a.send failed: %v", err)
		}
		var res map[string]any
		_ = json.Unmarshal(raw, &res)
		if res["queued"] != true {
			t.Fatalf("urgent front-queue response = %s, want queued=true", string(raw))
		}
		if got := queuedNow(p); !slices.Equal(got, []string{"urgent-front", "normal-queued"}) {
			t.Fatalf("queue after session.a2a.send urgent = %q", got)
		}

		// Urgent interrupt (send_now): returns ok without queued=true and sends interrupt(send_now=true).
		raw, err = nodeCall(t, n, "session.a2a.send", map[string]any{
			"session_id":    queueTestID,
			"text":          "urgent-send-now",
			"client_msg_id": "a2a-cl-2",
			"a2a_priority":  "urgent",
			"a2a_interrupt": true,
		})
		if err != nil {
			t.Fatalf("urgent interrupt via session.a2a.send failed: %v", err)
		}
		res = nil
		_ = json.Unmarshal(raw, &res)
		if res["queued"] == true {
			t.Fatalf("urgent send_now should not report queued=true: %s", string(raw))
		}
		if cause := n.stopCause(queueTestID); cause == proto.StopUser {
			t.Fatalf("urgent send_now must not set StopUser (got %q)", cause)
		}
	})
}
