package assistant

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/nwverse/persona/server/internal/assistantwire"
	"github.com/nwverse/persona/server/internal/db"
	"github.com/nwverse/persona/server/internal/proto"
)

type preAdmissionTestStore struct {
	*planMemStore
	afterCreate  func()
	onGetSetting func(key string)
	queueRunErr  error
	queueRunHook func()
}

func (st *preAdmissionTestStore) Setting(ctx context.Context, key string, out any) (bool, error) {
	if st.onGetSetting != nil {
		st.onGetSetting(key)
	}
	return st.planMemStore.Setting(ctx, key, out)
}

func newPreAdmissionTestStore() *preAdmissionTestStore {
	return &preAdmissionTestStore{
		planMemStore: &planMemStore{
			memStore: &memStore{},
			plans:    map[string]db.TaskPlanRow{},
		},
	}
}

func (st *preAdmissionTestStore) CreateTaskPlan(ctx context.Context, p db.TaskPlanRow) error {
	if err := st.planMemStore.CreateTaskPlan(ctx, p); err != nil {
		return err
	}
	if st.afterCreate != nil {
		st.afterCreate()
	}
	return nil
}

func (st *preAdmissionTestStore) UpdateTaskPlan(_ context.Context, id, from, to string, tasks json.RawMessage, at time.Time) (bool, error) {
	st.pmu.Lock()
	defer st.pmu.Unlock()
	p, ok := st.plans[id]
	if !ok || p.State != from {
		return false, nil
	}
	p.State, p.Tasks, p.UpdatedAt = to, tasks, at
	st.plans[id] = p
	return true, nil
}

func (st *preAdmissionTestStore) OpenTaskPlans(_ context.Context) ([]db.TaskPlanRow, error) {
	st.pmu.Lock()
	defer st.pmu.Unlock()
	var out []db.TaskPlanRow
	for _, p := range st.plans {
		if p.State == planOpen {
			out = append(out, p)
		}
	}
	return out, nil
}

func (st *preAdmissionTestStore) ReadTodoRun(_ context.Context, _ string) (db.TodoRun, error) {
	return db.TodoRun{}, nil
}

func (st *preAdmissionTestStore) QueueTodoRun(_ context.Context, _ string, _ bool, _ *db.TodoRun) (db.TodoRun, error) {
	if st.queueRunHook != nil {
		st.queueRunHook()
	}
	if st.queueRunErr != nil {
		return db.TodoRun{}, st.queueRunErr
	}
	return db.TodoRun{}, nil
}

func TestAutomaticTaskPlanPreAdmissionRefusalLeavesNoFailedCardAndPreservesTrustStreak(t *testing.T) {
	ctx := t.Context()
	const oldSession = "existing-login-agent"
	const distinctEvidence = "Test infrastructure in a separate checkout"
	const acceptSeparation = `{"separate":true,"evidence":"` + distinctEvidence + `"}`
	st := newPreAdmissionTestStore()
	s, f, _ := briefServiceOn(t, st, "Start the login regression work in a separate checkout.")
	s.mainPlansWait = false

	old, err := s.createTodo(ctx, "fix the login crash", "", "conv1", "")
	if err != nil {
		t.Fatal(err)
	}
	if err := s.linkTodoAgent(ctx, old.ID, "box", oldSession, "compiler changes", "/code/other-worktree", "claude"); err != nil {
		t.Fatal(err)
	}
	f.setSessions("box", proto.Session{SessionID: oldSession, MachineID: "box", Agent: "claude",
		Status: proto.StatusIdle, State: proto.StateIdle})
	f.mu.Lock()
	f.hello.Locale = "en"
	f.dispatchSeparation = acceptSeparation
	f.mu.Unlock()
	// Pass initial taskPlanFrom validation, then fail synchronously during admission in startPlanWithReleaseOptions.
	st.afterCreate = sync.OnceFunc(func() {
		f.mu.Lock()
		defer f.mu.Unlock()
		f.dispatchSeparation = `{"separate":false}`
	})

	args := map[string]any{
		"readonly":      false,
		"distinct_from": []TaskDistinctFrom{{TodoID: old.ID, Reason: distinctEvidence}},
		"out_of_bounds": []string{"Leave the compiler checkout alone."},
	}
	refusal, refused := tool(t, s, "task_plan", briefTask(args))
	if !refused || !strings.Contains(refusal, old.ID) || !strings.Contains(refusal, "Nothing was dispatched") {
		t.Fatalf("expected post-save overlap refusal, got refused=%t text=%s", refused, refusal)
	}
	if todoCount(s) != 1 || len(startsOf(f)) != 0 {
		t.Fatalf("refused pre-admission plan created work: todos=%d starts=%d", todoCount(s), len(startsOf(f)))
	}
	items, err := s.rawFeed(ctx, "conv1", time.Time{})
	if err != nil || len(items) != 0 {
		t.Fatalf("pre-admission refusal polluted feed: %+v %v", items, err)
	}
	if pending := listedTaskPlans(t, request(s, http.MethodGet, "/api/v1/task-plans?conversation=conv1", "")); len(pending) != 0 {
		t.Fatalf("pre-admission refusal left an open plan: %+v", pending)
	}
	plans, err := s.conversationPlans(ctx, "conv1")
	if err != nil || len(plans) != 1 || plans[0].State != planDismissed || !planAutomaticStartFailed(plans[0]) {
		t.Fatalf("refused draft should be quietly dismissed: %+v %v", plans, err)
	}

	// A retired refused automatic plan must not reset owner-started trust rule or setup streaks.
	retired := plans[0]
	key := trustKey(retired.Tasks[0])
	ownerStarted := func(id string, at time.Time) *TaskPlan {
		return &TaskPlan{
			ID: id, Conversation: "conv1", State: planStarted, CreatedAt: at, UpdatedAt: at,
			Tasks: []PlanTask{{Title: "Fix the login crash", Machine: retired.Tasks[0].Machine, Cwd: retired.Tasks[0].Cwd, OwnerStarted: true}},
		}
	}
	now := time.Now().UTC()
	seq := []*TaskPlan{ownerStarted("p1", now.Add(-3*time.Hour)), ownerStarted("p2", now.Add(-2*time.Hour)), retired, ownerStarted("p3", now.Add(-time.Hour))}
	if runs, _ := rulePlanRuns(seq); runs[key] != 3 {
		t.Fatalf("retired automatic refusal reset rulePlanRuns streak: got %d, want 3", runs[key])
	}
	if filtered := withoutWithdrawn(seq, nil); len(filtered) != 3 {
		t.Fatalf("withoutWithdrawn did not skip retired automatic refusal: len=%d, want 3", len(filtered))
	}
	if c := setupCount(setupEvidence{plans: seq}, now.Add(-setupWindow), now.Add(time.Minute))[setupTrust]; c.n != 2 {
		t.Fatalf("retired automatic refusal suppressed setupTrust count: got %d, want 2", c.n)
	}

	// Same-turn retry with changed title/arguments succeeds and leaves only the single admitted hand-off card.
	f.mu.Lock()
	f.dispatchSeparation = acceptSeparation
	f.mu.Unlock()
	args["title"] = "Login regression test infrastructure"
	args["distinct_from"] = []TaskDistinctFrom{{TodoID: old.ID, Reason: distinctEvidence + " keeps changes isolated."}}
	started, refused := tool(t, s, "task_plan", briefTask(args))
	if refused || !strings.Contains(started, "automatic start initiated") {
		t.Fatalf("retry with corrected arguments failed: %t %s", refused, started)
	}
	waitFor(t, "the retried agent to link", func() bool {
		td, ok := todoByTitle(s, "Login regression test infrastructure")
		return ok && len(td.Agents) == 1
	})
	afterItems, err := s.rawFeed(ctx, "conv1", time.Time{})
	if err != nil {
		t.Fatal(err)
	}
	planCards := 0
	for _, item := range afterItems {
		if item.Kind != feedPlan {
			continue
		}
		planCards++
		card := dispatchedCardPlan(t, item)
		if card.State != planStarted || len(card.Tasks) != 1 || card.Tasks[0].Error != "" || card.Tasks[0].TodoID == "" {
			t.Fatalf("expected only the admitted hand-off card, got %+v", card)
		}
	}
	if planCards != 1 {
		t.Fatalf("got %d feed plan cards after retry, want 1", planCards)
	}
}

func TestAutomaticTaskPlanCancellationAfterSaveRetiresQuietly(t *testing.T) {
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	st := newPreAdmissionTestStore()
	st.afterCreate = cancel
	s, f, _ := briefServiceOn(t, st, "Start fixing the login crash.")
	s.mainPlansWait = false

	raw, err := json.Marshal(briefTask(map[string]any{"readonly": false}))
	if err != nil {
		t.Fatal(err)
	}
	result := s.Tool(ctx, ToolCall{Name: "task_plan", Arguments: raw, MachineID: "server", SessionID: "conv1"})
	if !result.IsError || ctx.Err() != context.Canceled {
		t.Fatalf("expected cancellation after saving the plan: %+v, %v", result, ctx.Err())
	}
	if todoCount(s) != 0 || len(startsOf(f)) != 0 {
		t.Fatal("cancelled admission created work")
	}
	items, err := s.rawFeed(t.Context(), "conv1", time.Time{})
	if err != nil || len(items) != 0 {
		t.Fatalf("cancelled pre-admission draft polluted feed: %+v %v", items, err)
	}
	if pending := listedTaskPlans(t, request(s, http.MethodGet, "/api/v1/task-plans?conversation=conv1", "")); len(pending) != 0 {
		t.Fatalf("cancelled pre-admission draft remained open: %+v", pending)
	}
	plans, err := s.conversationPlans(t.Context(), "conv1")
	if err != nil || len(plans) != 1 || plans[0].State != planDismissed || !planAutomaticStartFailed(plans[0]) {
		t.Fatalf("cancelled draft should be quietly dismissed: %+v %v", plans, err)
	}
}

func TestAutomaticReleaseRefusalLeavesOwnerPendingPlanOpen(t *testing.T) {
	ctx := t.Context()
	s, f, _ := briefService(t, "Fix the login crash and add a regression test.")
	waiting, isErr := tool(t, s, "task_plan", briefTask(map[string]any{"readonly": false}))
	if isErr || !strings.Contains(waiting, "nothing has started") {
		t.Fatalf("initial owner-waiting plan: %s", waiting)
	}
	id := planID(t, waiting)

	// Add a conflicting existing task so an automatic release matching the open card fails admission.
	old, err := s.createTodo(ctx, "Fix the login crash", "", "conv1", "")
	if err != nil {
		t.Fatal(err)
	}
	if err := s.linkTodoAgent(ctx, old.ID, "box", "existing-agent", "login crash", "/code/app", "claude"); err != nil {
		t.Fatal(err)
	}
	f.setSessions("box", proto.Session{SessionID: "existing-agent", MachineID: "box", Agent: "claude",
		Status: proto.StatusIdle, State: proto.StateIdle})
	f.mu.Lock()
	f.dispatchSeparation = `{"separate":false}`
	f.mu.Unlock()

	s.mainPlansWait = false
	_, refused := tool(t, s, "task_plan", briefTask(map[string]any{
		"readonly": false,
		"prompt":   "Reproduce the crash first, then patch and test it.",
	}))
	if !refused {
		t.Fatal("expected overlapping automatic release to be refused")
	}
	// The owner's original Start card must remain planOpen and untouched, not mutated into a failed started card.
	plan, err := s.loadPlan(ctx, id)
	if err != nil {
		t.Fatal(err)
	}
	if plan.State != planOpen || len(plan.Tasks) != 1 || plan.Tasks[0].Error != "" {
		t.Fatalf("refused automatic release mutated owner-waiting plan: %+v", plan)
	}
}

func TestRealPostAdmissionStartFailureStillRecordsFailedStart(t *testing.T) {
	ctx := t.Context()
	s, f, _ := briefService(t, "Fix the login crash on the build machine.")
	s.mainPlansWait = false
	f.mu.Lock()
	f.failStart = errors.New("node session start failed")
	f.mu.Unlock()

	started, refused := tool(t, s, "task_plan", briefTask(map[string]any{"readonly": false}))
	if refused || !strings.Contains(started, "automatic start initiated") {
		t.Fatalf("expected admitted plan before async node start: %t %s", refused, started)
	}
	waitFor(t, "post-admission launch failure to be recorded", func() bool {
		return todoCount(s) == 1 && onlyTodo(s).StartError != ""
	})
	td := onlyTodo(s)
	if td.DoneAt == nil || !strings.Contains(td.StartError, "node session start failed") {
		t.Fatalf("expected real post-admission start failure on todo, got %+v", td)
	}
	items, err := s.rawFeed(ctx, "conv1", time.Time{})
	if err != nil {
		t.Fatal(err)
	}
	foundPlan := false
	for _, item := range items {
		if item.Kind == feedPlan {
			foundPlan = true
		}
	}
	if !foundPlan {
		t.Fatal("real post-admission launch failure should keep its plan hand-off card")
	}
}

func TestAgentStartPoolRefusalCreatesNoTodoOrFeedCard(t *testing.T) {
	ctx := t.Context()
	st := newPreAdmissionTestStore()
	s, f := newQuietServiceOn(t, st)
	s.mainPlansWait = false
	d := &resourceDevs{
		fleetDevs: newFleetDevs(),
		machines:  map[string]*proto.Machine{"box": admissionMachine(8)},
		samples:   map[string]*proto.MetricSample{"box": admissionSample(0.5, 16*1024*1024*1024, 6*1024*1024*1024, 1)},
		versions:  map[string]*bool{},
	}
	d.add("box", "box")
	s.devs = d
	withLauncherGroups(s, LauncherGroup{Name: "pool", Launchers: []string{"claude"}, Cap: 1})

	// Claim the launcher group's sole slot on the post-preflight model binding read (applyModelBinding runs
	// strictly after checkAgentStartInPool passes and before admitAgentStartInPool reserves the slot).
	modelReads := 0
	slotClaimedAfterPreflight := false
	targetKey := modelRecordKey("agent.new")
	st.onGetSetting = func(key string) {
		if key != targetKey {
			return
		}
		modelReads++
		if modelReads == 2 {
			s.admission.mu.Lock()
			if s.admission.groupClaims == nil {
				s.admission.groupClaims = map[string]int{}
			}
			s.admission.groupClaims["pool"] = 1
			slotClaimedAfterPreflight = true
			s.admission.mu.Unlock()
		}
	}

	out, err := runJSON(t, s, "conv1", "agent_start", map[string]any{
		"machine": "box", "cwd": "/code/app", "prompt": "check the build", "launcher": "claude",
	})
	if err == nil || !strings.Contains(err.Error(), "no agent was started") {
		t.Fatalf("agent_start with reserve-time saturated launcher group = %q (%v), modelReads=%d slotClaimed=%v, want refusal", out, err, modelReads, slotClaimedAfterPreflight)
	}
	if !slotClaimedAfterPreflight {
		t.Fatalf("test setup did not exercise the post-preflight admitAgentStartInPool race (modelReads=%d)", modelReads)
	}
	if todoCount(s) != 0 || len(startsOf(f)) != 0 {
		t.Fatalf("admission-refused agent_start created todo/start: todos=%d starts=%d", todoCount(s), len(startsOf(f)))
	}
	items, err := s.rawFeed(ctx, "conv1", time.Time{})
	if err != nil || len(items) != 0 {
		t.Fatalf("admission-refused agent_start polluted feed: %+v %v", items, err)
	}
}

func TestAgentStartQueueTodoRunFailureClosesPreparedTodo(t *testing.T) {
	st := newPreAdmissionTestStore()
	st.queueRunErr = errors.New("injected queueTodoRun failure")
	s, f := newQuietServiceOn(t, st)
	out, err := runJSON(t, s, "conv1", "agent_start", map[string]any{
		"machine": "box", "cwd": "/code/app", "prompt": "check the build",
	})
	if err == nil || !strings.Contains(err.Error(), "the task could not be queued") {
		t.Fatalf("agent_start with queueTodoRun error = %q (%v), want queue failure", out, err)
	}
	if len(startsOf(f)) != 0 {
		t.Fatalf("session.start ran after queueTodoRun error: %+v", startsOf(f))
	}
	todos := s.todosOf(t.Context(), "*")
	if len(todos) != 1 || todos[0].DoneAt == nil || !strings.Contains(todos[0].StartError, "injected queueTodoRun failure") {
		t.Fatalf("queueTodoRun failure left an orphaned unstarted todo: %+v", todos)
	}
}

func TestSupersededFailedStartCoveredByRunningReplacementInTodoBookAndTriage(t *testing.T) {
	ctx := t.Context()
	s, f := newQuietService(t)
	setTodosV2Enabled(t, s, false)

	failed, err := s.createTodo(ctx, "Fix login crash #9876", "", "conv1", "")
	if err != nil {
		t.Fatal(err)
	}
	if err := s.failTodo(ctx, failed.ID, "Desk Mac is offline"); err != nil {
		t.Fatal(err)
	}
	// Another failed start for the same work must not supersede the first one.
	failed2, err := s.createTodo(ctx, "Fix login crash #9876", "", "conv1", "")
	if err != nil {
		t.Fatal(err)
	}
	if err := s.failTodo(ctx, failed2.ID, "no launcher"); err != nil {
		t.Fatal(err)
	}
	rows, err := s.listedTodos(ctx, false)
	if err != nil {
		t.Fatal(err)
	}
	if sup := s.todoSupersededFor(rows); len(sup) != 0 {
		t.Fatalf("two failed starts should not supersede each other: %v", sup)
	}

	// An open running replacement for the same work immediately supersedes both failed starts.
	replacement, err := s.createTodo(ctx, "Retry #9876 on another computer", "", "conv1", "")
	if err != nil {
		t.Fatal(err)
	}
	if err := s.linkTodoAgent(ctx, replacement.ID, "box", "run-replacement", "retry", "/code/app", "claude"); err != nil {
		t.Fatal(err)
	}
	f.setSessions("box", proto.Session{SessionID: "run-replacement", MachineID: "box", Agent: "claude",
		Status: proto.StatusWorking, State: proto.StateWorking, UpdatedAt: time.Now().UTC()})

	rows, err = s.listedTodos(ctx, false)
	if err != nil {
		t.Fatal(err)
	}
	bookSup := s.todoSupersededFor(rows)
	triageSup := triageSupersededFailedStarts(rows)
	for _, id := range []string{failed.ID, failed2.ID} {
		if !bookSup[id] || !triageSup[id] {
			t.Fatalf("expected %s superseded by running replacement %s: book=%v triage=%v", id, replacement.ID, bookSup, triageSup)
		}
	}
	if bookSup[replacement.ID] || triageSup[replacement.ID] {
		t.Fatalf("running replacement must not be marked superseded: book=%v triage=%v", bookSup, triageSup)
	}

	// Verify partial neighborhood projection reads the failed start as superseded without needing the replacement in ids.
	proj, err := s.todoViewsOf(ctx, map[string]bool{failed.ID: true}, time.Now().UTC())
	if err != nil {
		t.Fatal(err)
	}
	if len(proj.views) != 1 || proj.views[0].Phase != assistantwire.TodoPhaseDone ||
		proj.views[0].Line == nil || proj.views[0].Line.Key != string(assistantwire.TodoLineKeySuperseded) {
		t.Fatalf("neighborhood view of superseded failed start = %+v", proj.views)
	}
}
