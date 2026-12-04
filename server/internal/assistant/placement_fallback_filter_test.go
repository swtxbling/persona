package assistant

import (
	"context"
	"encoding/json"
	"net/http"
	"slices"
	"strings"
	"testing"

	"github.com/nwverse/persona/server/internal/i18n"
	"github.com/nwverse/persona/server/internal/proto"
)

func setSampleDisk(s *proto.MetricSample, totalBytes, freeBytes int64) {
	s.DiskTotal = totalBytes
	s.DiskUsed = totalBytes - freeBytes
}

func TestPlacementFallbackDefaultBehaviorUnchangedWhenUnconfigured(t *testing.T) {
	t.Run("low-disk-and-missing-disk-unchanged-when-threshold-unset", func(t *testing.T) {
		e := newPlacementTestEnv(t)
		ctx := context.Background()
		// Default AdmissionSettings has MinDiskFreeBytes == nil: even a nearly full disk or absent disk telemetry
		// remains eligible so existing default behavior is preserved.
		setSampleDisk(e.d.samples["linux-idle"], 100*gib, 100*(1<<20)) // 100 MiB free
		// linux-heavy leaves DiskTotal=0, DiskUsed=0 (disk telemetry absent).
		planID := createFallbackPlan(t, e, queuedFallbackTask(t, map[string]any{
			"placement_constraints": map[string]any{
				"os":           "linux",
				"capabilities": []string{"custom-ext-inventory"},
			},
		}))

		e.s.sweepPendingPlacement(ctx)
		waitFor(t, "unconfigured fallback starts on lowest-load machine", func() bool {
			return len(taskStartMachines(e.f.fakeHub)) == 1 && e.s.taskStarting.Load() == 0
		})
		if starts := taskStartMachines(e.f.fakeHub); starts[0] != "linux-idle" {
			t.Fatalf("started on %v, want [linux-idle]", starts)
		}
		p, err := e.s.loadPlan(ctx, planID)
		if err != nil {
			t.Fatal(err)
		}
		if p.Tasks[0].Queue != nil {
			t.Fatalf("expected task to leave queue, got %+v", p.Tasks[0].Queue)
		}
	})

	t.Run("missing-disk-eligible-when-explicitly-zero", func(t *testing.T) {
		e := newPlacementTestEnv(t)
		ctx := context.Background()
		pinAdmission(t, e.s, `{"min_disk_free_bytes":0}`)
		// Both linux-idle and linux-heavy leave disk telemetry unset.
		_ = createFallbackPlan(t, e, queuedFallbackTask(t, nil))

		e.s.sweepPendingPlacement(ctx)
		waitFor(t, "zero disk threshold starts on lowest-load machine", func() bool {
			return len(taskStartMachines(e.f.fakeHub)) == 1 && e.s.taskStarting.Load() == 0
		})
		if starts := taskStartMachines(e.f.fakeHub); starts[0] != "linux-idle" {
			t.Fatalf("started on %v, want [linux-idle]", starts)
		}
	})
}

func TestPlacementFallbackDiskThresholdFiltering(t *testing.T) {
	t.Run("skips-low-disk-machine-and-picks-healthy-alternative", func(t *testing.T) {
		e := newPlacementTestEnv(t)
		ctx := context.Background()
		e.f.hello.Locale = "en"
		pinAdmission(t, e.s, `{"min_disk_free_bytes":21474836480}`) // 20 GiB
		setSampleDisk(e.d.samples["linux-idle"], 100*gib, 5*gib)    // below 20 GiB
		setSampleDisk(e.d.samples["linux-heavy"], 200*gib, 80*gib)  // healthy
		setSampleDisk(e.d.samples["hub-1"], 500*gib, 300*gib)

		planID := createFallbackPlan(t, e, queuedFallbackTask(t, nil))
		e.s.sweepPendingPlacement(ctx)
		waitFor(t, "fallback picks healthy disk machine", func() bool {
			return len(taskStartMachines(e.f.fakeHub)) == 1 && e.s.taskStarting.Load() == 0
		})
		if starts := taskStartMachines(e.f.fakeHub); starts[0] != "linux-heavy" {
			t.Fatalf("started on %v, want [linux-heavy]", starts)
		}
		p, _ := e.s.loadPlan(ctx, planID)
		if hits := placementAuditHitKeys(t, p.Tasks[0].Placement, "linux-idle"); !slices.Contains(hits, "assistant-tasks.admission_disk") {
			t.Fatalf("linux-idle audit hits = %v, want assistant-tasks.admission_disk", hits)
		}
		cand := p.Tasks[0].Placement.candidate("linux-heavy")
		if cand.DiskFreeBytes == nil || *cand.DiskFreeBytes != 80*gib {
			t.Fatalf("linux-heavy audit disk_free_bytes = %v, want %d", cand.DiskFreeBytes, 80*gib)
		}
	})

	t.Run("exact-threshold-allowed-one-byte-below-and-zero-free-rejected", func(t *testing.T) {
		const threshold = 20 * gib
		for _, tc := range []struct {
			name      string
			total     int64
			used      int64
			wantPick  string
			wantHitOn string
			wantKey   string
		}{
			{"exact-threshold-allowed", 100 * gib, 80 * gib, "linux-idle", "", ""},
			{"one-byte-below-rejected", 100 * gib, 80*gib + 1, "linux-heavy", "linux-idle", "assistant-tasks.admission_disk"},
			{"full-disk-zero-free-rejected", 100 * gib, 100 * gib, "linux-heavy", "linux-idle", "assistant-tasks.admission_disk"},
		} {
			t.Run(tc.name, func(t *testing.T) {
				e := newPlacementTestEnv(t)
				ctx := context.Background()
				pinAdmission(t, e.s, `{"min_disk_free_bytes":21474836480}`)
				e.d.samples["linux-idle"].DiskTotal = tc.total
				e.d.samples["linux-idle"].DiskUsed = tc.used
				setSampleDisk(e.d.samples["linux-heavy"], 200*gib, threshold+10*gib)

				planID := createFallbackPlan(t, e, queuedFallbackTask(t, nil))
				e.s.sweepPendingPlacement(ctx)
				waitFor(t, "boundary fallback completes", func() bool {
					return len(taskStartMachines(e.f.fakeHub)) == 1 && e.s.taskStarting.Load() == 0
				})
				if starts := taskStartMachines(e.f.fakeHub); starts[0] != tc.wantPick {
					t.Fatalf("started on %v, want [%s]", starts, tc.wantPick)
				}
				if tc.wantHitOn != "" {
					p, _ := e.s.loadPlan(ctx, planID)
					if hits := placementAuditHitKeys(t, p.Tasks[0].Placement, tc.wantHitOn); !slices.Contains(hits, tc.wantKey) {
						t.Fatalf("%s hits = %v, want %s", tc.wantHitOn, hits, tc.wantKey)
					}
				}
			})
		}
	})

	t.Run("missing-and-ambiguous-disk-telemetry-filtered-safely-with-distinct-reason", func(t *testing.T) {
		for _, tc := range []struct {
			name  string
			total int64
			used  int64
		}{
			{"missing-disk-sample", 0, 0},
			{"zero-used-ambiguous", 100 * gib, 0},
			{"used-exceeds-total", 100 * gib, 120 * gib},
			{"negative-used", 100 * gib, -1},
		} {
			t.Run(tc.name, func(t *testing.T) {
				e := newPlacementTestEnv(t)
				ctx := context.Background()
				e.f.hello.Locale = "en"
				pinAdmission(t, e.s, `{"min_disk_free_bytes":21474836480}`)
				e.d.samples["linux-idle"].DiskTotal = tc.total
				e.d.samples["linux-idle"].DiskUsed = tc.used
				setSampleDisk(e.d.samples["linux-heavy"], 200*gib, 50*gib)

				planID := createFallbackPlan(t, e, queuedFallbackTask(t, nil))
				e.s.sweepPendingPlacement(ctx)
				waitFor(t, "fallback picks machine with verified disk", func() bool {
					return len(taskStartMachines(e.f.fakeHub)) == 1 && e.s.taskStarting.Load() == 0
				})
				if starts := taskStartMachines(e.f.fakeHub); starts[0] != "linux-heavy" {
					t.Fatalf("started on %v, want [linux-heavy]", starts)
				}
				p, _ := e.s.loadPlan(ctx, planID)
				if hits := placementAuditHitKeys(t, p.Tasks[0].Placement, "linux-idle"); !slices.Contains(hits, "assistant-tasks.admission_disk_unknown") {
					t.Fatalf("linux-idle audit hits = %v, want assistant-tasks.admission_disk_unknown", hits)
				}
			})
		}
	})

	t.Run("per-machine-override-and-zero-opt-out", func(t *testing.T) {
		t.Run("per-machine-lower-floor-admits-machine", func(t *testing.T) {
			e := newPlacementTestEnv(t)
			ctx := context.Background()
			// Global 50 GiB, per-machine 10 GiB on linux-idle (has 20 GiB free).
			pinAdmission(t, e.s, `{"min_disk_free_bytes":53687091200,"machines":{"linux-idle":{"min_disk_free_bytes":10737418240}}}`)
			setSampleDisk(e.d.samples["linux-idle"], 100*gib, 20*gib)
			setSampleDisk(e.d.samples["linux-heavy"], 200*gib, 80*gib)

			_ = createFallbackPlan(t, e, queuedFallbackTask(t, nil))
			e.s.sweepPendingPlacement(ctx)
			waitFor(t, "per-machine override selects linux-idle", func() bool {
				return len(taskStartMachines(e.f.fakeHub)) == 1 && e.s.taskStarting.Load() == 0
			})
			if starts := taskStartMachines(e.f.fakeHub); starts[0] != "linux-idle" {
				t.Fatalf("started on %v, want [linux-idle]", starts)
			}
		})

		t.Run("per-machine-zero-disables-global-floor", func(t *testing.T) {
			e := newPlacementTestEnv(t)
			ctx := context.Background()
			pinAdmission(t, e.s, `{"min_disk_free_bytes":53687091200,"machines":{"linux-idle":{"min_disk_free_bytes":0}}}`)
			// linux-idle has no disk sample at all, yet opt-out 0 disables the disk check on it.
			setSampleDisk(e.d.samples["linux-heavy"], 200*gib, 80*gib)

			_ = createFallbackPlan(t, e, queuedFallbackTask(t, nil))
			e.s.sweepPendingPlacement(ctx)
			waitFor(t, "per-machine zero opt-out selects linux-idle", func() bool {
				return len(taskStartMachines(e.f.fakeHub)) == 1 && e.s.taskStarting.Load() == 0
			})
			if starts := taskStartMachines(e.f.fakeHub); starts[0] != "linux-idle" {
				t.Fatalf("started on %v, want [linux-idle]", starts)
			}
		})

		t.Run("per-machine-floor-applies-even-without-global-floor", func(t *testing.T) {
			e := newPlacementTestEnv(t)
			ctx := context.Background()
			pinAdmission(t, e.s, `{"machines":{"linux-idle":{"min_disk_free_bytes":107374182400}}}`) // 100 GiB on linux-idle only
			setSampleDisk(e.d.samples["linux-idle"], 120*gib, 50*gib)                                // below 100 GiB
			// linux-heavy leaves disk unset and has no floor.
			_ = createFallbackPlan(t, e, queuedFallbackTask(t, nil))
			e.s.sweepPendingPlacement(ctx)
			waitFor(t, "per-machine floor skips linux-idle", func() bool {
				return len(taskStartMachines(e.f.fakeHub)) == 1 && e.s.taskStarting.Load() == 0
			})
			if starts := taskStartMachines(e.f.fakeHub); starts[0] != "linux-heavy" {
				t.Fatalf("started on %v, want [linux-heavy]", starts)
			}
		})
	})

	t.Run("all-non-hub-fail-disk-keeps-hub-protected-and-reports-clear-reasons", func(t *testing.T) {
		e := newPlacementTestEnv(t)
		ctx := context.Background()
		e.f.hello.Locale = "en"
		pinAdmission(t, e.s, `{"min_disk_free_bytes":21474836480}`) // 20 GiB
		setSampleDisk(e.d.samples["linux-idle"], 100*gib, 5*gib)    // low disk
		// linux-heavy has missing disk telemetry (DiskTotal=0, DiskUsed=0).
		setSampleDisk(e.d.samples["hub-1"], 500*gib, 300*gib)

		planID := createFallbackPlan(t, e, queuedFallbackTask(t, nil))
		e.s.sweepPendingPlacement(ctx)
		if starts := taskStartMachines(e.f.fakeHub); len(starts) != 0 {
			t.Fatalf("hub must stay protected when non-hub workers fail disk gate: %v", starts)
		}
		p, _ := e.s.loadPlan(ctx, planID)
		if p.Tasks[0].Queue == nil || p.Tasks[0].Queue.Attempt != 1 {
			t.Fatalf("expected queued attempt 1, got %+v", p.Tasks[0].Queue)
		}
		for _, want := range []string{"Linux Idle", "5.0 GiB", "20.0 GiB", "Linux Heavy", "missing or ambiguous", "Hub", "require_hub=false"} {
			if !strings.Contains(p.Tasks[0].Queue.Reason, want) {
				t.Errorf("queue reason missing %q: %s", want, p.Tasks[0].Queue.Reason)
			}
		}
		logs := e.logsText()
		for _, want := range []string{
			"assistant-tasks.admission_disk(available=5.0 GiB,limit=20.0 GiB)",
			"assistant-tasks.admission_disk_unknown(limit=20.0 GiB)",
		} {
			if !strings.Contains(logs, want) {
				t.Errorf("diagnostic logs missing %q:\n%s", want, logs)
			}
		}
	})

	t.Run("hub-only-low-disk-refuses-without-starting", func(t *testing.T) {
		e := newPlacementTestEnv(t)
		ctx := context.Background()
		e.f.hello.Locale = "en"
		e.setDevicesOnline(map[string]bool{"hub-1": true})
		pinAdmission(t, e.s, `{"min_disk_free_bytes":21474836480}`)
		setSampleDisk(e.d.samples["hub-1"], 100*gib, 4*gib)

		planID := createFallbackPlan(t, e, queuedFallbackTask(t, nil))
		e.s.sweepPendingPlacement(ctx)
		if starts := taskStartMachines(e.f.fakeHub); len(starts) != 0 {
			t.Fatalf("low-disk hub must not start agent: %v", starts)
		}
		p, _ := e.s.loadPlan(ctx, planID)
		if p.Tasks[0].Queue == nil || strings.Contains(p.Tasks[0].Queue.Reason, "require_hub=false") {
			t.Fatalf("hub-only failure should report disk reason, not hub_excluded: %+v", p.Tasks[0].Queue)
		}
		if !strings.Contains(p.Tasks[0].Queue.Reason, "4.0 GiB") || !strings.Contains(p.Tasks[0].Queue.Reason, "20.0 GiB") {
			t.Fatalf("queue reason missing hub disk numbers: %s", p.Tasks[0].Queue.Reason)
		}
	})

	t.Run("external-scheduler-assign-enforces-disk-threshold", func(t *testing.T) {
		e := newPlacementTestEnv(t)
		ctx := context.Background()
		e.f.hello.Locale = "en"
		pinAdmission(t, e.s, `{"min_disk_free_bytes":21474836480}`)
		setSampleDisk(e.d.samples["linux-idle"], 100*gib, 3*gib)
		setSampleDisk(e.d.samples["linux-heavy"], 200*gib, 100*gib)
		_ = e.doReq(http.MethodGet, "/api/v1/assistant/placement/pending", roleExtension, "sched-ext", "")

		planID := createFallbackPlan(t, e, queuedFallbackTask(t, nil))
		p, _ := e.s.loadPlan(ctx, planID)
		todoID := p.Tasks[0].TodoID

		rec := e.doReq(http.MethodPost, "/api/v1/assistant/placement/"+todoID+"/assign", roleExtension, "sched-ext",
			`{"machine":"linux-idle","reason":"pick idle","version":1}`)
		body := rec.Body.String()
		if rec.Code != http.StatusUnprocessableEntity || !strings.Contains(body, "admission_refused") || !strings.Contains(body, "3.0 GiB") {
			t.Fatalf("assign low-disk = %d %s, want 422 admission_refused naming 3.0 GiB", rec.Code, body)
		}
		if starts := taskStartMachines(e.f.fakeHub); len(starts) != 0 {
			t.Fatalf("refused low-disk assign must not start: %v", starts)
		}
	})
}

func TestPlacementFallbackDedicatedMachineIsolation(t *testing.T) {
	t.Run("generic-auto-placement-avoids-dedicated-machine", func(t *testing.T) {
		e := newPlacementTestEnv(t)
		ctx := context.Background()
		e.f.hello.Locale = "en"
		pinAdmission(t, e.s, `{"machines":{"linux-idle":{"dedicated_capabilities":["gpu"]}}}`)

		planID := createFallbackPlan(t, e, queuedFallbackTask(t, nil))
		e.s.sweepPendingPlacement(ctx)
		waitFor(t, "generic task skips dedicated machine", func() bool {
			return len(taskStartMachines(e.f.fakeHub)) == 1 && e.s.taskStarting.Load() == 0
		})
		if starts := taskStartMachines(e.f.fakeHub); starts[0] != "linux-heavy" {
			t.Fatalf("started on %v, want [linux-heavy]", starts)
		}
		p, _ := e.s.loadPlan(ctx, planID)
		if hits := placementAuditHitKeys(t, p.Tasks[0].Placement, "linux-idle"); !slices.Contains(hits, "dedicated_machine") {
			t.Fatalf("linux-idle audit hits = %v, want dedicated_machine", hits)
		}
	})

	t.Run("explicit-matching-capability-selects-dedicated-and-excludes-general", func(t *testing.T) {
		e := newPlacementTestEnv(t)
		ctx := context.Background()
		e.f.hello.Locale = "en"
		// Make linux-heavy much less loaded than linux-idle so linux-heavy would win unless dedicated-capability
		// matching restricts the task to machines declaring "gpu".
		e.d.samples["linux-heavy"] = admissionSample(0.1, 32<<30, 4<<30, 0)
		e.d.samples["linux-idle"] = admissionSample(4.0, 32<<30, 20<<30, 2)
		pinAdmission(t, e.s, `{"machines":{"linux-idle":{"dedicated_capabilities":["gpu","cuda"]}}}`)

		planID := createFallbackPlan(t, e, queuedFallbackTask(t, map[string]any{
			"placement_constraints": map[string]any{
				"os":           "linux",
				"capabilities": []string{"GPU"}, // case-insensitive
			},
		}))
		e.s.sweepPendingPlacement(ctx)
		waitFor(t, "explicit capability picks dedicated machine", func() bool {
			return len(taskStartMachines(e.f.fakeHub)) == 1 && e.s.taskStarting.Load() == 0
		})
		if starts := taskStartMachines(e.f.fakeHub); starts[0] != "linux-idle" {
			t.Fatalf("started on %v, want [linux-idle]", starts)
		}
		p, _ := e.s.loadPlan(ctx, planID)
		if hits := placementAuditHitKeys(t, p.Tasks[0].Placement, "linux-heavy"); !slices.Contains(hits, "capability_mismatch") {
			t.Fatalf("linux-heavy audit hits = %v, want capability_mismatch", hits)
		}
	})

	t.Run("non-matching-capability-still-excludes-dedicated-machine", func(t *testing.T) {
		e := newPlacementTestEnv(t)
		ctx := context.Background()
		e.f.hello.Locale = "en"
		pinAdmission(t, e.s, `{"machines":{"linux-idle":{"dedicated_capabilities":["gpu"]},"linux-heavy":{"dedicated_capabilities":["ci-runner"]}}}`)

		planID := createFallbackPlan(t, e, queuedFallbackTask(t, map[string]any{
			"placement_constraints": map[string]any{
				"os":           "linux",
				"capabilities": []string{"ci-runner"},
			},
		}))
		e.s.sweepPendingPlacement(ctx)
		waitFor(t, "matching ci-runner picks linux-heavy", func() bool {
			return len(taskStartMachines(e.f.fakeHub)) == 1 && e.s.taskStarting.Load() == 0
		})
		if starts := taskStartMachines(e.f.fakeHub); starts[0] != "linux-heavy" {
			t.Fatalf("started on %v, want [linux-heavy]", starts)
		}
		p, _ := e.s.loadPlan(ctx, planID)
		if hits := placementAuditHitKeys(t, p.Tasks[0].Placement, "linux-idle"); !slices.Contains(hits, "dedicated_machine") {
			t.Fatalf("linux-idle audit hits = %v, want dedicated_machine", hits)
		}
	})

	t.Run("explicit-machine-bypasses-dedicated-isolation", func(t *testing.T) {
		e := newPlacementTestEnv(t)
		ctx := context.Background()
		pinAdmission(t, e.s, `{"machines":{"linux-idle":{"dedicated_capabilities":["gpu"]}}}`)

		_, err := e.s.toolTaskPlan(ctx, "conv_pub", json.RawMessage(`{
			"tasks":[{
				"title":"Explicit dedicated target",
				"prompt":"Run directly on dedicated host",
				"machine":"linux-idle",
				"cwd":"~/repo",
				"role":"worker",
				"readonly":true,
				"goal":"Confirm explicit machine allowed",
				"user_requested":true,
				"why":"Explicitly chosen"
			}]
		}`))
		if err != nil {
			t.Fatal(err)
		}
		waitFor(t, "explicit machine starts on dedicated host", func() bool {
			return len(taskStartMachines(e.f.fakeHub)) == 1 && e.s.taskStarting.Load() == 0
		})
		if starts := taskStartMachines(e.f.fakeHub); starts[0] != "linux-idle" {
			t.Fatalf("started on %v, want [linux-idle]", starts)
		}
	})

	t.Run("all-online-machines-dedicated-stays-queued-with-clear-diagnostics", func(t *testing.T) {
		e := newPlacementTestEnv(t)
		ctx := context.Background()
		e.f.hello.Locale = "en"
		e.setDevicesOnline(map[string]bool{"hub-1": true, "linux-idle": true, "linux-heavy": true})
		pinAdmission(t, e.s, `{"machines":{
			"hub-1":{"dedicated_capabilities":["hub-ops"]},
			"linux-idle":{"dedicated_capabilities":["gpu"]},
			"linux-heavy":{"dedicated_capabilities":["ci-runner"]}
		}}`)

		planID := createFallbackPlan(t, e, queuedFallbackTask(t, nil))
		e.s.sweepPendingPlacement(ctx)
		if starts := taskStartMachines(e.f.fakeHub); len(starts) != 0 {
			t.Fatalf("all-dedicated fleet must not start generic task: %v", starts)
		}
		p, _ := e.s.loadPlan(ctx, planID)
		if p.Tasks[0].Queue == nil || p.Tasks[0].Queue.Attempt != 1 {
			t.Fatalf("expected queued attempt 1, got %+v", p.Tasks[0].Queue)
		}
		for _, want := range []string{"Linux Idle", "dedicated to gpu", "Linux Heavy", "dedicated to ci-runner", "Hub", "dedicated to hub-ops"} {
			if !strings.Contains(p.Tasks[0].Queue.Reason, want) {
				t.Errorf("queue reason missing %q: %s", want, p.Tasks[0].Queue.Reason)
			}
		}
		logs := e.logsText()
		for _, want := range []string{
			"dedicated_machine(capabilities=gpu)",
			"dedicated_machine(capabilities=ci-runner)",
			"dedicated_machine(capabilities=hub-ops)",
		} {
			if !strings.Contains(logs, want) {
				t.Errorf("logs missing %q:\n%s", want, logs)
			}
		}
	})

	t.Run("external-scheduler-assign-enforces-dedicated-isolation", func(t *testing.T) {
		e := newPlacementTestEnv(t)
		ctx := context.Background()
		pinAdmission(t, e.s, `{"machines":{"linux-idle":{"dedicated_capabilities":["gpu"]}}}`)
		_ = e.doReq(http.MethodGet, "/api/v1/assistant/placement/pending", roleExtension, "sched-ext", "")

		// Generic task cannot be assigned to dedicated machine.
		genericPlanID := createFallbackPlan(t, e, queuedFallbackTask(t, nil))
		gp, _ := e.s.loadPlan(ctx, genericPlanID)
		rec := e.doReq(http.MethodPost, "/api/v1/assistant/placement/"+gp.Tasks[0].TodoID+"/assign", roleExtension, "sched-ext",
			`{"machine":"linux-idle","reason":"try dedicated","version":1}`)
		if rec.Code != http.StatusUnprocessableEntity || !strings.Contains(rec.Body.String(), `"constraint":"dedicated_machine"`) {
			t.Fatalf("generic assign to dedicated = %d %s, want 422 dedicated_machine", rec.Code, rec.Body.String())
		}

		// Task requesting matching capability can be assigned to dedicated machine.
		gpuPlanID := createFallbackPlan(t, e, queuedFallbackTask(t, map[string]any{
			"placement_constraints": map[string]any{"os": "linux", "capabilities": []string{"gpu"}},
		}))
		pp, _ := e.s.loadPlan(ctx, gpuPlanID)
		rec = e.doReq(http.MethodPost, "/api/v1/assistant/placement/"+pp.Tasks[0].TodoID+"/assign", roleExtension, "sched-ext",
			`{"machine":"linux-idle","reason":"gpu requested","version":1}`)
		if rec.Code != http.StatusOK {
			t.Fatalf("gpu assign to dedicated = %d %s, want 200", rec.Code, rec.Body.String())
		}
		waitFor(t, "assigned gpu task starts on dedicated host", func() bool {
			return len(taskStartMachines(e.f.fakeHub)) == 1 && e.s.taskStarting.Load() == 0
		})
		if starts := taskStartMachines(e.f.fakeHub); starts[0] != "linux-idle" {
			t.Fatalf("started on %v, want [linux-idle]", starts)
		}
	})

	t.Run("flexible-reroute-detour-and-recommendation-avoid-dedicated-machine", func(t *testing.T) {
		s, _, d := admissionHub(t)
		healthyIdle(d)
		d.machines["busy"] = admissionMachine(8)
		d.samples["busy"] = admissionSample(40.0, 16*gib, 15*gib, 2) // overloaded
		pinAdmission(t, s, `{"machines":{"idle":{"dedicated_capabilities":["gpu"]}}}`)
		ctx := context.Background()

		// Flexible reroute must not move generic task onto dedicated idle machine.
		task := admissionPlanTask("busy", machineFlexible)
		_, err := s.admitTaskStart(ctx, task)
		if err == nil {
			t.Fatal("expected refusal when only alternative is dedicated")
		}
		if task.Machine != "busy" {
			t.Fatalf("flexible generic task must not move onto dedicated machine: %+v", task)
		}
		if strings.Contains(err.Error(), "Recommended computer: Idle") {
			t.Fatalf("admission refusal must not recommend dedicated machine: %v", err)
		}

		// Launcher health detour must not move generic flexible task onto dedicated machine either.
		s.health.loaded = true
		s.health.recs = map[string]*LauncherHealth{"busy/work": failingUsageLimit("busy", "work")}
		if moved := s.healthyPlace(ctx, admissionPlanTask("busy", machineFlexible)); moved {
			t.Fatal("healthyPlace must not detour generic task onto dedicated machine")
		}
	})

	t.Run("dedicated-machine-still-enforces-disk-threshold", func(t *testing.T) {
		e := newPlacementTestEnv(t)
		ctx := context.Background()
		e.f.hello.Locale = "en"
		pinAdmission(t, e.s, `{"min_disk_free_bytes":21474836480,"machines":{"linux-idle":{"dedicated_capabilities":["gpu"]}}}`)
		setSampleDisk(e.d.samples["linux-idle"], 100*gib, 2*gib)   // dedicated GPU, but low disk
		setSampleDisk(e.d.samples["linux-heavy"], 200*gib, 80*gib) // healthy disk, lacks gpu
		setSampleDisk(e.d.samples["hub-1"], 500*gib, 300*gib)

		planID := createFallbackPlan(t, e, queuedFallbackTask(t, map[string]any{
			"placement_constraints": map[string]any{"os": "linux", "capabilities": []string{"gpu"}},
		}))
		e.s.sweepPendingPlacement(ctx)
		if starts := taskStartMachines(e.f.fakeHub); len(starts) != 0 {
			t.Fatalf("task must not start when dedicated GPU host is low on disk: %v", starts)
		}
		p, _ := e.s.loadPlan(ctx, planID)
		if p.Tasks[0].Queue == nil {
			t.Fatal("expected task to remain queued")
		}
		for _, want := range []string{"Linux Idle", "2.0 GiB", "20.0 GiB", "Linux Heavy", "missing capability gpu"} {
			if !strings.Contains(p.Tasks[0].Queue.Reason, want) {
				t.Errorf("queue reason missing %q: %s", want, p.Tasks[0].Queue.Reason)
			}
		}
	})
}

func TestAdmissionDiskAndDedicatedSettingsValidationAndCard(t *testing.T) {
	t.Run("validation", func(t *testing.T) {
		s := newTestService(t, newFakeHub().withMachine())
		tooMany := make([]string, placementMaxCapabilities+1)
		for i := range tooMany {
			tooMany[i] = "cap-" + string(rune('a'+i))
		}
		tooManyJSON, _ := json.Marshal(map[string]any{
			"machines": map[string]any{"m1": map[string]any{"dedicated_capabilities": tooMany}},
		})
		longTag := strings.Repeat("a", placementMaxTagRunes+1)

		for _, tc := range []struct {
			name string
			val  string
			want string
		}{
			{"negative-global-disk", `{"min_disk_free_bytes":-1}`, "min_disk_free_bytes"},
			{"negative-machine-disk", `{"machines":{"m1":{"min_disk_free_bytes":-10}}}`, "machines.min_disk_free_bytes"},
			{"empty-dedicated-tag", `{"machines":{"m1":{"dedicated_capabilities":["  "]}}}`, "non-empty"},
			{"duplicate-dedicated-tag", `{"machines":{"m1":{"dedicated_capabilities":["GPU","gpu"]}}}`, "twice"},
			{"too-long-dedicated-tag", `{"machines":{"m1":{"dedicated_capabilities":["` + longTag + `"]}}}`, "exceeds"},
			{"too-many-dedicated-tags", string(tooManyJSON), "at most"},
		} {
			t.Run(tc.name, func(t *testing.T) {
				r := s.Tool(context.Background(), ToolCall{
					Name: "persona_settings", MachineID: "mac", SessionID: "main-1",
					Arguments: json.RawMessage(`{"action":"set","key":"assistant.admission","value":` + tc.val + `}`),
				})
				if !r.IsError || !strings.Contains(r.Content[0].Text, tc.want) {
					t.Fatalf("val=%s got err=%v text=%q, want substring %q", tc.val, r.IsError, r.Content[0].Text, tc.want)
				}
			})
		}

		// Valid zero and positive disk floors and valid dedicated capabilities pass validation.
		var valid AdmissionSettings
		if err := json.Unmarshal([]byte(`{"min_disk_free_bytes":0,"machines":{"m1":{"min_disk_free_bytes":10737418240,"dedicated_capabilities":["gpu","ios-build"]}}}`), &valid); err != nil {
			t.Fatal(err)
		}
		if err := valid.validate(); err != nil {
			t.Fatalf("valid admission settings failed validation: %v", err)
		}
	})

	t.Run("approval-card-en", func(t *testing.T) {
		got := admissionCardFor(t, i18n.En,
			`{"min_disk_free_bytes":21474836480,"machines":{"gpu-box":{"dedicated_capabilities":["gpu"]}}}`,
			`{"min_disk_free_bytes":32212254720,"machines":{"gpu-box":{"min_disk_free_bytes":0,"dedicated_capabilities":["gpu","cuda"]}}}`,
			"")
		want := []string{
			"Execution Agent admission gate:",
			"- Free disk space an Agent’s start needs, every computer: 20.0 GiB → 30.0 GiB",
			"- Free disk space an Agent’s start needs, gpu-box: 20.0 GiB (the line for every computer) → Off",
			"- Dedicated capabilities, gpu-box: gpu → gpu, cuda",
		}
		if strings.Join(got, "\n") != strings.Join(want, "\n") {
			t.Fatalf("card:\n%s\nwant:\n%s", strings.Join(got, "\n"), strings.Join(want, "\n"))
		}
	})

	t.Run("approval-card-all-languages-and-newline-safe", func(t *testing.T) {
		before := `{}`
		after := `{"min_disk_free_bytes":21474836480,"machines":{"box":{"min_disk_free_bytes":10737418240,"dedicated_capabilities":["gpu","build"]}}}`
		wantLen := len(admissionCardFor(t, i18n.En, before, after, "hub"))
		if wantLen != 4 {
			t.Fatalf("en card len = %d, want 4", wantLen)
		}
		for _, lang := range []i18n.Lang{i18n.En, i18n.ZhHans, i18n.Ja} {
			lines := admissionCardFor(t, lang, before, after, "hub")
			if len(lines) != wantLen {
				t.Errorf("%s: got %d lines, want %d:\n%s", lang, len(lines), wantLen, strings.Join(lines, "\n"))
			}
			for _, line := range lines {
				if strings.ContainsAny(line, "{}") || strings.Contains(line, "assistant-settings_tool.") || strings.Contains(line, "_") {
					t.Errorf("%s: unfinished card line %q", lang, line)
				}
			}
		}
		// Newline inside a dedicated capability cannot forge an extra card row.
		forged := `gpu\n- The gate: On → Off`
		forgedLines := admissionCardFor(t, i18n.En, `{}`, `{"machines":{"box":{"dedicated_capabilities":["`+forged+`"]}}}`, "")
		if len(forgedLines) != 2 {
			t.Fatalf("forged tag produced %d lines, want 2:\n%s", len(forgedLines), strings.Join(forgedLines, "\n"))
		}
	})
}
