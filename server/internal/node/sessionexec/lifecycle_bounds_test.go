package sessionexec

import (
	"context"
	"errors"
	"slices"
	"testing"
	"time"

	"github.com/nwverse/persona/server/internal/proto"
	"github.com/nwverse/persona/server/internal/sessionhost"
	"github.com/nwverse/persona/server/internal/sessionhost/handover"
	"pgregory.net/rapid"
)

func TestRoutesNotePrefixIgnoresRetiredPrefix(t *testing.T) {
	var routes Routes
	route := proto.SessionRouteRef{Kind: proto.SessionRouteTerminal, ID: "pane-1"}
	routes.NotePrefix("mgr-a")
	routes.NotePrefix("mgr-b")
	// A stale handshake replaying the retired prefix must neither displace mgr-b nor brick both prefixes.
	routes.NotePrefix("mgr-a")

	if _, err := routes.Admit("s1", route, "mgr-b:1"); err != nil {
		t.Fatalf("active prefix mgr-b was bricked after stale NotePrefix(mgr-a): %v", err)
	}
	if _, err := routes.Admit("s1", route, "mgr-a:99"); err == nil {
		t.Fatal("retired prefix mgr-a was reactivated")
	}
}

func TestZeroBindingAndNilAdmissionRoutesFailClosed(t *testing.T) {
	var zero Binding[context.Context]
	if zero.Current() {
		t.Fatal("zero Binding reported Current=true")
	}
	if zero.Release() {
		t.Fatal("zero Binding reported Release=true")
	}
	if zero.Generation() != 0 {
		t.Fatalf("zero Binding Generation = %d, want 0", zero.Generation())
	}

	var ref ConnectionRef[context.Context]
	b := ref.Bind(nil)
	if err := (Admission{connection: b}).Check(); err != nil {
		t.Fatalf("Admission.Check with nil context value returned %v, want nil", err)
	}
	if err := (Admission{session: "s1", epoch: "p:1"}).Check(); err == nil {
		t.Fatal("Admission.Check with nil Routes and non-empty epoch unexpectedly succeeded")
	}
}

func TestRunnerStreamsHaltDropsUndeliveredBytesAndFreezesCursor(t *testing.T) {
	s := NewRunnerStreams(4)
	cur := &Cursor{}
	s.BindCursor(cur)
	out := s.Reader(RunnerStdout)

	handErr := make(chan error, 1)
	go func() { handErr <- s.Hand(RunnerStdout, 5, []byte("halted-line\n")) }()

	// Wait deterministically until Hand has published pending=5 into the stream.
	s.mu.Lock()
	for s.s[RunnerStdout].pending != 5 {
		s.cond.Wait()
	}
	s.mu.Unlock()

	s.Halt()
	if err := <-handErr; err == nil {
		t.Fatal("Hand succeeded despite Halt before reader consumed bytes")
	}
	if got := s.Cursor(); got != 4 {
		t.Fatalf("Cursor after Halt = %d, want 4", got)
	}

	// Reader waking after Halt must not observe halted bytes or advance the cursor.
	readDone := make(chan int, 1)
	go func() {
		buf := make([]byte, 32)
		n, _ := out.Read(buf)
		readDone <- n
	}()

	// Closing the reader unblocks it cleanly with ErrClosedPipe without delivering halted data.
	s.mu.Lock()
	dataLen := len(s.s[RunnerStdout].data)
	s.mu.Unlock()
	if dataLen != 0 {
		t.Fatalf("Halt left %d undelivered bytes buffered for old reader", dataLen)
	}
	_ = out.Close()
	if n := <-readDone; n != 0 {
		t.Fatalf("reader received %d bytes after Halt, want 0", n)
	}
	if got := s.Cursor(); got != 4 || cur.Value() != 4 {
		t.Fatalf("cursor moved after Halt: stream=%d shared=%d, want 4", got, cur.Value())
	}
}

func TestRunnerStreamsSettlePastDeadlineReturnsImmediately(t *testing.T) {
	s := NewRunnerStreams(1)
	out := s.Reader(RunnerStdout)
	defer out.Close()

	done := make(chan error, 1)
	go func() { done <- s.Hand(RunnerStdout, 2, []byte("two\n")) }()
	buf := make([]byte, 16)
	if _, err := out.Read(buf); err != nil {
		t.Fatal(err)
	}
	if err := <-done; err != nil {
		t.Fatal(err)
	}
	// pending=2 is still in flight; past deadline must return immediately without hanging.
	s.Settle(time.Now().Add(-time.Second))
	if s.Cursor() != 1 {
		t.Fatalf("Cursor = %d, want 1", s.Cursor())
	}
}

func TestQueueAndInputDoubleReleaseAreIdempotent(t *testing.T) {
	var q Queue
	rel := q.Take("s1")
	rel()
	rel() // must not panic or deadlock q.mu
	rel2, ok := q.TryTake("s1")
	if !ok {
		t.Fatal("queue wedged after double release")
	}
	rel2()

	var in Input
	finish := in.Arrive("s1")
	finish()
	finish() // must not drive pending negative
	if in.Pending("s1") != 0 || !in.Idle("s1", 0) {
		t.Fatalf("double finish corrupted Input state: pending=%d idle=%v", in.Pending("s1"), in.Idle("s1", 0))
	}
}

func TestInputTypedRecentUsesClockAndRejectsBackwardClock(t *testing.T) {
	now := time.Date(2026, 6, 1, 12, 0, 0, 0, time.UTC)
	var in Input
	in.UseClock(func() time.Time { return now })

	in.Typed("p1", "hello")
	if got, ok := in.Recent("p1"); !ok || got != "hello" {
		t.Fatalf("Recent(p1) = (%q, %v), want (hello, true)", got, ok)
	}
	// Clock moves backward: entry must not appear recent.
	now = now.Add(-time.Second)
	if _, ok := in.Recent("p1"); ok {
		t.Fatal("Recent returned true when clock stepped backward")
	}
	// Clock moves past 5s window: expired entry is rejected and pruned on next Typed.
	now = now.Add(7 * time.Second)
	if _, ok := in.Recent("p1"); ok {
		t.Fatal("Recent returned true past 5s window")
	}
	in.Typed("p2", "world")
	in.mu.Lock()
	_, p1Kept := in.last["p1"]
	in.mu.Unlock()
	if p1Kept {
		t.Fatal("Typed did not prune expired pane entry")
	}
}

func TestExitHostResultClonesReleaseAndHandlesNilOutcomes(t *testing.T) {
	base := &controllableExitBase{inventory: map[sessionhost.ConvID]sessionhost.Hosted{
		"c1": {Conv: "c1", Runtime: "rt"},
	}}
	backing := []string{"comp-1", "sentinel"}
	companionRelease := backing[:1] // spare capacity points at "sentinel"

	h := NewExitHost(base, handover.NewInSeqTracker(), func() CompanionSnapshot {
		return func(map[sessionhost.ConvID]sessionhost.Hosted) ([]sessionhost.Hosted, []string) {
			return nil, companionRelease
		}
	}, func(string, ...any) {})
	h.Track("s1", "c1", "rt",
		func() (uint64, bool) { return 3, true },
		func(uint64) ([]byte, error) { return nil, errors.New("encode failed") },
	)
	if _, err := h.List(context.Background()); err != nil {
		t.Fatal(err)
	}
	got := h.Result(true, nil)
	if backing[1] != "sentinel" {
		t.Fatalf("ExitHost.Result mutated caller slice backing array: backing=%v", backing)
	}
	if !slices.Contains(got, "comp-1") || !slices.Contains(got, "c1") {
		t.Fatalf("ExitHost.Result = %v, want comp-1 and c1", got)
	}

	// Written with cursored runner and nil outcomes map must not panic.
	h2 := NewExitHost(base, handover.NewInSeqTracker(), func() CompanionSnapshot {
		return func(map[sessionhost.ConvID]sessionhost.Hosted) ([]sessionhost.Hosted, []string) { return nil, nil }
	}, func(string, ...any) {})
	h2.Track("s1", "c1", "rt",
		func() (uint64, bool) { return 3, true },
		func(uint64) ([]byte, error) { return []byte("ok"), nil },
	)
	if _, err := h2.List(context.Background()); err != nil {
		t.Fatal(err)
	}
	_ = h2.Result(true, nil)
}

func TestRapidRoutesPrefixRetirementAndInputQueueIdempotence(t *testing.T) {
	var sawRetiredReplay, sawActiveSwitch, sawDoubleRelease, sawBackwardClock int
	rapid.Check(t, func(rt *rapid.T) {
		var routes Routes
		route := proto.SessionRouteRef{Kind: proto.SessionRouteTerminal, ID: "p1"}
		prefixes := []string{"m1", "m2", "m3", "m4"}
		retired := map[string]bool{}
		active := ""
		seq := uint64(0)

		steps := rapid.IntRange(8, 24).Draw(rt, "steps")
		for range steps {
			p := rapid.SampledFrom(prefixes).Draw(rt, "prefix")
			if retired[p] {
				sawRetiredReplay++
				routes.NotePrefix(p)
				// Retired prefix must remain rejected and active prefix must remain usable.
				if _, err := routes.Admit("s", route, epoch(p, seq+1)); err == nil {
					rt.Fatalf("retired prefix %q accepted after NotePrefix replay", p)
				}
				if active != "" {
					seq++
					if _, err := routes.Admit("s", route, epoch(active, seq)); err != nil {
						rt.Fatalf("active prefix %q broken after retired NotePrefix(%q): %v", active, p, err)
					}
				}
				continue
			}
			routes.NotePrefix(p)
			if active != "" && active != p {
				retired[active] = true
				sawActiveSwitch++
			}
			active = p
			seq++
			if _, err := routes.Admit("s", route, epoch(active, seq)); err != nil {
				rt.Fatalf("active prefix %q rejected: %v", active, err)
			}
		}
	})

	rapid.Check(t, func(rt *rapid.T) {
		var q Queue
		var in Input
		now := time.Date(2026, 6, 1, 12, 0, 0, 0, time.UTC)
		in.UseClock(func() time.Time { return now })

		var releases []func()
		var finishes []func()
		activeInput := 0
		held := false
		for range rapid.IntRange(4, 24).Draw(rt, "ops") {
			switch rapid.IntRange(0, 4).Draw(rt, "op") {
			case 0: // TryTake
				rel, ok := q.TryTake("k")
				if ok == held {
					rt.Fatalf("TryTake ok=%v while held=%v", ok, held)
				}
				if ok {
					held = true
					releases = append(releases, rel)
				}
			case 1: // Release (possibly twice)
				if len(releases) == 0 {
					continue
				}
				idx := rapid.IntRange(0, len(releases)-1).Draw(rt, "ridx")
				releases[idx]()
				releases[idx]()
				sawDoubleRelease++
				if idx == len(releases)-1 {
					held = false
				}
			case 2: // Arrive
				fin := in.Arrive("k")
				activeInput++
				finishes = append(finishes, fin)
			case 3: // Finish (possibly twice)
				if len(finishes) == 0 {
					continue
				}
				idx := rapid.IntRange(0, len(finishes)-1).Draw(rt, "fidx")
				if finishes[idx] != nil {
					finishes[idx]()
					finishes[idx]()
					sawDoubleRelease++
					activeInput--
					finishes[idx] = nil
				}
			default: // Typed + clock step
				in.Typed("pane", "msg")
				delta := time.Duration(rapid.IntRange(-3000, 8000).Draw(rt, "deltaMS")) * time.Millisecond
				now = now.Add(delta)
				if delta < 0 {
					sawBackwardClock++
				}
				_, ok := in.Recent("pane")
				want := delta >= 0 && delta <= 5*time.Second
				if ok != want {
					rt.Fatalf("Recent after delta=%s: got %v, want %v", delta, ok, want)
				}
			}
			if in.Pending("k") != activeInput {
				rt.Fatalf("Pending=%d want %d", in.Pending("k"), activeInput)
			}
		}
		for _, r := range releases {
			r()
		}
		for _, f := range finishes {
			if f != nil {
				f()
			}
		}
		if in.Pending("k") != 0 || !in.Idle("k", 0) {
			rt.Fatalf("final Input not idle: pending=%d", in.Pending("k"))
		}
	})

	if sawRetiredReplay == 0 || sawActiveSwitch == 0 || sawDoubleRelease == 0 || sawBackwardClock == 0 {
		t.Fatalf("incomplete coverage: retiredReplay=%d activeSwitch=%d doubleRelease=%d backwardClock=%d",
			sawRetiredReplay, sawActiveSwitch, sawDoubleRelease, sawBackwardClock)
	}
}
