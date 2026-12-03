package assistant

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/nwverse/persona/server/internal/assistantwire"
	"github.com/nwverse/persona/server/internal/proto"
	"github.com/nwverse/persona/server/internal/rpc"
)

func a2aPriorityFixture(t *testing.T, cfg assistantwire.A2AConfig) (*Service, *a2aTestHub, *memA2AStore, assistantwire.A2AConfig, a2aCaller, a2aRef) {
	t.Helper()
	st := newMemA2AStore()
	f := newFakeHub()
	h := &a2aTestHub{fakeHub: f}
	if cfg.Machines == nil {
		cfg.Machines = []string{"mac", "box"}
	}
	if cfg.PublicURL == "" {
		cfg.PublicURL = "https://persona.example.com"
	}
	f.hello.Agents.A2A = cfg
	f.hello.Assistant.MachineID, f.hello.Assistant.Machines = "mac", []string{"mac"}
	from := a2aRef{"mac", "caller-0001"}
	to := a2aRef{"box", "runtime.worker-0001"}
	f.sessions[from.Machine] = []proto.Session{
		{SessionID: from.Session, Status: proto.StatusIdle, Agent: "codex"},
		{SessionID: "main-0001", Assistant: true, Status: proto.StatusIdle, Agent: "claude"},
	}
	f.sessions[to.Machine] = []proto.Session{
		{SessionID: to.Session, Status: proto.StatusIdle, Agent: "pi",
			SourceKind: "runtime", Capabilities: &proto.SessionCapabilities{Send: true, Read: true}},
	}
	s := New(Options{Hub: h, Store: func() Store { return st }, Logf: testLogf(t)})
	setSettings(t, s, func(v *Settings) {
		v.MachineID = from.Machine
		v.Main = "main-0001"
	})
	return s, h, st, cfg, a2aSessionCaller(from), to
}

func a2aProcessMem(t *testing.T, s *Service, st *memA2AStore, cfg assistantwire.A2AConfig, id string) *a2aTask {
	t.Helper()
	ctx := t.Context()
	task, err := decodeA2A(st.A2AGet(ctx, id))
	if err != nil || task == nil {
		t.Fatalf("get task %s: %v %v", id, task, err)
	}
	if err := s.a2aProcess(ctx, st, cfg, task); err != nil {
		t.Fatalf("process task %s: %v", id, err)
	}
	task, err = decodeA2A(st.A2AGet(ctx, id))
	if err != nil || task == nil {
		t.Fatalf("reload task %s: %v %v", id, task, err)
	}
	return task
}

type a2aCustomSendHub struct {
	*a2aTestHub
	onSend func(call DeviceCall) (json.RawMessage, error)
}

func (h *a2aCustomSendHub) DeviceCall(ctx context.Context, call DeviceCall) (json.RawMessage, error) {
	if call.Method == "session.a2a.send" && h.onSend != nil {
		h.mu.Lock()
		h.sends = append(h.sends, call)
		h.mu.Unlock()
		return h.onSend(call)
	}
	return h.a2aTestHub.DeviceCall(ctx, call)
}

func TestA2APriorityDefaultSwitchesOffPreservesFIFOAndNoAlert(t *testing.T) {
	s, h, st, cfg, caller, target := a2aPriorityFixture(t, assistantwire.A2AConfig{})
	ctx := t.Context()
	if cfg.PriorityQueueEnabled() || cfg.UrgentInterruptEnabled() || cfg.QueueAlertAfter() != 0 {
		t.Fatalf("default A2AConfig must keep priority, interrupt, and queue alert off: %+v", cfg)
	}

	first, err := s.a2aStart(ctx, st, cfg, caller, target, "m1", "", "First normal.", true, nil)
	if err != nil {
		t.Fatal(err)
	}
	first = a2aProcessMem(t, s, st, cfg, first.ID)
	if first.State != a2aWorking {
		t.Fatalf("first state = %s, want working", first.State)
	}

	second, err := s.a2aStart(ctx, st, cfg, caller, target, "m2", "", "Second normal.", true, nil)
	if err != nil || second.State != a2aQueued {
		t.Fatalf("second = %+v, err=%v", second, err)
	}
	// Requesting p0 + interrupt while switches are off degrades to standard FIFO without interrupting.
	third, err := s.a2aStart(ctx, st, cfg, caller, target, "m3", "", "Third requested p0.", true, nil,
		a2aSendOptions{Priority: "p0", Interrupt: true})
	if err != nil {
		t.Fatal(err)
	}
	if third.State != a2aQueued || third.Priority != "" || third.Interrupt {
		t.Fatalf("switches off did not preserve default normal FIFO: %+v", third)
	}

	now, mu := a2aVirtualClock(s, time.Now().UTC().Add(20*time.Minute))
	_ = now
	mu.Lock()
	mu.Unlock()
	third = a2aProcessMem(t, s, st, cfg, third.ID)
	if len(third.Events) != 1 || third.view().QueueAlerted {
		t.Fatalf("queue alert fired with QueueAlertMinutes=0: %+v", third.Events)
	}

	// Completing first must promote second (FIFO), NOT third.
	first, err = s.a2aMutate(ctx, st, cfg, a2aSessionCaller(target), first.ID, func(tk *a2aTask) (bool, error) {
		return a2aReport(tk, target, "done-1", a2aComplete, "Done first.")
	})
	if err != nil {
		t.Fatal(err)
	}
	secondNow, _ := decodeA2A(st.A2AGet(ctx, second.ID))
	thirdNow, _ := decodeA2A(st.A2AGet(ctx, third.ID))
	if secondNow.State != a2aSubmitted || thirdNow.State != a2aQueued {
		t.Fatalf("FIFO broken with switches off: second=%s third=%s (sends=%d)", secondNow.State, thirdNow.State, len(h.sentCalls()))
	}
}

func TestA2APriorityValidationAndOwnerAuthorization(t *testing.T) {
	on := true
	cfg := assistantwire.A2AConfig{PriorityQueue: &on, UrgentInterrupt: &on}
	s, _, st, cfg, caller, target := a2aPriorityFixture(t, cfg)
	ctx := t.Context()

	if _, err := s.a2aStart(ctx, st, cfg, caller, target, "bad-prio", "", "Text.", true, nil,
		a2aSendOptions{Priority: "critical"}); !errors.Is(err, errA2AInvalid) {
		t.Fatalf("invalid priority err = %v, want errA2AInvalid", err)
	}
	if _, err := s.a2aStart(ctx, st, cfg, caller, target, "bad-int", "", "Text.", true, nil,
		a2aSendOptions{Interrupt: true}); !errors.Is(err, errA2AInvalid) {
		t.Fatalf("interrupt without urgent err = %v, want errA2AInvalid", err)
	}
	if _, err := s.a2aStart(ctx, st, cfg, caller, target, "spoof-owner", "", "Text.", true, nil,
		a2aSendOptions{OwnerAuthorized: true}); !errors.Is(err, errA2AInvalid) {
		t.Fatalf("non-main caller owner_authorized err = %v, want errA2AInvalid", err)
	}
	if _, err := s.a2aStart(ctx, st, cfg, caller, a2aRef{Machine: "box"}, "launch-int", "", "Text.", true,
		&a2aLaunch{CWD: "/tmp/work", Pending: true}, a2aSendOptions{Priority: "p0", Interrupt: true}); !errors.Is(err, errA2AInvalid) {
		t.Fatalf("interrupt on launch err = %v, want errA2AInvalid", err)
	}

	// Main conversation and owner device are both owner-authorized and auto-promote priority to urgent.
	mainCaller := a2aSessionCaller(a2aRef{"mac", "main-0001"})
	tk, err := s.a2aStart(ctx, st, cfg, mainCaller, target, "main-owner", "", "Owner urgent.", true, nil,
		a2aSendOptions{OwnerAuthorized: true, Interrupt: true})
	if err != nil {
		t.Fatalf("main conversation owner_authorized failed: %v", err)
	}
	if tk.Priority != a2aPriorityUrgent || !tk.OwnerAuthorized || !tk.Interrupt {
		t.Fatalf("owner_authorized flags not applied: %+v", tk)
	}
	// Exact idempotent retry succeeds; changed flags return errA2ADuplicate.
	again, err := s.a2aStart(ctx, st, cfg, mainCaller, target, "main-owner", "", "Owner urgent.", true, nil,
		a2aSendOptions{OwnerAuthorized: true, Interrupt: true})
	if err != nil || again.ID != tk.ID {
		t.Fatalf("idempotent retry failed: %+v %v", again, err)
	}
	if _, err := s.a2aStart(ctx, st, cfg, mainCaller, target, "main-owner", "", "Owner urgent.", true, nil,
		a2aSendOptions{Priority: "normal"}); !errors.Is(err, errA2ADuplicate) {
		t.Fatalf("mismatched priority retry err = %v, want errA2ADuplicate", err)
	}

	devCaller := a2aCaller{Owner: "device:phone-1"}
	devTask, err := s.a2aStart(ctx, st, cfg, devCaller, target, "dev-owner", "", "Device urgent.", false, nil,
		a2aSendOptions{OwnerAuthorized: true})
	if err != nil || devTask.Priority != a2aPriorityUrgent || !devTask.OwnerAuthorized {
		t.Fatalf("device caller owner_authorized = %+v, err=%v", devTask, err)
	}
}

func TestA2AUrgentJumpsQueueAheadOfNormalTasks(t *testing.T) {
	t.Run("urgent tasks promote ahead of normal queued tasks with FIFO within tier", func(t *testing.T) {
		on := true
		s, _, st, cfg, caller, target := a2aPriorityFixture(t, assistantwire.A2AConfig{PriorityQueue: &on})
		ctx := t.Context()

		first, err := s.a2aStart(ctx, st, cfg, caller, target, "a1", "", "Active work.", true, nil)
		if err != nil {
			t.Fatal(err)
		}
		first = a2aProcessMem(t, s, st, cfg, first.ID)

		normal1, err := s.a2aStart(ctx, st, cfg, caller, target, "n1", "", "Normal 1.", true, nil)
		if err != nil {
			t.Fatal(err)
		}
		urgent1, err := s.a2aStart(ctx, st, cfg, caller, target, "u1", "", "Urgent 1.", true, nil, a2aSendOptions{Priority: "p0"})
		if err != nil {
			t.Fatal(err)
		}
		normal2, err := s.a2aStart(ctx, st, cfg, caller, target, "n2", "", "Normal 2.", true, nil)
		if err != nil {
			t.Fatal(err)
		}
		urgent2, err := s.a2aStart(ctx, st, cfg, caller, target, "u2", "", "Urgent 2.", true, nil, a2aSendOptions{Priority: "urgent"})
		if err != nil {
			t.Fatal(err)
		}
		if urgent1.State != a2aQueued || !strings.Contains(urgent1.view().WaitingReason, "urgent priority") {
			t.Fatalf("urgent1 view = %+v", urgent1.view())
		}

		complete := func(id, msgID string) {
			t.Helper()
			if _, err := s.a2aMutate(ctx, st, cfg, a2aSessionCaller(target), id, func(tk *a2aTask) (bool, error) {
				return a2aReport(tk, target, msgID, a2aComplete, "done")
			}); err != nil {
				t.Fatalf("complete %s: %v", id, err)
			}
		}

		// Complete active -> urgent1 promoted first.
		complete(first.ID, "r1")
		u1, _ := decodeA2A(st.A2AGet(ctx, urgent1.ID))
		u2, _ := decodeA2A(st.A2AGet(ctx, urgent2.ID))
		n1, _ := decodeA2A(st.A2AGet(ctx, normal1.ID))
		if u1.State != a2aSubmitted || u2.State != a2aQueued || n1.State != a2aQueued {
			t.Fatalf("after first done: u1=%s u2=%s n1=%s", u1.State, u2.State, n1.State)
		}

		// Complete urgent1 -> urgent2 promoted second (FIFO among urgent).
		u1 = a2aProcessMem(t, s, st, cfg, u1.ID)
		complete(u1.ID, "r2")
		u2, _ = decodeA2A(st.A2AGet(ctx, urgent2.ID))
		n1, _ = decodeA2A(st.A2AGet(ctx, normal1.ID))
		if u2.State != a2aSubmitted || n1.State != a2aQueued {
			t.Fatalf("after urgent1 done: u2=%s n1=%s", u2.State, n1.State)
		}

		// Complete urgent2 -> normal1 promoted third, normal2 still queued.
		u2 = a2aProcessMem(t, s, st, cfg, u2.ID)
		complete(u2.ID, "r3")
		n1, _ = decodeA2A(st.A2AGet(ctx, normal1.ID))
		n2, _ := decodeA2A(st.A2AGet(ctx, normal2.ID))
		if n1.State != a2aSubmitted || n2.State != a2aQueued {
			t.Fatalf("after urgent2 done: n1=%s n2=%s", n1.State, n2.State)
		}
	})

	t.Run("urgent task preempts unsent normal submitted head immediately", func(t *testing.T) {
		on := true
		s, h, st, cfg, caller, target := a2aPriorityFixture(t, assistantwire.A2AConfig{PriorityQueue: &on})
		ctx := t.Context()
		setStatus(h.fakeHub, target.Machine, target.Session, proto.StatusWorking)

		normal, err := s.a2aStart(ctx, st, cfg, caller, target, "head-normal", "", "Normal waiting.", true, nil)
		if err != nil || normal.State != a2aSubmitted {
			t.Fatalf("normal = %+v err=%v", normal, err)
		}
		urgent, err := s.a2aStart(ctx, st, cfg, caller, target, "jump-urgent", "", "P0 jump.", true, nil, a2aSendOptions{Priority: "p0"})
		if err != nil {
			t.Fatal(err)
		}
		normalAfter, _ := decodeA2A(st.A2AGet(ctx, normal.ID))
		if urgent.State != a2aSubmitted || normalAfter.State != a2aQueued {
			t.Fatalf("urgent did not take unsent normal head: urgent=%s normal=%s", urgent.State, normalAfter.State)
		}
		setStatus(h.fakeHub, target.Machine, target.Session, proto.StatusIdle)
		urgent = a2aProcessMem(t, s, st, cfg, urgent.ID)
		if urgent.State != a2aWorking || len(h.sentCalls()) != 1 || !strings.Contains(string(h.sentCalls()[0].Params), "P0 jump.") {
			t.Fatalf("urgent did not deliver first: %+v sends=%+v", urgent, h.sentCalls())
		}
	})
}

func TestA2AUrgentInterruptPreemptsBusyTurnAndActiveTask(t *testing.T) {
	t.Run("interrupts busy non-claude session once and delivers after settle", func(t *testing.T) {
		on := true
		cfg := assistantwire.A2AConfig{PriorityQueue: &on, UrgentInterrupt: &on}
		s, h, st, cfg, caller, target := a2aPriorityFixture(t, cfg)
		ctx := t.Context()
		setStatus(h.fakeHub, target.Machine, target.Session, proto.StatusWorking)

		task, err := s.a2aStart(ctx, st, cfg, caller, target, "int-1", "", "Stop and handle P0.", true, nil,
			a2aSendOptions{Priority: "p0", Interrupt: true})
		if err != nil {
			t.Fatal(err)
		}
		h.sendErr = &rpc.Error{Code: "a2a_turn_interrupted", Message: "interrupted", Data: json.RawMessage(`{"delivered":"none"}`)}
		task = a2aProcessMem(t, s, st, cfg, task.ID)
		if task.State != a2aSubmitted || task.Events[0].Delivery != a2aQueued ||
			task.Events[0].InterruptedAt.IsZero() || task.Events[0].DeliveryReason != a2aTurnInterruptedWaitingReason {
			t.Fatalf("after a2a_turn_interrupted: %+v", task)
		}
		if len(h.sentCalls()) != 1 || !strings.Contains(string(h.sentCalls()[0].Params), `"a2a_interrupt":true`) {
			t.Fatalf("first send did not request a2a_interrupt: %+v", h.sentCalls())
		}

		// While still working (settling), do NOT spam a second interrupt.
		task = a2aProcessMem(t, s, st, cfg, task.ID)
		if len(h.sentCalls()) != 1 {
			t.Fatalf("spammed interrupt while waiting to settle: sends=%d", len(h.sentCalls()))
		}

		// Once settled into StatusInterrupted, urgent task delivers immediately without re-interrupting.
		h.sendErr = nil
		setStatus(h.fakeHub, target.Machine, target.Session, proto.StatusInterrupted)
		task = a2aProcessMem(t, s, st, cfg, task.ID)
		if task.State != a2aWorking || task.Events[0].Delivery != a2aDelivered || len(h.sentCalls()) != 2 {
			t.Fatalf("urgent task did not deliver after interrupted settle: %+v sends=%d", task, len(h.sentCalls()))
		}
		if strings.Contains(string(h.sentCalls()[1].Params), `"a2a_interrupt":true`) {
			t.Fatalf("follow-up delivery re-sent a2a_interrupt: %s", string(h.sentCalls()[1].Params))
		}
	})

	t.Run("interrupting urgent task preempts active normal task and notifies its sender", func(t *testing.T) {
		on := true
		cfg := assistantwire.A2AConfig{PriorityQueue: &on, UrgentInterrupt: &on}
		s, h, st, cfg, caller, target := a2aPriorityFixture(t, cfg)
		ctx := t.Context()

		normal, err := s.a2aStart(ctx, st, cfg, caller, target, "norm-active", "", "Long normal task.", true, nil)
		if err != nil {
			t.Fatal(err)
		}
		normal = a2aProcessMem(t, s, st, cfg, normal.ID)
		if normal.State != a2aWorking {
			t.Fatalf("normal state = %s, want working", normal.State)
		}

		setStatus(h.fakeHub, target.Machine, target.Session, proto.StatusWorking)
		urgent, err := s.a2aStart(ctx, st, cfg, caller, target, "p0-preempt", "", "Urgent takeover.", true, nil,
			a2aSendOptions{Priority: "p0", Interrupt: true})
		if err != nil || urgent.State != a2aQueued {
			t.Fatalf("urgent = %+v err=%v", urgent, err)
		}

		// Processing queued urgent task preempts normal active task and promotes urgent to submitted.
		urgent = a2aProcessMem(t, s, st, cfg, urgent.ID)
		normalAfter, _ := decodeA2A(st.A2AGet(ctx, normal.ID))
		if normalAfter.State != a2aFailed || !strings.Contains(normalAfter.Events[len(normalAfter.Events)-1].Text, "Preempted by urgent A2A task") {
			t.Fatalf("active normal task not preempted cleanly: %+v", normalAfter)
		}
		if urgent.State != a2aSubmitted {
			t.Fatalf("urgent state after preemption = %s, want submitted", urgent.State)
		}

		// Next process delivers urgent task to busy target with a2a_interrupt: true.
		urgent = a2aProcessMem(t, s, st, cfg, urgent.ID)
		if urgent.State != a2aWorking || len(h.sentCalls()) != 2 || !strings.Contains(string(h.sentCalls()[1].Params), `"a2a_interrupt":true`) {
			t.Fatalf("urgent delivery after preemption failed: %+v sends=%+v", urgent, h.sentCalls())
		}
	})

	t.Run("active owner turn blocks peer p0 interrupt but allows owner_authorized interrupt", func(t *testing.T) {
		on := true
		cfg := assistantwire.A2AConfig{PriorityQueue: &on, UrgentInterrupt: &on}
		s, h, st, cfg, caller, _ := a2aPriorityFixture(t, cfg)
		ctx := t.Context()
		assistantTarget := a2aRef{"mac", "side-assist"}
		h.fakeHub.sessions["mac"] = append(h.fakeHub.sessions["mac"],
			proto.Session{SessionID: assistantTarget.Session, Assistant: true, Status: proto.StatusWorking, Agent: "claude"})
		s.userSpoke(assistantTarget.Session)

		peerTask, err := s.a2aStart(ctx, st, cfg, caller, assistantTarget, "peer-p0", "", "Peer P0.", true, nil,
			a2aSendOptions{Priority: "p0", Interrupt: true})
		if err != nil {
			t.Fatal(err)
		}
		peerTask = a2aProcessMem(t, s, st, cfg, peerTask.ID)
		if len(h.sentCalls()) != 0 || peerTask.Events[0].DeliveryReason != a2aOwnerTurnWaitingReason {
			t.Fatalf("peer p0 bypassed active owner turn: sends=%d task=%+v", len(h.sentCalls()), peerTask)
		}
		// Cancel peer task so main's owner-authorized interrupt becomes active.
		if _, err := s.a2aMutate(ctx, st, cfg, caller, peerTask.ID, a2aCancel); err != nil {
			t.Fatal(err)
		}

		mainCaller := a2aSessionCaller(a2aRef{"mac", "main-0001"})
		ownerTask, err := s.a2aStart(ctx, st, cfg, mainCaller, assistantTarget, "owner-int", "", "Owner override.", true, nil,
			a2aSendOptions{OwnerAuthorized: true, Interrupt: true})
		if err != nil {
			t.Fatal(err)
		}
		ownerTask = a2aProcessMem(t, s, st, cfg, ownerTask.ID)
		if len(h.sentCalls()) != 1 || ownerTask.State != a2aWorking || !strings.Contains(string(h.sentCalls()[0].Params), `"a2a_interrupt":true`) {
			t.Fatalf("owner_authorized interrupt did not bypass owner turn: sends=%d task=%+v", len(h.sentCalls()), ownerTask)
		}
	})

	t.Run("busy claude assistant accepts urgent front-queue send returning queued", func(t *testing.T) {
		on := true
		cfg := assistantwire.A2AConfig{PriorityQueue: &on}
		s, baseHub, st, cfg, caller, _ := a2aPriorityFixture(t, cfg)
		custom := &a2aCustomSendHub{
			a2aTestHub: baseHub,
			onSend: func(call DeviceCall) (json.RawMessage, error) {
				return json.RawMessage(`{"ok":true,"queued":true}`), nil
			},
		}
		s.hub = custom
		ctx := t.Context()
		claudeTarget := a2aRef{"mac", "claude-assist"}
		baseHub.fakeHub.sessions["mac"] = append(baseHub.fakeHub.sessions["mac"],
			proto.Session{SessionID: claudeTarget.Session, Assistant: true, Status: proto.StatusWorking, Agent: "claude"})

		tk, err := s.a2aStart(ctx, st, cfg, caller, claudeTarget, "claude-q", "", "Front queue P0.", true, nil,
			a2aSendOptions{Priority: "p0"})
		if err != nil {
			t.Fatal(err)
		}
		tk = a2aProcessMem(t, s, st, cfg, tk.ID)
		if tk.Events[0].Delivery != a2aSending || len(baseHub.sentCalls()) != 1 {
			t.Fatalf("claude urgent front-queue = %+v sends=%d", tk, len(baseHub.sentCalls()))
		}
		params := string(baseHub.sentCalls()[0].Params)
		if !strings.Contains(params, `"a2a_priority":"urgent"`) || strings.Contains(params, `"a2a_interrupt":true`) {
			t.Fatalf("unexpected claude front-queue params: %s", params)
		}
	})
}

func TestA2AQueueTimeoutReminderAlertsSenderOnceAndDiscardsStale(t *testing.T) {
	t.Run("alerts sender once while queued behind active task", func(t *testing.T) {
		cfg := assistantwire.A2AConfig{QueueAlertMinutes: 5}
		s, h, st, cfg, caller, target := a2aPriorityFixture(t, cfg)
		ctx := t.Context()
		now, mu := a2aVirtualClock(s, time.Now().UTC())

		first, err := s.a2aStart(ctx, st, cfg, caller, target, "active-1", "", "Active.", true, nil)
		if err != nil {
			t.Fatal(err)
		}
		first = a2aProcessMem(t, s, st, cfg, first.ID)

		queued, err := s.a2aStart(ctx, st, cfg, caller, target, "wait-1", "", "Waiting in queue.", true, nil)
		if err != nil || queued.State != a2aQueued {
			t.Fatalf("queued = %+v err=%v", queued, err)
		}

		// Before threshold (4 minutes): no alert.
		mu.Lock()
		*now = queued.Events[0].At.Add(4 * time.Minute)
		mu.Unlock()
		queued = a2aProcessMem(t, s, st, cfg, queued.ID)
		if queued.view().QueueAlerted || len(queued.Events) != 1 {
			t.Fatalf("alert fired before 5m threshold: %+v", queued.Events)
		}

		// Past threshold (6 minutes): records alert event and marks QueueAlerted.
		mu.Lock()
		*now = queued.Events[0].At.Add(6 * time.Minute)
		mu.Unlock()
		queued = a2aProcessMem(t, s, st, cfg, queued.ID)
		if !queued.view().QueueAlerted || queued.wire(nil, false).Metadata["personaQueueAlerted"] != true {
			t.Fatalf("queue alert not recorded on view/wire: view=%+v meta=%+v", queued.view(), queued.wire(nil, false).Metadata)
		}
		if len(queued.Events) != 2 || !queued.Events[1].QueueTimeout || queued.Events[1].Delivery != a2aQueued {
			t.Fatalf("alert event not queued for sender: %+v", queued.Events)
		}

		// Next process delivers reminder to sending session (caller is idle).
		queued = a2aProcessMem(t, s, st, cfg, queued.ID)
		sends := h.sentCalls()
		if len(sends) != 2 || sends[1].Device != caller.Ref.Machine ||
			!strings.Contains(string(sends[1].Params), "has waited 6m without delivery") {
			t.Fatalf("sender did not receive queue timeout reminder: %+v", sends)
		}
		if queued.Events[1].Delivery != a2aDelivered {
			t.Fatalf("alert delivery state = %s, want delivered", queued.Events[1].Delivery)
		}

		// Subsequent ticks do NOT send duplicate reminders.
		mu.Lock()
		*now = queued.Events[0].At.Add(15 * time.Minute)
		mu.Unlock()
		queued = a2aProcessMem(t, s, st, cfg, queued.ID)
		if len(h.sentCalls()) != 2 || len(queued.Events) != 2 {
			t.Fatalf("duplicate queue timeout reminder sent: sends=%d events=%d", len(h.sentCalls()), len(queued.Events))
		}
	})

	t.Run("alerts sender while submitted task waits on busy target without triggering observe", func(t *testing.T) {
		cfg := assistantwire.A2AConfig{QueueAlertMinutes: 3}
		s, h, st, cfg, caller, target := a2aPriorityFixture(t, cfg)
		ctx := t.Context()
		now, mu := a2aVirtualClock(s, time.Now().UTC())
		setStatus(h.fakeHub, target.Machine, target.Session, proto.StatusWorking)

		tk, err := s.a2aStart(ctx, st, cfg, caller, target, "busy-wait", "", "Waiting for busy.", true, nil)
		if err != nil || tk.State != a2aSubmitted {
			t.Fatalf("tk = %+v err=%v", tk, err)
		}
		mu.Lock()
		*now = tk.Events[0].At.Add(4 * time.Minute)
		mu.Unlock()
		tk = a2aProcessMem(t, s, st, cfg, tk.ID)
		if len(tk.Events) != 2 || !tk.Events[1].QueueTimeout {
			t.Fatalf("submitted waiting task did not record timeout alert: %+v", tk.Events)
		}
		// Next process tries target (still busy -> no change) and still delivers reminder to sender!
		tk = a2aProcessMem(t, s, st, cfg, tk.ID)
		if tk.State != a2aSubmitted || tk.Events[0].Delivery != a2aQueued || tk.Events[1].Delivery != a2aDelivered {
			t.Fatalf("reminder blocked by pending message event: %+v", tk)
		}
		if len(h.sentCalls()) != 1 || h.sentCalls()[0].Device != caller.Ref.Machine {
			t.Fatalf("unexpected sends: %+v", h.sentCalls())
		}
	})

	t.Run("discards stale queued reminder when message delivers before reminder is sent", func(t *testing.T) {
		cfg := assistantwire.A2AConfig{QueueAlertMinutes: 3}
		s, h, st, cfg, caller, target := a2aPriorityFixture(t, cfg)
		ctx := t.Context()
		now, mu := a2aVirtualClock(s, time.Now().UTC())
		setStatus(h.fakeHub, caller.Ref.Machine, caller.Ref.Session, proto.StatusWorking)
		setStatus(h.fakeHub, target.Machine, target.Session, proto.StatusWorking)

		tk, err := s.a2aStart(ctx, st, cfg, caller, target, "discard-alert", "", "Delivers before alert reaches sender.", true, nil)
		if err != nil {
			t.Fatal(err)
		}
		mu.Lock()
		*now = tk.Events[0].At.Add(5 * time.Minute)
		mu.Unlock()
		tk = a2aProcessMem(t, s, st, cfg, tk.ID)
		if len(tk.Events) != 2 || tk.Events[1].Delivery != a2aQueued {
			t.Fatalf("alert not queued: %+v", tk.Events)
		}
		// Target becomes idle before sender reads the reminder -> message delivers and stale reminder is discarded.
		setStatus(h.fakeHub, target.Machine, target.Session, proto.StatusIdle)
		tk = a2aProcessMem(t, s, st, cfg, tk.ID)
		if tk.State != a2aWorking || tk.Events[0].Delivery != a2aDelivered || tk.Events[1].Delivery != a2aDiscarded {
			t.Fatalf("stale queue alert was not discarded on delivery: %+v", tk.Events)
		}
	})
}
