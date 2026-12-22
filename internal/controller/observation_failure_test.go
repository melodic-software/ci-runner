package controller

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"sync"
	"testing"
	"time"

	"github.com/melodic-software/ci-runner/internal/config"
	"github.com/melodic-software/ci-runner/internal/model"
	"github.com/melodic-software/ci-runner/internal/scaleset"
	statepkg "github.com/melodic-software/ci-runner/internal/state"
)

var healthyReading = model.ResourceSnapshot{TotalMemoryBytes: 64 << 30, AvailableMemoryBytes: 64 << 30, CPUUtilizationPercent: 10}

func offeredCapacities(harness *harness) []int {
	var offered []int
	for _, call := range harness.scaleSets.SnapshotCalls() {
		if call.Operation == "statistics" {
			offered = append(offered, call.MaxCapacity)
		}
	}
	return offered
}

func assertBlockedWithRealReading(t *testing.T, result ReconcileResult, code string) {
	t.Helper()
	if !result.NewWorkBlocked {
		t.Error("the step did not report new work as blocked")
	}
	assertProblemCode(t, result.Observed.Problems, code)
	if hasProblem(result.Observed.Problems, "invalid-resource-observation", "") {
		t.Errorf("a valid CPU and memory reading was reported as invalid: %#v", result.Observed.Problems)
	}
	if result.Observed.Resources != healthyReading {
		t.Errorf("resource reading = %#v, want the real one %#v", result.Observed.Resources, healthyReading)
	}
	if result.Observed.ResourceGate != (model.ResourceGateState{}) {
		t.Errorf("resource gate = %#v, want it open", result.Observed.ResourceGate)
	}
}

func TestUnreadableStateBlocksNewWorkForOneStepAndKeepsTheReading(t *testing.T) {
	t.Parallel()
	idle := []model.Worker{{ID: "idle", Name: "runner", PoolID: "org", RunnerID: 41, State: model.WorkerIdle}}
	failure := errors.New("unreadable for the test")
	tests := []struct {
		name        string
		workers     []model.Worker
		fail        func(*harness)
		code        string
		wantOffered int
		wantStarts  int
	}{
		{
			name: "worker inventory", code: "worker-inventory-error",
			fail: func(h *harness) { h.runtime.listErr, h.runtime.listErrAt = failure, 1 },
		},
		{
			name: "job index", workers: idle, code: "job-index-error",
			fail: func(h *harness) { h.jobs.err, h.jobs.errAt = failure, 1 },
		},
		{
			name: "worker inventory before the poll", code: "worker-pre-poll-refresh-error", wantStarts: 1,
			fail: func(h *harness) { h.runtime.listErr, h.runtime.listErrAt = failure, 3 },
		},
		{
			name: "job index before the poll", code: "job-index-pre-poll-refresh-error", wantStarts: 1,
			fail: func(h *harness) { h.jobs.err, h.jobs.errAt = failure, 1 },
		},
		{
			name: "worker inventory after the poll", workers: idle, code: "worker-refresh-error", wantOffered: 3,
			fail: func(h *harness) { h.runtime.listErr, h.runtime.listErrAt = failure, 2 },
		},
		{
			name: "job index after the poll", workers: idle, code: "job-index-refresh-error", wantOffered: 3,
			fail: func(h *harness) { h.jobs.err, h.jobs.errAt = failure, 2 },
		},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			t.Parallel()
			harness := newHarness(t, model.ModeEnabled)
			harness.runtime.workers = append([]model.Worker(nil), test.workers...)
			test.fail(harness)

			failed, err := harness.controller.Step(t.Context())
			if !errors.Is(err, failure) {
				t.Fatalf("step error = %v, want the read failure", err)
			}
			assertBlockedWithRealReading(t, failed, test.code)
			if offered := offeredCapacities(harness); len(offered) != 1 || offered[0] != test.wantOffered {
				t.Errorf("offered capacities = %v, want [%d]", offered, test.wantOffered)
			}
			if starts := harness.runtime.startCount(); starts != test.wantStarts {
				t.Errorf("worker starts = %d, want %d", starts, test.wantStarts)
			}

			recovered, err := harness.controller.Step(t.Context())
			if err != nil {
				t.Fatal(err)
			}
			if recovered.NewWorkBlocked || recovered.Observed.Phase != model.PhaseReady || recovered.Observed.Pools[0].MaxCapacity != 3 {
				t.Errorf("step after the failure = blocked=%v phase=%s pools=%#v, want full capacity", recovered.NewWorkBlocked, recovered.Observed.Phase, recovered.Observed.Pools)
			}
		})
	}
}

func TestUnreadableHostStatusBlocksNewWorkAndKeepsTheReading(t *testing.T) {
	t.Parallel()
	failure := errors.New("unreadable for the test")
	tests := []struct {
		name string
		fail func(*harness)
		code string
	}{
		{
			name: "power under the always-on policy", code: "power-monitor-error",
			fail: func(h *harness) { h.controller.deps.Power = staticPower{err: failure} },
		},
		{
			name: "Docker Desktop status", code: "desktop-status-error",
			fail: func(h *harness) { h.desktop.statusErr = failure },
		},
		{
			name: "observed state", code: "observed-state-error",
			fail: func(h *harness) { h.controller.deps.State = &transientObservedStore{Store: h.store} },
		},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			t.Parallel()
			harness := newHarness(t, model.ModeEnabled)
			test.fail(harness)

			result, err := harness.controller.Step(t.Context())
			if err == nil {
				t.Fatal("the read failure was not reported")
			}
			assertBlockedWithRealReading(t, result, test.code)
			if offered := offeredCapacities(harness); len(offered) != 1 || offered[0] != 0 {
				t.Errorf("offered capacities = %v, want [0]", offered)
			}
			if starts := harness.runtime.startCount(); starts != 0 {
				t.Errorf("worker starts = %d, want none", starts)
			}
		})
	}
}

func TestUnreadableInventoryStillServesAssignedJobs(t *testing.T) {
	t.Parallel()
	busy := func(id string) model.Worker {
		return model.Worker{ID: id, Name: id, PoolID: "org", RunnerID: 41, State: model.WorkerBusy}
	}
	tests := []struct {
		name       string
		workers    []model.Worker
		wantStarts int
	}{
		{name: "uncovered jobs get workers", wantStarts: 2},
		{name: "covered jobs get no extra worker", workers: []model.Worker{busy("busy-1"), busy("busy-2")}},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			t.Parallel()
			harness := newHarness(t, model.ModeEnabled)
			harness.scaleSets.Stats["statistics:1"] = scaleset.Statistics{TotalAssignedJobs: 2}
			if _, err := harness.controller.Step(t.Context()); err != nil {
				t.Fatal(err)
			}
			harness.runtime.workers = test.workers
			before := harness.runtime.startCount()
			harness.runtime.listErr = errors.New("inventory unreadable for the test")
			harness.runtime.listErrAt = harness.runtime.listCount() + 1

			result, err := harness.controller.Step(t.Context())
			if err == nil {
				t.Fatal("the inventory failure was not reported")
			}
			if starts := harness.runtime.startCount() - before; starts != test.wantStarts {
				t.Errorf("worker starts = %d, want %d", starts, test.wantStarts)
			}
			if result.Observed.Pools[0].MaxCapacity != 0 {
				t.Errorf("capacity = %d, want no new work", result.Observed.Pools[0].MaxCapacity)
			}
		})
	}
}

func TestPersistentReadFailureWithAssignedJobsCompletesTheStep(t *testing.T) {
	t.Parallel()
	failure := errors.New("unreadable for the test")
	tests := []struct {
		name       string
		fail       func(*harness)
		workers    []model.Worker
		code       string
		wantStarts int
	}{
		{
			name: "worker inventory", code: "worker-inventory-error",
			fail: func(h *harness) { h.runtime.listErr = failure },
		},
		{
			name: "resource monitor", code: "resource-monitor-error",
			fail: func(h *harness) { h.controller.deps.Resources = staticResources{err: failure} },
		},
		{
			name: "job index", code: "job-index-error", wantStarts: 1,
			workers: []model.Worker{{ID: "idle", Name: "runner", PoolID: "org", RunnerID: 41, State: model.WorkerIdle}},
			fail:    func(h *harness) { h.jobs.err = failure },
		},
		{
			name: "power under the always-on policy", code: "power-monitor-error", wantStarts: 2,
			fail: func(h *harness) { h.controller.deps.Power = staticPower{err: failure} },
		},
		{
			name: "power under the AC-only policy", code: "power-monitor-error", wantStarts: 2,
			fail: func(h *harness) {
				h.controller.config.Power.Policy = config.PowerACOnly
				h.controller.deps.Power = staticPower{err: failure}
			},
		},
		{
			name: "observed state", code: "observed-state-error", wantStarts: 2,
			fail: func(h *harness) { h.controller.deps.State = &transientObservedStore{Store: h.store} },
		},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			t.Parallel()
			harness := newHarness(t, model.ModeEnabled)
			harness.scaleSets.Stats["statistics:1"] = scaleset.Statistics{TotalAssignedJobs: 2}
			if _, err := harness.controller.Step(t.Context()); err != nil {
				t.Fatal(err)
			}
			harness.runtime.workers = test.workers
			before := harness.runtime.startCount()
			test.fail(harness)
			ctx, cancel := context.WithTimeout(t.Context(), 2*time.Second)
			defer cancel()

			result, err := harness.controller.Step(ctx)
			if err == nil || ctx.Err() != nil {
				t.Fatalf("step error = %v, want one completed step that reports the failure", err)
			}
			if !result.NewWorkBlocked || result.Observed.Phase != model.PhaseDegraded || result.Observed.Pools[0].MaxCapacity != 0 {
				t.Errorf("blocked=%v phase=%s pools=%#v, want degraded with no new work", result.NewWorkBlocked, result.Observed.Phase, result.Observed.Pools)
			}
			assertProblemCode(t, result.Observed.Problems, test.code)
			if starts := harness.runtime.startCount() - before; starts != test.wantStarts {
				t.Errorf("worker starts = %d, want %d", starts, test.wantStarts)
			}
		})
	}
}

func TestUnreadableInventoryAfterThePollStartsNoWarmWorker(t *testing.T) {
	t.Parallel()
	harness := newHarness(t, model.ModeEnabled)
	harness.runtime.startErr = &WorkerStartError{Err: errors.New("create failed for the test")}
	harness.runtime.listErr = errors.New("inventory unreadable for the test")
	harness.runtime.listErrAt = 4

	result, _ := harness.controller.Step(t.Context())
	assertBlockedWithRealReading(t, result, "worker-refresh-error")
	if starts := harness.runtime.startCount(); starts != 1 {
		t.Errorf("worker starts = %d, want only the one attempted before the poll", starts)
	}
	if len(result.Plan.Start) != 0 {
		t.Errorf("planned starts = %#v, want none while the inventory is unreadable", result.Plan.Start)
	}
}

func TestResourceMonitorErrorIsReportedAsInvalidObservation(t *testing.T) {
	t.Parallel()
	harness := newHarness(t, model.ModeEnabled)
	harness.controller.deps.Resources = staticResources{snapshot: healthyReading, err: errors.New("monitor unavailable for the test")}

	result, err := harness.controller.Step(t.Context())
	if err == nil {
		t.Fatal("the monitor failure was not reported")
	}
	if !result.NewWorkBlocked || result.Observed.ResourceGate.Reason != model.ResourceGateReasonInvalidObservation || result.Observed.Resources != (model.ResourceSnapshot{}) {
		t.Fatalf("blocked=%v gate=%#v resources=%#v, want an invalid observation with no reading", result.NewWorkBlocked, result.Observed.ResourceGate, result.Observed.Resources)
	}
	assertProblemCode(t, result.Observed.Problems, "resource-monitor-error")
}

type flakyObservedStore struct {
	statepkg.Store
	mu   sync.Mutex
	fail bool
}

func (s *flakyObservedStore) setFail(fail bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.fail = fail
}

func (s *flakyObservedStore) LoadObserved(ctx context.Context) (model.ObservedState, error) {
	s.mu.Lock()
	fail := s.fail
	s.mu.Unlock()
	if fail {
		return model.ObservedState{}, errors.New("sharing violation")
	}
	return s.Store.LoadObserved(ctx)
}

func TestUnreadableObservedStateKeepsGateHistory(t *testing.T) {
	t.Parallel()
	harness := newHarness(t, model.ModeEnabled)
	harness.controller.config.Power.Policy = config.PowerACOnly
	healthySince := harness.now.Add(-time.Second)
	acSince := harness.now.Add(-time.Hour)
	if err := harness.store.SaveObserved(t.Context(), model.ObservedState{
		SchemaVersion: 1, Phase: model.PhaseResourceConstrained, HeartbeatAt: harness.now,
		ResourceGate: model.ResourceGateState{Blocked: true, Reason: model.ResourceGateReasonCPU, HealthySince: &healthySince},
		PowerGate:    model.PowerGateState{ACSince: &acSince},
	}); err != nil {
		t.Fatal(err)
	}
	store := &flakyObservedStore{Store: harness.store}
	harness.controller.deps.State = store

	for _, unreadable := range []bool{false, true, false} {
		store.setFail(unreadable)
		result, err := harness.controller.Step(t.Context())
		if (err != nil) != unreadable {
			t.Fatalf("unreadable=%v: step error = %v", unreadable, err)
		}
		gate := result.Observed.ResourceGate
		if !gate.Blocked || gate.Reason != model.ResourceGateReasonCPU || gate.HealthySince == nil || !gate.HealthySince.Equal(healthySince) {
			t.Fatalf("unreadable=%v: CPU closure = %#v, want its original recovery start", unreadable, gate)
		}
		if since := result.Observed.PowerGate.ACSince; since == nil || !since.Equal(acSince) {
			t.Fatalf("unreadable=%v: AC power since %v, want %s", unreadable, since, acSince)
		}
	}
}

func TestFirstObservedStateReadFailureKeepsTheSavedGates(t *testing.T) {
	t.Parallel()
	for _, unreadableSteps := range []int{1, 3} {
		t.Run(fmt.Sprintf("%d unreadable", unreadableSteps), func(t *testing.T) {
			t.Parallel()
			harness := newHarness(t, model.ModeEnabled)
			harness.controller.config.Power.Policy = config.PowerACOnly
			betweenResumeAndBlock := healthyReading
			betweenResumeAndBlock.CPUUtilizationPercent = 74
			harness.controller.deps.Resources = staticResources{snapshot: betweenResumeAndBlock}
			acSince := harness.now.Add(-time.Hour)
			closure := model.ResourceGateState{Blocked: true, Reason: model.ResourceGateReasonCPU}
			if err := harness.store.SaveObserved(t.Context(), model.ObservedState{
				SchemaVersion: 1, Phase: model.PhaseResourceConstrained, HeartbeatAt: harness.now,
				ResourceGate: closure, PowerGate: model.PowerGateState{ACSince: &acSince},
			}); err != nil {
				t.Fatal(err)
			}
			store := &flakyObservedStore{Store: harness.store, fail: true}
			harness.controller.deps.State = store

			for range unreadableSteps {
				result, err := harness.controller.Step(t.Context())
				if err == nil {
					t.Fatal("the read failure was not reported")
				}
				assertProblemCode(t, result.Observed.Problems, "observed-state-error")
				if harness.controller.heartbeat.Load() < harness.now.UnixNano() {
					t.Error("a completed step did not count as a heartbeat")
				}
				saved, err := harness.store.LoadObserved(t.Context())
				if err != nil {
					t.Fatal(err)
				}
				if since := saved.PowerGate.ACSince; saved.ResourceGate != closure || since == nil || !since.Equal(acSince) {
					t.Fatalf("saved gates = %#v %#v, want them untouched while unread", saved.ResourceGate, saved.PowerGate)
				}
			}
			store.setFail(false)
			for range 2 {
				result, err := harness.controller.Step(t.Context())
				if err != nil {
					t.Fatal(err)
				}
				if result.Observed.Phase != model.PhaseResourceConstrained || result.Observed.ResourceGate != closure {
					t.Fatalf("phase=%s gate=%#v, want the CPU closure still in force", result.Observed.Phase, result.Observed.ResourceGate)
				}
				if saved, err := harness.store.LoadObserved(t.Context()); err != nil || !saved.HeartbeatAt.Equal(result.Observed.HeartbeatAt) {
					t.Fatalf("saved heartbeat = %s err=%v, want saving resumed at %s", saved.HeartbeatAt, err, result.Observed.HeartbeatAt)
				}
			}
			if offered, starts := offeredCapacities(harness), harness.runtime.startCount(); slices.Max(offered) != 0 || starts != 0 {
				t.Fatalf("offered capacities = %v starts = %d, want no new work", offered, starts)
			}
		})
	}
}

func TestPowerReadFailureKeepsTheStableACWindow(t *testing.T) {
	t.Parallel()
	harness := newHarness(t, model.ModeEnabled)
	harness.controller.config.Power.Policy = config.PowerACOnly
	acSince := harness.now.Add(-time.Hour)
	if err := harness.store.SaveObserved(t.Context(), model.ObservedState{
		SchemaVersion: 1, Phase: model.PhaseReady, HeartbeatAt: harness.now, PowerGate: model.PowerGateState{ACSince: &acSince},
	}); err != nil {
		t.Fatal(err)
	}
	connected := model.PowerSnapshot{ACConnected: true, ObservedAt: harness.now}
	steps := []struct {
		power     staticPower
		offered   int
		phase     model.Phase
		suspended bool
	}{
		{power: staticPower{snapshot: connected}, offered: 3, phase: model.PhaseReady},
		{power: staticPower{err: errors.New("power status unreadable for the test")}, offered: 0, phase: model.PhaseDegraded},
		{power: staticPower{snapshot: connected}, offered: 3, phase: model.PhaseReady},
		{power: staticPower{}, offered: 0, phase: model.PhasePowerSuspended, suspended: true},
	}
	for index, step := range steps {
		harness.controller.deps.Power = step.power
		result, err := harness.controller.Step(t.Context())
		if (err != nil) != (step.power.err != nil) {
			t.Fatalf("step %d: error = %v", index, err)
		}
		if result.Observed.Phase != step.phase || (result.Plan.Phase == model.PhasePowerSuspended) != step.suspended {
			t.Errorf("step %d: phase=%s plan=%s, want %s", index, result.Observed.Phase, result.Plan.Phase, step.phase)
		}
		if since := result.Observed.PowerGate.ACSince; !step.suspended && (since == nil || !since.Equal(acSince)) {
			t.Errorf("step %d: AC power since %v, want %s", index, since, acSince)
		}
		if offered := offeredCapacities(harness); len(offered) != index+1 || offered[index] != step.offered {
			t.Fatalf("step %d: offered capacities = %v, want %d", index, offered, step.offered)
		}
	}
}
