package assistant

import (
	"context"
	"encoding/json"
	"strings"
	"testing"
	"time"

	"github.com/nwverse/persona/server/internal/i18n"
	"github.com/nwverse/persona/server/internal/proto"
)

func admissionMachineOS(osName string, cores int) *proto.Machine {
	return &proto.Machine{
		OS:     osName,
		System: &proto.System{OS: osName, Cores: cores},
	}
}

func admissionSampleOptLoad(load *float64, memTotal, memUsed int64, procs int) *proto.MetricSample {
	p := procs
	return &proto.MetricSample{
		T:           time.Now().Unix(),
		Load:        load,
		MemTotal:    memTotal,
		MemUsed:     memUsed,
		ClaudeProcs: &p,
	}
}

func ptrFloat64(v float64) *float64 { return &v }

// High load1 on macOS (darwin) must not hard-block direct admission or automatic selection when available memory
// (>= 4 GiB) is healthy — even under a tight load_per_core setting such as 0.8 (11.2 on 14 cores).
func TestAdmissionDarwinAllowsHighLoadWhenMemoryHealthy(t *testing.T) {
	for _, tc := range []struct {
		name    string
		setting string
		machine *proto.Machine
		load    float64
		memFree int64
		isHub   bool
	}{
		{
			name:    "14-core mac above 0.8x global load threshold",
			setting: `{"load_per_core":0.8}`,
			machine: admissionMachineOS("darwin", 14),
			load:    12.5, // > 14 * 0.8 = 11.2
			memFree: 8 * gib,
		},
		{
			name:    "14-core mac above per-machine 0.8x load override",
			setting: `{"machines":{"busy":{"load_per_core":0.8}}}`,
			machine: admissionMachineOS("darwin", 14),
			load:    18.0,
			memFree: 8 * gib,
		},
		{
			name:    "exact 4 GiB memory boundary under extreme load",
			setting: `{}`,
			machine: admissionMachineOS("darwin", 14),
			load:    99.0, // > 14 * 4.0 = 56.0
			memFree: 4 * gib,
		},
		{
			name:    "top-level machine OS fallback recognizes darwin",
			setting: `{}`,
			machine: &proto.Machine{OS: "darwin", System: &proto.System{Cores: 10}},
			load:    80.0,
			memFree: 6 * gib,
		},
		{
			name:    "uppercase Darwin OS normalized",
			setting: `{}`,
			machine: admissionMachineOS("Darwin", 14),
			load:    75.0,
			memFree: 8 * gib,
		},
		{
			name:    "hub-hosted mac at 4 GiB memory passes under high load",
			setting: `{}`,
			machine: admissionMachineOS("darwin", 14),
			load:    75.0,
			memFree: 4 * gib,
			isHub:   true,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s, f, d := admissionHub(t)
			// Make idle ineligible so recommendMachine must evaluate busy.
			d.machines["idle"] = admissionMachineOS("linux", 8)
			d.samples["idle"] = admissionSampleOptLoad(ptrFloat64(99.0), 16*gib, 2*gib, 1)

			if tc.isHub {
				f.hello.Assistant.MachineID = "busy"
			}
			pinAdmission(t, s, tc.setting)
			d.machines["busy"] = tc.machine
			const totalMem = 32 * gib
			d.samples["busy"] = admissionSampleOptLoad(ptrFloat64(tc.load), totalMem, totalMem-tc.memFree, 1)

			ctx := context.Background()
			release, err := s.admitTaskStart(ctx, admissionPlanTask("busy", machineFixed))
			if err != nil {
				t.Fatalf("darwin machine with healthy memory was refused: %v", err)
			}
			release()

			got, ok := s.recommendMachine(ctx, "", nil)
			if !ok || got.ID != "busy" {
				t.Fatalf("recommendMachine = (%q, %v), want busy", got.ID, ok)
			}
		})
	}
}

// Even though darwin skips the hard load gate, load1 / cores stays recorded on placement candidates and remains the
// tertiary tie-breaker in recommendMachine when slot ratio and free memory are equal.
func TestAdmissionDarwinLoadRemainsRecommendTieBreaker(t *testing.T) {
	s, _, d := admissionHub(t)
	d.machines["busy"] = admissionMachineOS("darwin", 14)
	d.machines["idle"] = admissionMachineOS("darwin", 14)
	// Identical memory (8 GiB free of 32 GiB) and active count (1), both above 4x load (56.0),
	// with idle at lower load1 / cores than busy.
	d.samples["busy"] = admissionSampleOptLoad(ptrFloat64(84.0), 32*gib, 24*gib, 1) // 6.0 / core
	d.samples["idle"] = admissionSampleOptLoad(ptrFloat64(63.0), 32*gib, 24*gib, 1) // 4.5 / core

	pl := newPlacement("auto", "enforce")
	ctx := context.WithValue(context.Background(), placementKey{}, pl)
	got, ok := s.recommendMachine(ctx, "", nil)
	if !ok || got.ID != "idle" {
		t.Fatalf("recommendMachine = (%q, %v), want lower-load darwin machine idle", got.ID, ok)
	}
	for id, wantRate := range map[string]float64{"busy": 6.0, "idle": 4.5} {
		c := pl.candidate(id)
		if c.LoadPerCore == nil || *c.LoadPerCore != wantRate {
			t.Fatalf("candidate %s LoadPerCore = %v, want %v", id, c.LoadPerCore, wantRate)
		}
	}
}

// macOS (darwin) enforces the 4 GiB available-memory floor on direct admission, reroute, recommendation, and
// auto-placement, while respecting explicit global, hub, and per-machine min_memory_bytes overrides.
func TestAdmissionDarwinMemoryBelow4GiBDenied(t *testing.T) {
	t.Run("fixed start refused and excluded from recommendation", func(t *testing.T) {
		for _, tc := range []struct {
			name    string
			memFree int64
			isHub   bool
		}{
			{"3.5 GiB free refused", int64(3.5 * float64(gib)), false},
			{"just under 4 GiB refused", 4*gib - 1, false},
			{"hub mac with 3 GiB free refused despite 2.5 GiB generic hub floor", 3 * gib, true},
		} {
			t.Run(tc.name, func(t *testing.T) {
				s, f, d := admissionHub(t)
				healthyIdle(d)
				if tc.isHub {
					f.hello.Assistant.MachineID = "busy"
				}
				d.machines["busy"] = admissionMachineOS("darwin", 14)
				d.samples["busy"] = admissionSampleOptLoad(ptrFloat64(0.2), 32*gib, 32*gib-tc.memFree, 1)

				ctx := context.Background()
				task := admissionPlanTask("busy", machineFixed)
				_, err := s.admitTaskStart(ctx, task)
				if err == nil {
					t.Fatal("darwin machine below 4 GiB free memory was admitted")
				}
				want := admissionText(s, "admission_memory", i18n.Args{
					"available": humanBytes(tc.memFree), "limit": humanBytes(4 * gib),
				})
				if !strings.Contains(err.Error(), want) {
					t.Fatalf("want memory refusal %q, got %q", want, err.Error())
				}
				if task.Machine != "busy" {
					t.Fatalf("fixed task moved to %q", task.Machine)
				}
				if starts := taskStartMachines(f); len(starts) != 0 {
					t.Fatalf("refused start reached node: %v", starts)
				}
				if got, ok := s.recommendMachine(ctx, "idle", nil); ok {
					t.Fatalf("low-memory darwin machine must not be recommended, got %q", got.ID)
				}
			})
		}
	})

	t.Run("flexible start reroutes off low-memory mac", func(t *testing.T) {
		s, _, d := admissionHub(t)
		healthyIdle(d)
		d.machines["busy"] = admissionMachineOS("darwin", 14)
		d.samples["busy"] = admissionSampleOptLoad(ptrFloat64(0.2), 32*gib, 29*gib, 1) // 3 GiB free

		task := admissionPlanTask("busy", machineFlexible)
		release, err := s.admitTaskStart(context.Background(), task)
		if err != nil {
			t.Fatalf("flexible task should reroute off low-memory mac, got %v", err)
		}
		defer release()
		if task.Machine != "idle" {
			t.Fatalf("task landed on %q, want idle", task.Machine)
		}
	})

	t.Run("auto-placement fallback records admission_memory on low-memory mac", func(t *testing.T) {
		e := newPlacementTestEnv(t)
		ctx := context.Background()
		e.f.hello.Locale = "en"
		e.d.samples["mac-1"] = admissionSampleOptLoad(ptrFloat64(80.0), 32*gib, 29*gib, 0) // 3 GiB free, high load

		res, err := e.s.toolTaskPlan(ctx, "conv_pub", json.RawMessage(`{
			"tasks":[{
				"title":"Darwin build",
				"prompt":"Build on mac",
				"cwd":"~/repo",
				"role":"worker",
				"readonly":true,
				"goal":"Build on mac",
				"user_requested":true,
				"why":"Need darwin",
				"placement_constraints":{"os":"darwin"}
			}]
		}`))
		if err != nil {
			t.Fatal(err)
		}
		planID := extractPlanID(t, res)
		e.s.sweepPendingPlacement(ctx)

		if starts := taskStartMachines(e.f.fakeHub); len(starts) != 0 {
			t.Fatalf("low-memory darwin machine must not be started: %v", starts)
		}
		p, _ := e.s.loadPlan(ctx, planID)
		if p.Tasks[0].Queue == nil || !strings.Contains(p.Tasks[0].Queue.Reason, "3.0 GiB") || !strings.Contains(p.Tasks[0].Queue.Reason, "4.0 GiB") {
			t.Fatalf("queue reason missing memory figures: %+v", p.Tasks[0].Queue)
		}
		if logs := e.logsText(); !strings.Contains(logs, "assistant-tasks.admission_memory(") {
			t.Fatalf("logs missing admission_memory hit:\n%s", logs)
		}
	})

	t.Run("explicit memory overrides work on darwin", func(t *testing.T) {
		for _, tc := range []struct {
			name      string
			setting   string
			memFree   int64
			isHub     bool
			wantAdmit bool
			wantRec   bool
		}{
			{
				name:      "per-machine override raises floor to 6 GiB",
				setting:   `{"machines":{"busy":{"min_memory_bytes":6442450944}}}`,
				memFree:   5 * gib,
				wantAdmit: false,
				wantRec:   false,
			},
			{
				name:      "per-machine override lowers floor to 3 GiB for direct and recommend",
				setting:   `{"machines":{"busy":{"min_memory_bytes":3221225472}}}`,
				memFree:   int64(3.5 * float64(gib)),
				wantAdmit: true,
				wantRec:   true,
			},
			{
				name:      "hub_min_memory_bytes lowers darwin hub floor to 2.5 GiB for direct and recommend",
				setting:   `{"hub_min_memory_bytes":2684354560}`,
				memFree:   3 * gib,
				isHub:     true,
				wantAdmit: true,
				wantRec:   true,
			},
		} {
			t.Run(tc.name, func(t *testing.T) {
				s, f, d := admissionHub(t)
				d.machines["idle"] = admissionMachineOS("linux", 8)
				d.samples["idle"] = admissionSampleOptLoad(ptrFloat64(99.0), 16*gib, 2*gib, 1)
				if tc.isHub {
					f.hello.Assistant.MachineID = "busy"
				}
				pinAdmission(t, s, tc.setting)
				d.machines["busy"] = admissionMachineOS("darwin", 14)
				d.samples["busy"] = admissionSampleOptLoad(ptrFloat64(70.0), 32*gib, 32*gib-tc.memFree, 1)

				release, err := s.admitTaskStart(context.Background(), admissionPlanTask("busy", machineFixed))
				if (err == nil) != tc.wantAdmit {
					t.Fatalf("admitted=%v, want %v (err=%v)", err == nil, tc.wantAdmit, err)
				}
				if release != nil {
					release()
				}
				got, ok := s.recommendMachine(context.Background(), "", nil)
				if (ok && got.ID == "busy") != tc.wantRec {
					t.Fatalf("recommendMachine = (%q, %v), want busy=%v", got.ID, ok, tc.wantRec)
				}
			})
		}
	})
}

// Missing optional load degrades safely on darwin, while missing/stale samples, unknown cores, or ambiguous memory
// remain fail-closed.
func TestAdmissionMissingOrAmbiguousResourcesSafeDegradation(t *testing.T) {
	t.Run("nil load passes on darwin with healthy memory", func(t *testing.T) {
		s, _, d := admissionHub(t)
		d.machines["busy"] = admissionMachineOS("darwin", 14)
		d.samples["busy"] = admissionSampleOptLoad(nil, 32*gib, 8*gib, 1)

		release, err := s.admitTaskStart(context.Background(), admissionPlanTask("busy", machineFixed))
		if err != nil {
			t.Fatalf("expected admission to succeed on nil load, got %v", err)
		}
		release()
	})

	t.Run("nil load on darwin still enforces 4 GiB memory floor", func(t *testing.T) {
		s, _, d := admissionHub(t)
		d.machines["busy"] = admissionMachineOS("darwin", 14)
		d.samples["busy"] = admissionSampleOptLoad(nil, 32*gib, 29*gib, 1) // 3 GiB free
		if _, err := s.admitTaskStart(context.Background(), admissionPlanTask("busy", machineFixed)); err == nil ||
			!strings.Contains(err.Error(), admissionText(s, "admission_memory", i18n.Args{
				"available": humanBytes(3 * gib), "limit": humanBytes(4 * gib),
			})) {
			t.Fatalf("want memory refusal with nil load, got %v", err)
		}
	})

	t.Run("fail-closed on missing sample, stale sample, missing system, and ambiguous memory on darwin", func(t *testing.T) {
		for _, tc := range []struct {
			name    string
			setup   func(d *resourceDevs)
			wantKey string
		}{
			{
				name: "nil sample",
				setup: func(d *resourceDevs) {
					d.machines["busy"] = admissionMachineOS("darwin", 14)
				},
				wantKey: "admission_no_metrics",
			},
			{
				name: "stale sample",
				setup: func(d *resourceDevs) {
					d.machines["busy"] = admissionMachineOS("darwin", 14)
					smp := admissionSampleOptLoad(ptrFloat64(0.5), 32*gib, 8*gib, 1)
					smp.T = time.Now().Add(-time.Minute).Unix()
					d.samples["busy"] = smp
				},
				wantKey: "admission_stale",
			},
			{
				name: "missing system info",
				setup: func(d *resourceDevs) {
					d.machines["busy"] = &proto.Machine{OS: "darwin"}
					d.samples["busy"] = admissionSampleOptLoad(ptrFloat64(0.5), 32*gib, 8*gib, 1)
				},
				wantKey: "admission_no_cores",
			},
			{
				name: "ambiguous memory",
				setup: func(d *resourceDevs) {
					d.machines["busy"] = admissionMachineOS("darwin", 14)
					d.samples["busy"] = admissionSampleOptLoad(ptrFloat64(0.5), 0, 0, 1)
				},
				wantKey: "admission_memory_ambiguous",
			},
		} {
			t.Run(tc.name, func(t *testing.T) {
				s, _, d := admissionHub(t)
				tc.setup(d)
				_, err := s.admitTaskStart(context.Background(), admissionPlanTask("busy", machineFixed))
				if err == nil || !strings.Contains(err.Error(), admissionText(s, tc.wantKey)) {
					t.Fatalf("want %s refusal, got %v", tc.wantKey, err)
				}
			})
		}
	})
}

// macOS dynamic swap budget (#18742) and working-session caps remain enforced on darwin alongside the 4 GiB memory
// floor even though the hard load gate is skipped.
func TestAdmissionDarwinSwapAndProcsStillEnforced(t *testing.T) {
	t.Run("heavy macOS swap under high load refused via darwin swap budget", func(t *testing.T) {
		s, _, d := admissionHub(t)
		d.machines["busy"] = admissionMachineOS("darwin", 14)
		// 36 GiB Mac with 6 GiB free (>= 4 GiB memory floor, < 9 GiB quarter RAM) and 12 GiB swap (33% RAM >= 32% limit).
		smp := admissionSampleOptLoad(ptrFloat64(80.0), 36*gib, 30*gib, 1)
		smp.SwapTotal, smp.SwapUsed = 16*gib, 12*gib
		d.samples["busy"] = smp

		_, err := s.admitTaskStart(context.Background(), admissionPlanTask("busy", machineFixed))
		if err == nil || !strings.Contains(err.Error(), swapMemoryRefusal(s, 12*gib, 36*gib, 6*gib, admissionMaxSwapPercent)) {
			t.Fatalf("want darwin swap budget refusal, got %v", err)
		}
	})

	t.Run("normal dynamic macOS swapfile under high load allowed", func(t *testing.T) {
		s, _, d := admissionHub(t)
		d.machines["busy"] = admissionMachineOS("darwin", 14)
		// 36 GiB Mac with 6.5 GiB free and 6/7 GiB dynamic swapfile (85.7% swapfile, 16.7% RAM < 32%) under high load.
		smp := admissionSampleOptLoad(ptrFloat64(80.0), 36*gib, 295*gib/10, 1)
		smp.SwapTotal, smp.SwapUsed = 7*gib, 6*gib
		d.samples["busy"] = smp

		release, err := s.admitTaskStart(context.Background(), admissionPlanTask("busy", machineFixed))
		if err != nil {
			t.Fatalf("healthy darwin machine with normal dynamic swapfile and high load was refused: %v", err)
		}
		release()
	})

	t.Run("working session cap still refused on darwin", func(t *testing.T) {
		s, _, d := admissionHub(t)
		d.machines["busy"] = admissionMachineOS("darwin", 14)
		d.samples["busy"] = admissionSampleOptLoad(ptrFloat64(80.0), 32*gib, 8*gib, 1)
		s.fleetKeepPrevious("busy", workingFleetRows(admissionMaxClaudeProcs))

		_, err := s.admitTaskStart(context.Background(), admissionPlanTask("busy", machineFixed))
		if err == nil || !strings.Contains(err.Error(), admissionText(s, "admission_procs", i18n.Args{
			"count": admissionMaxClaudeProcs, "limit": admissionMaxClaudeProcs,
		})) {
			t.Fatalf("want working-session cap refusal on darwin, got %v", err)
		}
	})
}

// Non-darwin platforms (linux, windows, unknown OS) keep their existing default load and memory semantics unchanged.
func TestAdmissionNonDarwinBehaviorUnchanged(t *testing.T) {
	t.Run("linux still enforces default 4x load hard gate", func(t *testing.T) {
		s, _, d := admissionHub(t)
		healthyIdle(d)
		d.machines["busy"] = admissionMachineOS("linux", 8)
		d.samples["busy"] = admissionSampleOptLoad(ptrFloat64(40.0), 32*gib, 8*gib, 1)

		_, err := s.admitTaskStart(context.Background(), admissionPlanTask("busy", machineFixed))
		want := admissionText(s, "admission_load", i18n.Args{"load": "40.0", "cores": 8, "multiplier": 4.0})
		if err == nil || !strings.Contains(err.Error(), want) {
			t.Fatalf("want linux load refusal %q, got %v", want, err)
		}
		if got, ok := s.recommendMachine(context.Background(), "idle", nil); ok {
			t.Fatalf("overloaded linux must not be recommended, got %q", got.ID)
		}
	})

	t.Run("linux still enforces custom 0.8x load_per_core setting", func(t *testing.T) {
		s, _, d := admissionHub(t)
		pinAdmission(t, s, `{"load_per_core":0.8}`)
		d.machines["busy"] = admissionMachineOS("linux", 14)
		d.samples["busy"] = admissionSampleOptLoad(ptrFloat64(12.0), 32*gib, 8*gib, 1)

		_, err := s.admitTaskStart(context.Background(), admissionPlanTask("busy", machineFixed))
		want := admissionText(s, "admission_load", i18n.Args{"load": "12.0", "cores": 14, "multiplier": 0.8})
		if err == nil || !strings.Contains(err.Error(), want) {
			t.Fatalf("want linux 0.8x load refusal %q, got %v", want, err)
		}
	})

	t.Run("linux keeps 2 GiB direct memory default and 4 GiB recommend floor", func(t *testing.T) {
		s, _, d := admissionHub(t)
		d.machines["busy"] = admissionMachineOS("linux", 8)
		// 3 GiB free memory: above Linux 2 GiB default, below Darwin 4 GiB default.
		d.samples["busy"] = admissionSampleOptLoad(ptrFloat64(1.0), 16*gib, 13*gib, 1)

		release, err := s.admitTaskStart(context.Background(), admissionPlanTask("busy", machineFixed))
		if err != nil {
			t.Fatalf("linux default direct admission changed unexpectedly: %v", err)
		}
		release()

		// recommendMachine still keeps its 4 GiB memory floor on Linux.
		if got, ok := s.recommendMachine(context.Background(), "idle", nil); ok {
			t.Fatalf("linux with 3 GiB free must still be excluded by recommendMachine 4 GiB floor, got %q", got.ID)
		}
		d.samples["busy"] = admissionSampleOptLoad(ptrFloat64(1.0), 16*gib, 8*gib, 1)
		if got, ok := s.recommendMachine(context.Background(), "idle", nil); !ok || got.ID != "busy" {
			t.Fatalf("linux with 8 GiB free should remain recommendable, got (%q, %v)", got.ID, ok)
		}
	})

	t.Run("windows keeps nil-load skip and 2 GiB memory default", func(t *testing.T) {
		s, _, d := admissionHub(t)
		d.machines["busy"] = admissionMachineOS("windows", 8)
		d.samples["busy"] = admissionSampleOptLoad(nil, 16*gib, 13*gib, 1)

		release, err := s.admitTaskStart(context.Background(), admissionPlanTask("busy", machineFixed))
		if err != nil {
			t.Fatalf("windows default admission changed unexpectedly: %v", err)
		}
		release()
	})

	t.Run("unknown OS keeps 4x load hard gate and 2 GiB memory default", func(t *testing.T) {
		s, _, d := admissionHub(t)
		d.machines["busy"] = admissionMachineOS("", 8)
		d.samples["busy"] = admissionSampleOptLoad(ptrFloat64(40.0), 16*gib, 13*gib, 1)

		_, err := s.admitTaskStart(context.Background(), admissionPlanTask("busy", machineFixed))
		want := admissionText(s, "admission_load", i18n.Args{"load": "40.0", "cores": 8, "multiplier": 4.0})
		if err == nil || !strings.Contains(err.Error(), want) {
			t.Fatalf("want unknown-OS load refusal %q, got %v", want, err)
		}

		d.samples["busy"] = admissionSampleOptLoad(ptrFloat64(1.0), 16*gib, 13*gib, 1)
		release, err := s.admitTaskStart(context.Background(), admissionPlanTask("busy", machineFixed))
		if err != nil {
			t.Fatalf("unknown-OS 2 GiB memory default changed unexpectedly: %v", err)
		}
		release()
	})
}
