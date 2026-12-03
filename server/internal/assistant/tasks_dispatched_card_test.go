package assistant

import (
	"context"
	"encoding/json"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/nwverse/persona/server/internal/assistant/repositorystore"
	"github.com/nwverse/persona/server/internal/db"
	"github.com/nwverse/persona/server/internal/proto"
	"github.com/nwverse/persona/server/internal/rpc"
)

func TestAutomaticPlanCardFirstSnapshotIsDispatched(t *testing.T) {
	s, f := newQuietService(t)
	s.mainPlansWait = false
	f.mu.Lock()
	f.zshrc = map[string][]proto.Launcher{"box": {{Name: "codex", Agent: "codex", Source: "zshrc"}}}
	f.onStart = func(f *fakeHub, params map[string]any) {
		f.failStart = nil
		if params["codex_effort_fallback"] == proto.CodexFallbackNotify {
			f.failStart = &rpc.Error{Code: proto.CodeCodexEffortTerminal}
		}
	}
	f.mu.Unlock()
	result, err := s.toolTaskPlan(t.Context(), "conv1", planArgsWithOverrides(t, map[string]any{
		"launcher": "codex", "effort": "high",
	}))
	if err != nil || !strings.Contains(result, "automatic start initiated") {
		t.Fatalf("automatic dispatch: %q %v", result, err)
	}
	items, err := s.rawFeed(t.Context(), "conv1", time.Time{})
	if err != nil {
		t.Fatal(err)
	}
	var card *TaskPlan
	for _, item := range items {
		if item.Kind != feedPlan {
			continue
		}
		if card != nil {
			t.Fatal("automatic dispatch wrote more than one plan card")
		}
		card = dispatchedCardPlan(t, item)
		if card.State != planStarted || len(card.Tasks) != 1 || card.Tasks[0].TodoID == "" || card.Start != nil {
			t.Fatalf("first stored card should name the handoff without asking for Start: %+v", card)
		}
	}
	if card == nil {
		t.Fatal("automatic dispatch did not write a plan card")
	}
	waitFor(t, "Codex linked after terminal fallback", func() bool { return len(onlyTodo(s).Agents) == 1 })
	starts := startsOf(f)
	if len(starts) != 2 || starts[1]["codex_effort_fallback"] != proto.CodexFallbackAnnounced {
		t.Fatalf("wanted one preflight refusal and one terminal start, got %v", starts)
	}
	for _, params := range starts {
		if _, present := params["ultracode"]; present {
			t.Fatalf("unrequested ultracode reached Codex: %v", params)
		}
	}
	if card.Tasks[0].Ultracode != nil {
		t.Fatal("unrequested ultracode was recorded on the card")
	}
}

func TestDispatchedPlanCardRefreshesAnOlderItemInPlace(t *testing.T) {
	s, _ := newQuietService(t)
	ctx := t.Context()
	at := time.Now().UTC().Add(-time.Minute)
	p := &TaskPlan{ID: "plan_old", Conversation: "conv1", State: planOpen, CreatedAt: at, UpdatedAt: at,
		Tasks: []PlanTask{{Title: "Check the build", Machine: "box", Cwd: "/code/app"}}}
	if err := s.savePlan(ctx, p); err != nil {
		t.Fatal(err)
	}
	item, err := s.appendFeedAt(ctx, p.Conversation, feedPlan, p.ID, map[string]any{"plan": p}, at)
	if err != nil {
		t.Fatal(err)
	}
	p.State, p.Tasks[0].TodoID = planStarted, "todo_existing"
	if ok, err := s.movePlan(ctx, p, planOpen); err != nil || !ok {
		t.Fatalf("save start: %v %v", ok, err)
	}
	since := url.QueryEscape(at.Add(time.Second).Format(time.RFC3339Nano))
	for _, query := range []string{"", "?since=" + since, "?paginate=1&since=" + since} {
		w := request(s, http.MethodGet, "/api/v1/assistant/conversations/conv1/feed"+query, "")
		var body struct{ Items []FeedItem }
		if w.Code != http.StatusOK || json.Unmarshal(w.Body.Bytes(), &body) != nil || len(body.Items) != 1 {
			t.Fatalf("feed %q: %d %s", query, w.Code, w.Body)
		}
		got := body.Items[0]
		plan := dispatchedCardPlan(t, got)
		if got.ID != item.ID || !got.At.Equal(at) || plan.State != planStarted || plan.Tasks[0].TodoID != "todo_existing" || plan.Start != nil {
			t.Fatalf("feed %q: item %+v, plan %+v", query, got, plan)
		}
	}
}

func TestStartDispatchedPlanReturnsExistingHandoff(t *testing.T) {
	s, f := newQuietService(t)
	s.mainPlansWait = false
	result, err := s.toolTaskPlan(t.Context(), "conv1", planArgs(false))
	if err != nil || !strings.Contains(result, "automatic start initiated") {
		t.Fatalf("automatic dispatch: %q %v", result, err)
	}
	id := planIDRe.FindString(result)
	waitFor(t, "the first agent to link", func() bool { return len(onlyTodo(s).Agents) == 1 })
	original := onlyTodo(s)
	for range 2 {
		w := request(s, http.MethodPost, "/api/v1/task-plans/"+id+"/start", `{"remember":true,"schedule_grant":true,"tasks":[{"title":"Wrong title","model":"invalid model id"}]}`)
		var out struct{ Plan *TaskPlan }
		if w.Code != http.StatusOK || json.Unmarshal(w.Body.Bytes(), &out) != nil || out.Plan == nil {
			t.Fatalf("stale Start: %d %s", w.Code, w.Body)
		}
		if out.Plan.State != planStarted || len(out.Plan.Tasks) != 1 || out.Plan.Tasks[0].TodoID != original.ID || out.Plan.Tasks[0].Title == "Wrong title" || out.Plan.Tasks[0].OwnerStarted || out.Plan.Start != nil {
			t.Fatalf("stale Start did not return the original handoff: %+v", out.Plan)
		}
	}
	if todoCount(s) != 1 || len(startsOf(f)) != 1 || trustedTask(s.trustCover(t.Context()), PlanTask{Machine: "box", Cwd: "/code/app"}) {
		t.Fatal("repeat Start created another handoff or remembered new trust")
	}
}

func dispatchedCardPlan(t *testing.T, item FeedItem) *TaskPlan {
	t.Helper()
	var body struct{ Plan *TaskPlan }
	if err := json.Unmarshal(item.Body, &body); err != nil || body.Plan == nil {
		t.Fatalf("invalid plan feed item %s: %v", item.Body, err)
	}
	return body.Plan
}

func TestAutomaticReleaseUpdatesMatchingPendingCard(t *testing.T) {
	for _, tc := range []struct {
		name    string
		changed map[string]any
		reuse   bool
	}{
		{name: "matching brief with revised prompt", reuse: true},
		// Separate work has its own title: since #20861 the same title for the same request is the same work, and
		// starting it covers the pending card.
		{name: "different criteria", changed: map[string]any{"title": "verify the separate crash path",
			"done_when": []string{"Verify a separate crash path"}}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s, f, _ := briefService(t, "Please fix the login crash and add the regression test.")
			firstArgs := briefTask(map[string]any{"readonly": false})
			waiting, isErr := tool(t, s, "task_plan", firstArgs)
			if isErr || !strings.Contains(waiting, "nothing has started") {
				t.Fatalf("pending plan: %s", waiting)
			}
			id := planID(t, waiting)
			s.mainPlansWait = false
			revision := map[string]any{"readonly": false, "prompt": "Reproduce the crash with the existing fixture and then fix it."}
			for field, value := range tc.changed {
				revision[field] = value
			}
			started, isErr := tool(t, s, "task_plan", briefTask(revision))
			if isErr || !strings.Contains(started, "automatic start initiated") || (planID(t, started) == id) != tc.reuse {
				t.Fatalf("automatic release did not handle the original card as expected: %s", started)
			}
			waitFor(t, "the released agent to link", func() bool { return len(onlyTodo(s).Agents) == 1 })
			if len(startsOf(f)) != 1 {
				t.Fatalf("unexpected starts: %d", len(startsOf(f)))
			}
			if !tc.reuse {
				old, err := s.loadPlan(t.Context(), id)
				if err != nil || old.State != planOpen {
					t.Fatalf("separate work should leave the pending card alone: %+v %v", old, err)
				}
				return
			}
			feed := request(s, http.MethodGet, "/api/v1/assistant/conversations/conv1/feed", "")
			var response struct{ Items []FeedItem }
			if feed.Code != http.StatusOK || json.Unmarshal(feed.Body.Bytes(), &response) != nil {
				t.Fatalf("read conversation feed: %d %s", feed.Code, feed.Body)
			}
			cards := 0
			for _, item := range response.Items {
				if item.Kind != feedPlan {
					continue
				}
				cards++
				plan := dispatchedCardPlan(t, item)
				if plan.ID != id || plan.State != planStarted || plan.Tasks[0].TodoID != onlyTodo(s).ID || plan.Tasks[0].Prompt != revision["prompt"] {
					t.Fatalf("existing card should show the revised handoff: state %s, task %q", plan.State, plan.Tasks[0].TodoID)
				}
			}
			if cards != 1 {
				t.Fatalf("got %d plan cards, want one", cards)
			}
			w := request(s, http.MethodPost, "/api/v1/task-plans/"+id+"/start", `{"remember":true}`)
			if w.Code != http.StatusOK || todoCount(s) != 1 || len(startsOf(f)) != 1 {
				t.Fatalf("stale Start on the original card: %d %s", w.Code, w.Body)
			}
		})
	}
}

type dispatchAdmissionTestStore struct {
	*repositorystore.Store
	afterCreate func()
}

func (st *dispatchAdmissionTestStore) CreateTaskPlan(ctx context.Context, plan db.TaskPlanRow) error {
	if err := st.Store.CreateTaskPlan(ctx, plan); err != nil {
		return err
	}
	st.afterCreate()
	return nil
}

func TestAutomaticAdmissionFailureAndRetrySharePlanCard(t *testing.T) {
	ctx := t.Context()
	const oldSession = "existing-login-agent"
	const distinctEvidence = "Test infrastructure in a separate checkout"
	const acceptSeparation = `{"separate":true,"evidence":"` + distinctEvidence + `"}`
	st := &dispatchAdmissionTestStore{Store: repositorystore.New(todoTestDB(t))}
	s, f, _ := briefServiceOn(t, st, "Start the login regression work in a separate checkout.")
	s.mainPlansWait = false
	old, err := s.createTodo(ctx, "Login compiler fix", "", "conv1", "")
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
	// The same overlap check passes while making the plan and fails when admission rechecks the saved plan.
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
		t.Fatalf("expected a post-save overlap refusal from task_plan: %t %s", refused, refusal)
	}
	if todoCount(s) != 1 || len(startsOf(f)) != 0 {
		t.Fatal("refused admission created work")
	}
	items, err := s.rawFeed(ctx, "conv1", time.Time{})
	if err != nil || len(items) != 0 {
		t.Fatalf("pre-admission refusal should not add a failure card to the feed: %+v %v", items, err)
	}
	pendingPath := "/api/v1/task-plans?conversation=conv1"
	if pending := listedTaskPlans(t, request(s, http.MethodGet, pendingPath, "")); len(pending) != 0 {
		t.Fatalf("refused admission should not ask for Start: %+v", pending)
	}
	plans, err := s.conversationPlans(ctx, "conv1")
	if err != nil || len(plans) != 1 || plans[0].State != planDismissed || !planAutomaticStartFailed(plans[0]) {
		t.Fatalf("refused draft should be quietly dismissed with automaticStartFailed set: %+v %v", plans, err)
	}

	since := time.Now().UTC()
	f.mu.Lock()
	f.dispatchSeparation = acceptSeparation
	f.mu.Unlock()
	args["distinct_from"] = []TaskDistinctFrom{{TodoID: old.ID, Reason: distinctEvidence + " keeps the compiler changes isolated."}}
	args["out_of_bounds"] = []string{"Leave all existing checkouts alone."}
	started, refused := tool(t, s, "task_plan", briefTask(args))
	if refused || !strings.Contains(started, "automatic start initiated") {
		t.Fatalf("retry did not start cleanly: %t %s", refused, started)
	}
	startedPlanID := planID(t, started)
	waitFor(t, "the retried Agent to link", func() bool {
		retried, ok := todoByTitle(s, plans[0].Tasks[0].Title)
		return ok && len(retried.Agents) == 1
	})
	retried, _ := todoByTitle(s, plans[0].Tasks[0].Title)
	if todoCount(s) != 2 || len(startsOf(f)) != 1 || retried.PlanID != startedPlanID || retried.Agents[0].SessionID == oldSession {
		t.Fatalf("retry should link one new Agent to the admitted plan: %+v", retried)
	}

	updated, err := st.TaskPlan(ctx, startedPlanID)
	if err != nil {
		t.Fatal(err)
	}
	waitFor(t, "the feed window to include the plan update", func() bool {
		return !updated.UpdatedAt.After(decisionNow())
	})
	for _, query := range []string{"", "?paginate=1&since=" + url.QueryEscape(since.Format(time.RFC3339Nano))} {
		w := request(s, http.MethodGet, "/api/v1/assistant/conversations/conv1/feed"+query, "")
		var body struct{ Items []FeedItem }
		if w.Code != http.StatusOK || json.Unmarshal(w.Body.Bytes(), &body) != nil {
			t.Fatalf("feed %q: %d %s", query, w.Code, w.Body)
		}
		cards := 0
		for _, item := range body.Items {
			if item.Kind != feedPlan {
				continue
			}
			cards++
			plan := dispatchedCardPlan(t, item)
			if plan.ID != startedPlanID || plan.State != planStarted ||
				plan.Start != nil || len(plan.Tasks) != 1 || plan.Tasks[0].TodoID != retried.ID || plan.Tasks[0].Error != "" {
				t.Fatalf("feed %q did not show only the admitted handoff: %+v", query, plan)
			}
		}
		if cards != 1 {
			t.Fatalf("feed %q has %d plan cards, want one: %s", query, cards, w.Body)
		}
	}
	if pending := listedTaskPlans(t, request(s, http.MethodGet, pendingPath, "")); len(pending) != 0 {
		t.Fatalf("retry left a Start card: %+v", pending)
	}
}

func TestAutomaticAdmissionCancellationAfterSaveSettlesCard(t *testing.T) {
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	st := &dispatchAdmissionTestStore{Store: repositorystore.New(todoTestDB(t)), afterCreate: cancel}
	s, f, _ := briefServiceOn(t, st, "Start fixing the login crash.")
	s.mainPlansWait = false
	args, err := json.Marshal(briefTask(map[string]any{"readonly": false}))
	if err != nil {
		t.Fatal(err)
	}
	result := s.Tool(ctx, ToolCall{Name: "task_plan", Arguments: args, MachineID: "server", SessionID: "conv1"})
	if !result.IsError || ctx.Err() != context.Canceled {
		t.Fatalf("expected cancellation after saving the plan: %+v, %v", result, ctx.Err())
	}
	if todoCount(s) != 0 || len(startsOf(f)) != 0 {
		t.Fatal("cancelled admission created work")
	}
	w := request(s, http.MethodGet, "/api/v1/assistant/conversations/conv1/feed", "")
	var body struct{ Items []FeedItem }
	if w.Code != http.StatusOK || json.Unmarshal(w.Body.Bytes(), &body) != nil || len(body.Items) != 0 {
		t.Fatalf("cancelled pre-admission draft should not leave a failure card in the feed: %d %s", w.Code, w.Body)
	}
	pending := listedTaskPlans(t, request(s, http.MethodGet, "/api/v1/task-plans?conversation=conv1", ""))
	if len(pending) != 0 {
		t.Fatalf("cancelled automatic admission should not ask for Start: %+v", pending)
	}
	plans, err := s.conversationPlans(t.Context(), "conv1")
	if err != nil || len(plans) != 1 || plans[0].State != planDismissed || !planAutomaticStartFailed(plans[0]) {
		t.Fatalf("cancelled draft should be retired as dismissed: %+v %v", plans, err)
	}
}
