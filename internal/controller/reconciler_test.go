package controller

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/melodic-software/ci-runner/internal/config"
	"github.com/melodic-software/ci-runner/internal/control"
	"github.com/melodic-software/ci-runner/internal/jobindex"
	"github.com/melodic-software/ci-runner/internal/model"
	"github.com/melodic-software/ci-runner/internal/scaleset"
	statepkg "github.com/melodic-software/ci-runner/internal/state"
)

func TestReconcilerCreatesOneWarmWorkerAndAdvertisesFullServiceCapacity(t *testing.T) {
	t.Parallel()
	harness := newHarness(t, model.ModeEnabled)
	result, err := harness.controller.Step(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if got := harness.runtime.startCount(); got != 1 {
		t.Fatalf("start count = %d, want 1", got)
	}
	if result.Observed.Phase != model.PhaseReady {
		t.Fatalf("phase = %s; problems=%#v", result.Observed.Phase, result.Observed.Problems)
	}
	if len(result.Observed.Pools) != 1 || result.Observed.Pools[0].MaxCapacity != 3 || result.Observed.Pools[0].DesiredWorkers != 1 {
		t.Fatalf("pool = %#v", result.Observed.Pools)
	}
	if len(result.Observed.Workers) != 1 || result.Observed.Workers[0].State != model.WorkerIdle {
		t.Fatalf("workers = %#v", result.Observed.Workers)
	}
	for _, call := range harness.scaleSets.SnapshotCalls() {
		if call.Operation == "statistics" && call.MaxCapacity != 3 {
			t.Fatalf("first listener poll maxCapacity = %d, want service capacity 3", call.MaxCapacity)
		}
	}
}

func TestReconcilerAppliesInteractiveCapWhilePresent(t *testing.T) {
	t.Parallel()
	harness := newHarness(t, model.ModeEnabled)
	harness.controller.config.Resources.InteractiveMaximumConcurrentWorkers = 1
	harness.controller.config.Resources.InteractiveIdleThreshold = config.Duration{Duration: 5 * time.Minute}
	harness.controller.deps.Presence = newPresence(time.Minute)
	result, err := harness.controller.Step(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	presence := result.Observed.Presence
	if !presence.InteractiveCapActive || presence.InputIdleSeconds == nil || *presence.InputIdleSeconds != 60 {
		t.Fatalf("presence = %+v, want interactive cap active at 60s idle", presence)
	}
	for _, call := range harness.scaleSets.SnapshotCalls() {
		if call.Operation == "statistics" && call.MaxCapacity != 1 {
			t.Fatalf("listener poll maxCapacity = %d, want interactive cap 1", call.MaxCapacity)
		}
	}
}

func TestReconcilerLogsInteractiveCapTransitions(t *testing.T) {
	t.Parallel()
	harness := newHarness(t, model.ModeEnabled)
	harness.controller.config.Resources.InteractiveMaximumConcurrentWorkers = 1
	harness.controller.config.Resources.InteractiveIdleThreshold = config.Duration{Duration: 5 * time.Minute}
	presence := newPresence(time.Minute)
	harness.controller.deps.Presence = presence
	logs := &testLogSink{}
	harness.controller.deps.Logs = logs
	countTransitions := func() (activated, deactivated int) {
		logs.mu.Lock()
		defer logs.mu.Unlock()
		for _, event := range logs.events {
			switch event.Code {
			case "interactive-cap-activated":
				activated++
			case "interactive-cap-deactivated":
				deactivated++
			}
		}
		return activated, deactivated
	}
	step := func() {
		t.Helper()
		if _, err := harness.controller.Step(context.Background()); err != nil {
			t.Fatal(err)
		}
	}

	step()
	step()
	if activated, deactivated := countTransitions(); activated != 1 || deactivated != 0 {
		t.Fatalf("after two present steps: activated=%d deactivated=%d, want 1/0", activated, deactivated)
	}
	if event, _ := logs.find("interactive-cap-activated"); event.At.IsZero() || !strings.Contains(event.Message, "60s") {
		t.Fatalf("activation event = %+v, want timestamped message with idle 60s", event)
	}
	presence.idle.Store(int64(10 * time.Minute))
	step()
	step()
	if activated, deactivated := countTransitions(); activated != 1 || deactivated != 1 {
		t.Fatalf("after two idle steps: activated=%d deactivated=%d, want 1/1", activated, deactivated)
	}
}

func gateEvents(logs *testLogSink) (blocked, cleared []LogEvent) {
	logs.mu.Lock()
	defer logs.mu.Unlock()
	for _, event := range logs.events {
		switch event.Code {
		case "resource-gate-blocked":
			blocked = append(blocked, event)
		case "resource-gate-cleared":
			cleared = append(cleared, event)
		}
	}
	return blocked, cleared
}

func TestCPUBlockedPoolWaitsForBusyWorkerBeforeServingExtraAssignment(t *testing.T) {
	t.Parallel()
	h := newHarness(t, model.ModeEnabled)
	h.controller.config.GitHub.Targets[0].MaxCapacity = 1
	h.controller.config.Resources.CPUObservationWindow.Duration = 0
	h.scaleSets.Stats["statistics:1"] = scaleset.Statistics{TotalAssignedJobs: 1}
	first, err := h.controller.Step(t.Context())
	if err != nil || len(first.Observed.Workers) != 1 || first.Observed.Pools[0].MaxCapacity != 1 {
		t.Fatalf("initial service: %v pools=%v", err, first.Observed.Pools)
	}

	h.runtime.workers[0].State = model.WorkerBusy
	h.controller.deps.Resources = staticResources{snapshot: model.ResourceSnapshot{
		TotalMemoryBytes: 64 << 30, AvailableMemoryBytes: 64 << 30, CPUUtilizationPercent: 90,
	}}
	h.scaleSets.Stats["statistics:1"] = scaleset.Statistics{TotalAssignedJobs: 2}
	blocked, err := h.controller.Step(t.Context())
	if err != nil || blocked.Observed.Phase != model.PhaseResourceConstrained {
		t.Fatalf("CPU gate: %v phase=%s", err, blocked.Observed.Phase)
	}
	pool := blocked.Observed.Pools[0]
	if !pool.CapacityAcknowledged || pool.MaxCapacity != 0 || pool.TotalAssignedJobs != 2 ||
		h.runtime.startCount() != 1 || len(blocked.Observed.Workers) != 1 || blocked.Observed.Workers[0].State != model.WorkerBusy ||
		!hasProblem(blocked.Observed.Problems, "assigned-job-capacity-unavailable", "org") {
		t.Fatalf("starts=%d pool=%+v problems=%v", h.runtime.startCount(), pool, blocked.Observed.Problems)
	}

	h.runtime.workers = nil
	h.scaleSets.Stats["statistics:1"] = scaleset.Statistics{TotalAssignedJobs: 1}
	next, err := h.controller.Step(t.Context())
	if err != nil || h.runtime.startCount() != 2 || len(next.Observed.Workers) != 1 || next.Observed.Pools[0].MaxCapacity != 0 {
		t.Fatalf("after vacancy: %v starts=%d pools=%v", err, h.runtime.startCount(), next.Observed.Pools)
	}
}

func TestReconcilerLogsResourceGateTransitionsOnce(t *testing.T) {
	t.Parallel()
	harness := newHarness(t, model.ModeEnabled)
	harness.controller.config.Resources.CPUObservationWindow.Duration = 0
	harness.controller.config.Resources.CPUHysteresisWindow.Duration = 0
	resources := &mutableResources{snapshot: model.ResourceSnapshot{TotalMemoryBytes: 64 << 30, AvailableMemoryBytes: 32 << 30, CPUUtilizationPercent: 90}}
	harness.controller.deps.Resources = resources
	logs := &testLogSink{}
	harness.controller.deps.Logs = logs
	step := func() {
		t.Helper()
		if _, err := harness.controller.Step(context.Background()); err != nil {
			t.Fatal(err)
		}
	}

	step()
	step()
	blocked, cleared := gateEvents(logs)
	if len(blocked) != 1 || len(cleared) != 0 {
		t.Fatalf("after two high-CPU steps: blocked=%d cleared=%d, want 1/0", len(blocked), len(cleared))
	}
	fields := blocked[0].ResourceGate
	if blocked[0].At.IsZero() || fields == nil || fields.Reason != "cpu" || fields.CPUPercent == nil || *fields.CPUPercent != 90 ||
		fields.CPUBlockPercent != 75 || fields.HighCPUSince == nil || fields.AvailableMemoryPercent == nil || *fields.AvailableMemoryPercent != 50 {
		t.Fatalf("blocked event = %+v fields=%+v", blocked[0], fields)
	}

	resources.set(model.ResourceSnapshot{TotalMemoryBytes: 64 << 30, AvailableMemoryBytes: 32 << 30, CPUUtilizationPercent: 10})
	step()
	step()
	blocked, cleared = gateEvents(logs)
	if len(blocked) != 1 || len(cleared) != 1 {
		t.Fatalf("after two low-CPU steps: blocked=%d cleared=%d, want 1/1", len(blocked), len(cleared))
	}
	if fields := cleared[0].ResourceGate; fields == nil || fields.Reason != "" || fields.CPUPercent == nil || *fields.CPUPercent != 10 || fields.CPUResumePercent != 60 {
		t.Fatalf("cleared fields = %+v", fields)
	}

	resources.set(model.ResourceSnapshot{TotalMemoryBytes: 64 << 30, AvailableMemoryBytes: 32 << 30, CPUUtilizationPercent: 90})
	step()
	resources.set(model.ResourceSnapshot{TotalMemoryBytes: 64 << 30, AvailableMemoryBytes: 32 << 30, CPUUtilizationPercent: math.NaN()})
	step()
	step()
	blocked, _ = gateEvents(logs)
	if len(blocked) != 3 || blocked[2].ResourceGate.Reason != "invalid-observation" || blocked[2].ResourceGate.CPUPercent != nil {
		t.Fatalf("blocked events after a reason change = %d, last=%+v; want cpu then invalid-observation with no CPU sample", len(blocked), blocked[len(blocked)-1].ResourceGate)
	}
	if _, err := json.Marshal(blocked[2].ResourceGate); err != nil {
		t.Fatalf("NaN observation fields do not encode: %v", err)
	}
}

func TestReconcilerSeedsResourceGateLogFromCheckpoint(t *testing.T) {
	t.Parallel()
	harness := newHarness(t, model.ModeEnabled)
	harness.controller.config.Resources.CPUHysteresisWindow.Duration = 0
	if err := harness.store.SaveObserved(context.Background(), model.ObservedState{
		SchemaVersion: 1, Phase: model.PhaseResourceConstrained, HeartbeatAt: harness.now,
		ResourceGate: model.ResourceGateState{Blocked: true, Reason: model.ResourceGateReasonCPU},
	}); err != nil {
		t.Fatal(err)
	}
	resources := &mutableResources{snapshot: model.ResourceSnapshot{TotalMemoryBytes: 64 << 30, AvailableMemoryBytes: 32 << 30, CPUUtilizationPercent: 90}}
	harness.controller.deps.Resources = resources
	logs := &testLogSink{}
	harness.controller.deps.Logs = logs
	if _, err := harness.controller.Step(context.Background()); err != nil {
		t.Fatal(err)
	}
	if blocked, cleared := gateEvents(logs); len(blocked) != 0 || len(cleared) != 0 {
		t.Fatalf("gate already blocked at restart logged blocked=%d cleared=%d, want 0/0", len(blocked), len(cleared))
	}
	resources.set(model.ResourceSnapshot{TotalMemoryBytes: 64 << 30, AvailableMemoryBytes: 32 << 30, CPUUtilizationPercent: 10})
	if _, err := harness.controller.Step(context.Background()); err != nil {
		t.Fatal(err)
	}
	if blocked, cleared := gateEvents(logs); len(blocked) != 0 || len(cleared) != 1 {
		t.Fatalf("after recovery: blocked=%d cleared=%d, want 0/1", len(blocked), len(cleared))
	}
}

type presence struct{ idle atomic.Int64 }

func newPresence(idle time.Duration) *presence {
	p := &presence{}
	p.idle.Store(int64(idle))
	return p
}

func (p *presence) InputIdle() (time.Duration, error) { return time.Duration(p.idle.Load()), nil }

func TestReconcilerPublishesPreviousTickCost(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		harness := newHarness(t, model.ModeEnabled)
		harness.controller.deps.Resources = slowResources{ResourceMonitor: harness.controller.deps.Resources, delay: time.Second}
		first, err := harness.controller.Step(context.Background())
		if err != nil {
			t.Fatal(err)
		}
		if first.Observed.Controller.LastTickDurationSeconds != 0 {
			t.Fatalf("first tick duration = %v, want 0 before any tick completed", first.Observed.Controller.LastTickDurationSeconds)
		}
		if _, err := harness.controller.Step(context.Background()); err != nil {
			t.Fatal(err)
		}
		stored, err := harness.store.LoadObserved(context.Background())
		if err != nil {
			t.Fatal(err)
		}
		if stored.Controller.LastTickDurationSeconds < 1 {
			t.Fatalf("persisted previous tick = %vs, want at least the 1s the first tick spent sampling resources", stored.Controller.LastTickDurationSeconds)
		}
		if stored.Controller.ProcessCPUSeconds < first.Observed.Controller.ProcessCPUSeconds {
			t.Fatalf("process CPU went from %v to %v, want non-decreasing", first.Observed.Controller.ProcessCPUSeconds, stored.Controller.ProcessCPUSeconds)
		}
	})
}

func TestReconcilerReportsPriorCheckpointAgeForFreshnessTelemetry(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		harness := newHarness(t, model.ModeEnabled)
		if _, err := harness.controller.Step(context.Background()); err != nil {
			t.Fatal(err)
		}
		time.Sleep(11 * time.Second)
		result, err := harness.controller.Step(context.Background())
		if err != nil {
			t.Fatal(err)
		}
		if result.CheckpointAge != 11*time.Second || !result.CheckpointAgeValid {
			t.Fatalf("checkpoint age = %s, want 11s", result.CheckpointAge)
		}
		if snapshot := telemetrySnapshot(result); snapshot.CheckpointAge != 11*time.Second || !snapshot.CheckpointAgeValid || !snapshot.Valid {
			t.Fatalf("telemetry snapshot = %#v", snapshot)
		}
	})
}

func TestTelemetrySnapshotPreservesPowerGateWhenOperationFailureDegradesObservedPhase(t *testing.T) {
	t.Parallel()
	result := ReconcileResult{
		Observed: model.ObservedState{SchemaVersion: 1, Phase: model.PhaseDegraded},
		Plan:     Plan{Phase: model.PhasePowerSuspended},
	}
	snapshot := telemetrySnapshot(result)
	if !snapshot.PowerGateBlocked {
		t.Fatalf("power gate blocked = false for degraded observed phase with power-suspended plan: %#v", snapshot)
	}
}

func TestReconcilerOmitsCheckpointAgeWithoutValidPriorCheckpoint(t *testing.T) {
	t.Parallel()
	for _, test := range []struct {
		name      string
		configure func(*testing.T, *harness)
	}{
		{name: "missing"},
		{name: "future", configure: func(t *testing.T, h *harness) {
			future := h.now.Add(time.Minute)
			if err := h.store.SaveObserved(context.Background(), model.ObservedState{SchemaVersion: 1, HeartbeatAt: future}); err != nil {
				t.Fatal(err)
			}
		}},
	} {
		t.Run(test.name, func(t *testing.T) {
			t.Parallel()
			harness := newHarness(t, model.ModeEnabled)
			if test.configure != nil {
				test.configure(t, harness)
			}
			result, err := harness.controller.Step(context.Background())
			if err != nil {
				t.Fatal(err)
			}
			if result.CheckpointAgeValid || telemetrySnapshot(result).CheckpointAgeValid {
				t.Fatalf("invalid prior checkpoint reported as fresh: %#v", result)
			}
		})
	}
}

func TestReconcilerStartsWorkerWithTargetEffectiveLimits(t *testing.T) {
	t.Parallel()
	harness := newHarness(t, model.ModeEnabled)
	cpus := 4.0
	memory := config.ByteSize(24 << 30)
	memorySwap := config.ByteSize(24 << 30)
	pids := int64(8192)
	harness.controller.config.GitHub.Targets[0].Resources.Worker = &config.WorkerOverrides{
		CPUs: &cpus, Memory: &memory, MemorySwap: &memorySwap, PIDs: &pids,
	}

	if _, err := harness.controller.Step(context.Background()); err != nil {
		t.Fatal(err)
	}
	requests := harness.runtime.startRequests()
	if len(requests) != 1 {
		t.Fatalf("start requests = %#v", requests)
	}
	want := config.Worker{CPUs: cpus, Memory: memory, MemorySwap: memorySwap, PIDs: pids}
	if requests[0].Limits != want {
		t.Fatalf("worker limits = %#v, want %#v", requests[0].Limits, want)
	}
	if requests[0].SeccompProfile != "" {
		t.Fatalf("seccomp profile = %q, want empty when the target sets none", requests[0].SeccompProfile)
	}
}

func TestReconcilerStartsWorkerWithTargetSeccompProfile(t *testing.T) {
	t.Parallel()
	harness := newHarness(t, model.ModeEnabled)
	harness.controller.config.GitHub.Targets[0].SeccompProfile = "userns"

	if _, err := harness.controller.Step(context.Background()); err != nil {
		t.Fatal(err)
	}
	requests := harness.runtime.startRequests()
	if len(requests) != 1 || requests[0].SeccompProfile != "userns" {
		t.Fatalf("start requests = %#v, want one with seccomp profile userns", requests)
	}
}

func TestEnabledStartsDesktopBeforeWorkerInventory(t *testing.T) {
	t.Parallel()
	trace := &callTrace{}
	harness := newHarness(t, model.ModeEnabled)
	harness.desktop.status = model.DesktopStatus{}
	harness.desktop.trace = trace
	harness.runtime.trace = trace

	result, err := harness.controller.Step(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if got := harness.desktop.startCount(); got != 1 {
		t.Fatalf("Desktop starts = %d, want 1", got)
	}
	if got := harness.runtime.startCount(); got != 1 {
		t.Fatalf("worker starts = %d, want 1", got)
	}
	entries := trace.snapshot()
	desktopStart, firstInventory := indexOf(entries, "desktop:start"), indexOf(entries, "workers:list")
	if desktopStart < 0 || firstInventory < 0 || desktopStart > firstInventory {
		t.Fatalf("operation order = %v; Desktop must start before Docker inventory", entries)
	}
	if result.Observed.Phase != model.PhaseReady {
		t.Fatalf("phase = %s; problems=%#v", result.Observed.Phase, result.Observed.Problems)
	}
}

func TestDesktopBootstrapPrecedesResourceAdmissionFailure(t *testing.T) {
	t.Parallel()
	harness := newHarness(t, model.ModeEnabled)
	harness.desktop.status = model.DesktopStatus{}
	resourceErr := errors.New("resource monitor unavailable")
	harness.controller.deps.Resources = staticResources{err: resourceErr}

	result, err := harness.controller.Step(context.Background())
	if !errors.Is(err, resourceErr) {
		t.Fatalf("error = %v, want resource failure", err)
	}
	if got := harness.desktop.startCount(); got != 1 {
		t.Fatalf("Desktop starts = %d, want bootstrap despite resource failure", got)
	}
	if got := harness.runtime.startCount(); got != 0 {
		t.Fatalf("worker starts = %d, want resource admission to fail closed", got)
	}
	if result.Observed.Phase != model.PhaseDegraded || result.Observed.Pools[0].MaxCapacity != 0 {
		t.Fatalf("observed = %#v", result.Observed)
	}
	assertProblemCode(t, result.Observed.Problems, "resource-monitor-error")
}

func TestPersistentPowerMonitorFailureCompletesOneFailClosedStep(t *testing.T) {
	t.Parallel()
	harness := newHarness(t, model.ModeEnabled)
	harness.controller.config.Power.Policy = config.PowerACOnly
	power := &countingPower{err: errors.New("power API unavailable")}
	harness.controller.deps.Power = power
	delayed := &delayedScaleSet{Client: harness.scaleSets, delay: 15 * time.Millisecond}
	harness.controller.deps.ScaleSets = delayed
	if err := harness.controller.setWatchIntervalForTest(time.Millisecond); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), time.Second)
	defer cancel()
	result, err := harness.controller.Step(ctx)
	if err == nil || !strings.Contains(err.Error(), "power API unavailable") {
		t.Fatalf("step error = %v", err)
	}
	if calls := power.callCount(); calls != 1 {
		t.Fatalf("persistent power error caused %d observations in one Step", calls)
	}
	if delayed.callCount() != 1 || result.Observed.Pools[0].MaxCapacity != 0 {
		t.Fatalf("statistics calls=%d observed=%#v", delayed.callCount(), result.Observed)
	}
}

func TestAmbiguousWorkerInventoryFailureFailsClosedWithoutDesktopRestart(t *testing.T) {
	t.Parallel()
	harness := newHarness(t, model.ModeEnabled)
	inventoryErr := errors.New("ambiguous Docker inventory failure")
	harness.runtime.listErr = inventoryErr

	result, err := harness.controller.Step(context.Background())
	if !errors.Is(err, inventoryErr) {
		t.Fatalf("error = %v, want inventory failure", err)
	}
	if got := harness.desktop.startCount(); got != 0 {
		t.Fatalf("Desktop starts = %d, want no restart inferred from inventory failure", got)
	}
	if got := harness.runtime.startCount(); got != 0 {
		t.Fatalf("worker starts = %d, want fail-closed inventory", got)
	}
	if result.Observed.Phase != model.PhaseDegraded || result.Observed.Pools[0].MaxCapacity != 0 {
		t.Fatalf("observed = %#v", result.Observed)
	}
	assertProblemCode(t, result.Observed.Problems, "worker-inventory-error")
}

func TestCanceledStartupInventoryPersistsDegradedAndBlocksNewWork(t *testing.T) {
	t.Parallel()
	harness := newHarness(t, model.ModeEnabled)
	priorHeartbeat := time.Date(2026, 8, 16, 18, 44, 0, 0, time.UTC)
	if err := harness.store.SaveObserved(context.Background(), model.ObservedState{
		SchemaVersion: 1, Phase: model.PhaseDisabled, HeartbeatAt: priorHeartbeat, Version: "previous-process",
	}); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	harness.runtime.listAfter = cancel
	harness.runtime.listErr = context.Canceled

	result, err := harness.controller.Step(ctx)
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("step error = %v, want context.Canceled", err)
	}
	if !result.NewWorkBlocked {
		t.Fatal("canceled startup inventory must set NewWorkBlocked so the failure streak can restart the process")
	}
	if result.Observed.Phase != model.PhaseDegraded {
		t.Fatalf("result phase = %q, want %q", result.Observed.Phase, model.PhaseDegraded)
	}
	assertProblemCode(t, result.Observed.Problems, "worker-inventory-error")

	stored, loadErr := harness.store.LoadObserved(context.Background())
	if loadErr != nil {
		t.Fatalf("load persisted observed state: %v", loadErr)
	}
	if stored.Phase != model.PhaseDegraded {
		t.Fatalf("persisted phase = %q, want %q (previous process left phase=disabled)", stored.Phase, model.PhaseDegraded)
	}
	if !stored.HeartbeatAt.After(priorHeartbeat) {
		t.Fatalf("persisted heartbeat %s did not advance past the previous process heartbeat %s", stored.HeartbeatAt, priorHeartbeat)
	}
	assertProblemCode(t, stored.Problems, "worker-inventory-error")
}

func TestCanceledReadyPollPersistsDegradedCheckpoint(t *testing.T) {
	t.Parallel()
	harness := newHarness(t, model.ModeEnabled)
	now := harness.now
	if err := harness.store.SaveObserved(context.Background(), model.ObservedState{
		SchemaVersion: 1, Phase: model.PhaseReady, HeartbeatAt: now, Version: "test-version",
		Pools: []model.PoolObservation{{
			ID: "org", ScaleSetID: 1, ListenerID: "listener-org", MaxCapacity: 3, CapacityAcknowledged: true,
		}},
	}); err != nil {
		t.Fatal(err)
	}
	blocking := newFirstBlockingScaleSet(harness.scaleSets)
	harness.controller.deps.ScaleSets = blocking
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	done := make(chan struct{})
	go func() {
		defer close(done)
		waitForSignal(t, blocking.entered, "ready listener poll did not begin")
		cancel()
	}()
	result, err := harness.controller.Step(ctx)
	<-done
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("step error = %v, want context.Canceled", err)
	}
	if result.Observed.Phase != model.PhaseDegraded {
		t.Fatalf("result phase = %q, want %q; problems=%#v", result.Observed.Phase, model.PhaseDegraded, result.Observed.Problems)
	}
	assertProblemCode(t, result.Observed.Problems, "reconcile-canceled")
	stored, loadErr := harness.store.LoadObserved(context.Background())
	if loadErr != nil {
		t.Fatalf("load persisted observed state: %v", loadErr)
	}
	if stored.Phase != model.PhaseDegraded {
		t.Fatalf("persisted phase = %q, want degraded so a wedged poll cannot look healthy", stored.Phase)
	}
	assertProblemCode(t, stored.Problems, "reconcile-canceled")
}

func TestStoppedDesktopIsHealthyWhenModeDoesNotRequireEngine(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name  string
		mode  model.Mode
		phase model.Phase
	}{
		{name: "disabled", mode: model.ModeDisabled, phase: model.PhaseDisabled},
		{name: "gaming", mode: model.ModeGaming, phase: model.PhaseGaming},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			harness := newHarness(t, test.mode)
			harness.desktop.status = model.DesktopStatus{}

			result, err := harness.controller.Step(context.Background())
			if err != nil {
				t.Fatal(err)
			}
			if result.Observed.Phase != test.phase {
				t.Fatalf("phase = %s, want %s; problems=%#v", result.Observed.Phase, test.phase, result.Observed.Problems)
			}
			if got := harness.desktop.startCount(); got != 0 {
				t.Fatalf("Desktop starts = %d, want 0", got)
			}
			if got := harness.runtime.listCount(); got != 0 {
				t.Fatalf("Docker inventory calls = %d, want 0 for confirmed stopped Desktop", got)
			}
		})
	}
}

func TestDesktopBootstrapRecoversAfterTransientStartFailure(t *testing.T) {
	t.Parallel()
	harness := newHarness(t, model.ModeEnabled)
	harness.desktop.status = model.DesktopStatus{}
	startErr := errors.New("transient Desktop startup failure")
	harness.desktop.setStartError(startErr)

	first, err := harness.controller.Step(context.Background())
	if !errors.Is(err, startErr) {
		t.Fatalf("first error = %v, want startup failure", err)
	}
	if first.Observed.Phase != model.PhaseDegraded || harness.runtime.startCount() != 0 {
		t.Fatalf("first observed = %#v; workers=%#v", first.Observed, harness.runtime.snapshot())
	}
	if first.Observed.ResourceGate.Blocked {
		t.Fatalf("transient desktop start failure blocked the resource gate: %#v", first.Observed.ResourceGate)
	}

	harness.desktop.setStartError(nil)
	second, err := harness.controller.Step(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if second.Observed.Phase != model.PhaseReady || harness.runtime.startCount() != 1 {
		t.Fatalf("second observed = %#v; workers=%#v", second.Observed, harness.runtime.snapshot())
	}
	if got := harness.desktop.startCount(); got != 4 {
		t.Fatalf("Desktop starts = %d, want two failed attempts and one recovery plus the pre-poll fallback", got)
	}
}

func TestStoppedDesktopPreservesResourceObservation(t *testing.T) {
	t.Parallel()
	harness := newHarness(t, model.ModeEnabled)
	harness.desktop.status = model.DesktopStatus{}
	harness.desktop.setStartError(errors.New("desktop unavailable"))

	result, err := harness.controller.Step(context.Background())
	if err == nil {
		t.Fatal("expected the failed desktop start to surface an error")
	}
	if result.Observed.ResourceGate.Blocked {
		t.Fatalf("stopped desktop blocked the resource gate: %#v", result.Observed.ResourceGate)
	}
	if result.Observed.Resources.TotalMemoryBytes == 0 {
		t.Fatalf("real host resource observation was zeroed while the desktop was stopped: %#v", result.Observed.Resources)
	}
}

func TestReconcilerAdvertisesZeroBeforeDrainRemoval(t *testing.T) {
	t.Parallel()
	trace := &callTrace{}
	harness := newHarness(t, model.ModeDisabled)
	harness.runtime.trace = trace
	harness.runtime.workers = []model.Worker{
		{ID: "busy", PoolID: "org", State: model.WorkerBusy, JobID: "job-1"},
		{ID: "idle", PoolID: "org", State: model.WorkerIdle},
	}
	harness.controller.deps.ScaleSets = &tracingScaleSet{Client: harness.scaleSets, trace: trace}
	first, err := harness.controller.Step(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if first.Observed.Phase != model.PhaseDraining || !harness.runtime.hasWorker("idle") {
		t.Fatalf("first quiescence observation = %#v workers=%#v", first.Observed, harness.runtime.snapshot())
	}
	result, err := harness.controller.Step(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if result.Observed.Phase != model.PhaseDraining {
		t.Fatalf("phase = %s", result.Observed.Phase)
	}
	entries := trace.snapshot()
	statisticsIndex, deregisterIndex, removeIndex := indexOf(entries, "statistics:0"), indexOf(entries, "deregister:org:1001"), indexOf(entries, "remove:idle")
	if statisticsIndex < 0 || deregisterIndex < 0 || removeIndex < 0 || statisticsIndex > deregisterIndex || deregisterIndex > removeIndex {
		t.Fatalf("operation order = %v", entries)
	}
	if harness.runtime.hasWorker("idle") || !harness.runtime.hasWorker("busy") {
		t.Fatalf("workers = %#v", harness.runtime.snapshot())
	}
}

func TestDrainNeverRetiresOnAssignmentAfterFirstZeroPoll(t *testing.T) {
	t.Parallel()
	harness := newHarness(t, model.ModeDisabled)
	harness.runtime.workers = []model.Worker{{ID: "idle", Name: "runner", PoolID: "org", RunnerID: 44, State: model.WorkerIdle}}
	first, err := harness.controller.Step(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if first.Observed.Pools[0].ZeroCapacityConfirmations != 1 {
		t.Fatalf("first observation = %#v", first.Observed.Pools[0])
	}
	harness.scaleSets.Stats["statistics:1"] = scaleset.Statistics{TotalAssignedJobs: 1}
	second, err := harness.controller.Step(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if !harness.runtime.hasWorker("idle") || second.Observed.Pools[0].ZeroCapacityConfirmations != 0 {
		t.Fatalf("assignment race retired worker: %#v", second.Observed)
	}
	for _, call := range harness.scaleSets.SnapshotCalls() {
		if call.Operation == "remove-runner" {
			t.Fatal("assignment race deregistered a potentially active runner")
		}
	}
}

func TestEnabledPoolShrinksThreeIdleWorkersToOneThroughTwoZeroPolls(t *testing.T) {
	t.Parallel()
	harness := newHarness(t, model.ModeEnabled)
	harness.runtime.workers = []model.Worker{
		{ID: "idle-1", Name: "runner-1", PoolID: "org", RunnerID: 41, State: model.WorkerIdle},
		{ID: "idle-2", Name: "runner-2", PoolID: "org", RunnerID: 42, State: model.WorkerIdle},
		{ID: "idle-3", Name: "runner-3", PoolID: "org", RunnerID: 43, State: model.WorkerIdle},
	}
	first, err := harness.controller.Step(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if first.Observed.Phase != model.PhaseDraining || first.Observed.Pools[0].MaxCapacity != 0 || first.Observed.Pools[0].ZeroCapacityConfirmations != 1 || len(harness.runtime.snapshot()) != 3 {
		t.Fatalf("first quiesce = %#v workers=%#v", first.Observed, harness.runtime.snapshot())
	}
	second, err := harness.controller.Step(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if len(harness.runtime.snapshot()) != 1 || second.Observed.Pools[0].MaxCapacity != 0 || second.Observed.Pools[0].ZeroCapacityConfirmations != 2 {
		t.Fatalf("second quiesce = %#v workers=%#v", second.Observed, harness.runtime.snapshot())
	}
	third, err := harness.controller.Step(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if third.Observed.Pools[0].MaxCapacity != 3 || third.Observed.Phase != model.PhaseReady {
		t.Fatalf("restored pool = %#v", third.Observed)
	}
	removed := 0
	for _, call := range harness.scaleSets.SnapshotCalls() {
		if call.Operation == "remove-runner" {
			removed++
		}
	}
	if removed != 2 {
		t.Fatalf("runner deregistrations = %d, want exactly two", removed)
	}
}

// TestWorkerRetirementCapsDeregistrationsPerStepAndDefersRemainder pins that retirement caps
// deregisterRunner calls at MaximumConcurrentWorkers per Step, deferring, never dropping, the rest.
func TestWorkerRetirementCapsDeregistrationsPerStepAndDefersRemainder(t *testing.T) {
	t.Parallel()
	harness := newHarness(t, model.ModeEnabled)
	harness.controller.config.Resources.MaximumConcurrentWorkers = 2
	harness.runtime.workers = []model.Worker{
		{ID: "idle-1", Name: "runner-1", PoolID: "org", RunnerID: 41, State: model.WorkerIdle},
		{ID: "idle-2", Name: "runner-2", PoolID: "org", RunnerID: 42, State: model.WorkerIdle},
		{ID: "idle-3", Name: "runner-3", PoolID: "org", RunnerID: 43, State: model.WorkerIdle},
		{ID: "idle-4", Name: "runner-4", PoolID: "org", RunnerID: 44, State: model.WorkerIdle},
		{ID: "idle-5", Name: "runner-5", PoolID: "org", RunnerID: 45, State: model.WorkerIdle},
	}
	logger := &testLogSink{}
	harness.controller.deps.Logs = logger

	countRemovals := func() int {
		removed := 0
		for _, call := range harness.scaleSets.SnapshotCalls() {
			if call.Operation == "remove-runner" {
				removed++
			}
		}
		return removed
	}
	countDeferrals := func() int {
		logger.mu.Lock()
		defer logger.mu.Unlock()
		deferred := 0
		for _, event := range logger.events {
			if event.Code == "worker-retirement-deferred-step-budget" {
				deferred++
			}
		}
		return deferred
	}

	first, err := harness.controller.Step(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if first.Observed.Pools[0].ZeroCapacityConfirmations != 1 || len(harness.runtime.snapshot()) != 5 {
		t.Fatalf("first quiesce poll = %#v workers=%#v", first.Observed.Pools[0], harness.runtime.snapshot())
	}

	second, err := harness.controller.Step(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if got := countRemovals(); got != 2 {
		t.Fatalf("deregistrations after capped step = %d, want exactly 2 (MaximumConcurrentWorkers)", got)
	}
	if got := len(harness.runtime.snapshot()); got != 3 {
		t.Fatalf("workers remaining after capped step = %d, want 3 (1 kept + 2 deferred)", got)
	}
	if got := countDeferrals(); got != 2 {
		t.Fatalf("worker-retirement-deferred-step-budget events = %d, want exactly 2", got)
	}
	if second.Observed.Phase != model.PhaseDraining {
		t.Fatalf("phase after capped step = %s, want still draining", second.Observed.Phase)
	}

	const maxAdditionalSteps = 6
	previousRemovals := countRemovals()
	converged := false
	for i := range maxAdditionalSteps {
		if _, err := harness.controller.Step(context.Background()); err != nil {
			t.Fatal(err)
		}
		removals := countRemovals()
		if delta := removals - previousRemovals; delta > 2 {
			t.Fatalf("additional step %d issued %d new deregistrations, want at most 2 (MaximumConcurrentWorkers)", i, delta)
		}
		previousRemovals = removals
		if len(harness.runtime.snapshot()) == 1 {
			converged = true
			break
		}
	}
	if !converged {
		t.Fatalf("workers did not converge to the single kept worker within %d additional steps; remaining=%#v", maxAdditionalSteps, harness.runtime.snapshot())
	}
	if got := countRemovals(); got != 4 {
		t.Fatalf("cumulative deregistrations after convergence = %d, want exactly 4 (all originally-excess workers eventually drained, none dropped)", got)
	}
}

// TestWorkerRetirementRotatesStartingWorkerToAvoidHeadOfLineBlocker pins that a persistently failing
// first plan.Remove worker cannot starve the rest: retirementCursor rotates the starting worker.
func TestWorkerRetirementRotatesStartingWorkerToAvoidHeadOfLineBlocker(t *testing.T) {
	t.Parallel()
	harness := newHarness(t, model.ModeEnabled)
	harness.controller.config.Resources.MaximumConcurrentWorkers = 1
	harness.runtime.workers = []model.Worker{
		{ID: "idle-1", Name: "runner-1", PoolID: "org", RunnerID: 41, State: model.WorkerIdle},
		{ID: "idle-2", Name: "runner-2", PoolID: "org", RunnerID: 42, State: model.WorkerIdle},
		{ID: "idle-3", Name: "runner-3", PoolID: "org", RunnerID: 43, State: model.WorkerIdle},
	}
	persistentErr := errors.New("persistent deregistration failure")
	harness.controller.deps.ScaleSets = &runnerRemovalFailureClient{Client: harness.scaleSets, failRunnerID: 41, err: persistentErr}

	if _, err := harness.controller.Step(context.Background()); err != nil {
		t.Fatal(err)
	}

	const maxSteps = 8
	idle2Removed := false
	for range maxSteps {
		if _, err := harness.controller.Step(context.Background()); err != nil && !errors.Is(err, persistentErr) {
			t.Fatal(err)
		}
		if !harness.runtime.hasWorker("idle-2") {
			idle2Removed = true
			break
		}
	}
	if !idle2Removed {
		t.Fatalf("idle-2 was never retired within %d steps; a persistently failing head-of-line worker starved every worker behind it in plan.Remove", maxSteps)
	}
	if !harness.runtime.hasWorker("idle-1") {
		t.Fatal("idle-1 was removed despite its deregisterRunner call always failing")
	}
	if !harness.runtime.hasWorker("idle-3") {
		t.Fatal("idle-3 (the single retained warm-idle worker) was unexpectedly removed")
	}
}

// TestReconcilerEffectiveMaximumConcurrentWorkersReflectsDesiredOverride pins the durable resolution:
// the static cap, the override when set (even larger), and the static cap on a read failure.
func TestReconcilerEffectiveMaximumConcurrentWorkersReflectsDesiredOverride(t *testing.T) {
	t.Parallel()
	harness := newHarness(t, model.ModeEnabled)
	harness.controller.config.Resources.MaximumConcurrentWorkers = 1

	if got := harness.controller.EffectiveMaximumConcurrentWorkers(context.Background()); got != 1 {
		t.Fatalf("no override: EffectiveMaximumConcurrentWorkers = %d, want static cap 1", got)
	}

	override := 10
	if err := harness.store.SaveDesired(context.Background(), model.DesiredState{SchemaVersion: 1, Mode: model.ModeEnabled, TemporaryCapacityOverride: &override, UpdatedAt: harness.now}); err != nil {
		t.Fatal(err)
	}
	if got := harness.controller.EffectiveMaximumConcurrentWorkers(context.Background()); got != 10 {
		t.Fatalf("override=10 > static cap=1: EffectiveMaximumConcurrentWorkers = %d, want the override 10", got)
	}

	cancelled, cancel := context.WithCancel(context.Background())
	cancel()
	if got := harness.controller.EffectiveMaximumConcurrentWorkers(cancelled); got != 1 {
		t.Fatalf("desired-state read failure: EffectiveMaximumConcurrentWorkers = %d, want fail-safe static cap 1 (not the unverifiable override)", got)
	}
}

// TestRegistrationCheckCapsCallsPerStepAndRotatesCandidates pins the per-Step RunnerRegistered cap and
// its rotation: every worker is eventually checked or retired, never skipped forever by both.
func TestRegistrationCheckCapsCallsPerStepAndRotatesCandidates(t *testing.T) {
	t.Parallel()
	harness := newHarness(t, model.ModeEnabled)
	harness.controller.config.Resources.MaximumConcurrentWorkers = 2
	harness.runtime.workers = []model.Worker{
		{ID: "idle-1", Name: "runner-1", PoolID: "org", RunnerID: 41, State: model.WorkerIdle},
		{ID: "idle-2", Name: "runner-2", PoolID: "org", RunnerID: 42, State: model.WorkerIdle},
		{ID: "idle-3", Name: "runner-3", PoolID: "org", RunnerID: 43, State: model.WorkerIdle},
		{ID: "idle-4", Name: "runner-4", PoolID: "org", RunnerID: 44, State: model.WorkerIdle},
		{ID: "idle-5", Name: "runner-5", PoolID: "org", RunnerID: 45, State: model.WorkerIdle},
	}
	const wantWorkers = 5

	checksIssued := func() int {
		checks := 0
		for _, call := range harness.scaleSets.SnapshotCalls() {
			if call.Operation == "runner-registration" {
				checks++
			}
		}
		return checks
	}
	accountedFor := func() map[int64]bool {
		accounted := map[int64]bool{}
		for _, call := range harness.scaleSets.SnapshotCalls() {
			if call.Operation == "runner-registration" || call.Operation == "remove-runner" {
				accounted[call.ScaleSetID] = true
			}
		}
		return accounted
	}

	const maxSteps = 8
	previousChecks := 0
	for step := range maxSteps {
		if _, err := harness.controller.Step(context.Background()); err != nil {
			t.Fatal(err)
		}
		checks := checksIssued()
		if delta := checks - previousChecks; delta > 2 {
			t.Fatalf("step %d issued %d new registration checks, want at most 2 (MaximumConcurrentWorkers)", step, delta)
		}
		previousChecks = checks
		if len(accountedFor()) == wantWorkers {
			return
		}
	}
	t.Fatalf("registration checks + retirements covered %d/%d workers within %d steps (cap=2 per step); rotation must not starve any candidate: %#v", len(accountedFor()), wantWorkers, maxSteps, accountedFor())
}

func TestAssignedExcessKeepsBothListenersOpenUntilWorkClears(t *testing.T) {
	for _, workers := range []int{4, 5, 6, 9} {
		t.Run(fmt.Sprintf("%d-workers", workers), func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				h := newHarness(t, model.ModeEnabled)
				cfg := &h.controller.config
				cfg.Resources.MaximumConcurrentWorkers = 10
				cfg.Resources.Worker.Memory = 2 << 30
				cfg.Resources.WorkerMemoryBudget = 23 << 30
				regular := &cfg.GitHub.Targets[0]
				regular.MaxCapacity, regular.WarmIdle, regular.Priority = 9, 3, 10
				review := *regular
				review.ID, review.MaxCapacity, review.WarmIdle, review.Priority = "review", 1, 0, 0
				review.ScaleSetName = "review-ubuntu-24.04-x64"
				cfg.GitHub.Targets = append(cfg.GitHub.Targets, review)
				h.runtime.workers = idleWorkers("org", workers)
				h.runtime.workers[0].State = model.WorkerBusy

				wantStarts := 0
				step := func(assigned, capacity, confirmations, count int) {
					t.Helper()
					h.scaleSets.Stats["statistics:1"] = scaleset.Statistics{TotalAssignedJobs: assigned}
					result, err := h.controller.Step(t.Context())
					if err != nil {
						t.Fatal(err)
					}
					p, q := result.Observed.Pools[0], result.Observed.Pools[1]
					if !p.CapacityAcknowledged || !q.CapacityAcknowledged || q.MaxCapacity != 1 ||
						p.MaxCapacity != capacity || p.TotalAssignedJobs != assigned || p.DesiredWorkers != assigned+3 ||
						p.ZeroCapacityConfirmations != confirmations || len(h.runtime.snapshot()) != count ||
						len(h.runtime.startRequests()) != wantStarts || len(result.Observed.Problems) != 0 {
						t.Fatalf("at %s: pools=%+v workers=%d starts=%d problems=%+v", time.Since(h.now),
							result.Observed.Pools, len(h.runtime.snapshot()), len(h.runtime.startRequests()), result.Observed.Problems)
					}
					if assigned > 0 && (result.Observed.Phase != model.PhaseReady || result.Observed.QuiesceReason != "") {
						t.Fatalf("draining with an assignment at %s: %+v", time.Since(h.now), result.Observed)
					}
					time.Sleep(cfg.Controller.ReconcileInterval.Duration)
				}
				for time.Since(h.now) <= time.Minute {
					step(1, 9, 0, workers)
				}

				h.runtime.workers = h.runtime.workers[1:]
				if workers == 4 {
					wantStarts = 1
					step(0, 9, 0, 4)
					step(0, 9, 0, 4)
					return
				}
				step(0, 9, 0, workers-1)
				if workers == 5 {
					step(0, 9, 0, workers-1)
					return
				}
				step(0, 0, 1, workers-1)
				step(1, 0, 0, workers-1)
				step(1, 9, 0, workers-1)
				step(0, 9, 0, workers-1)
				step(0, 0, 1, workers-1)
				step(0, 0, 2, 3)
				step(0, 9, 0, 3)
			})
		})
	}
}

func TestAssignedExcessRetiresBeforeStartingWaitingSibling(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct{ warm, hostLimit, reviewGiB int }{{3, 4, 2}, {4, 4, 2}, {4, 12, 2}, {4, 12, 4}, {4, 12, 10}} {
		t.Run(fmt.Sprintf("warm-%d-limit-%d-review-%d", tc.warm, tc.hostLimit, tc.reviewGiB), func(t *testing.T) {
			h := newHarness(t, model.ModeEnabled)
			cfg := &h.controller.config
			cfg.Resources.MaximumConcurrentWorkers = tc.hostLimit
			cfg.Resources.Worker.Memory = 2 << 30
			if tc.hostLimit > 4 {
				cfg.Resources.WorkerMemoryBudget = 8 << 30
			}
			regular := &cfg.GitHub.Targets[0]
			regular.MaxCapacity, regular.WarmIdle, regular.Priority = 4, tc.warm, 10
			review := *regular
			review.ID, review.MaxCapacity, review.WarmIdle, review.Priority = "review", 1, 0, 0
			review.ScaleSetName = "review-ubuntu-24.04-x64"
			memory := config.ByteSize(tc.reviewGiB) << 30
			review.Resources.Worker = &config.WorkerOverrides{Memory: &memory, MemorySwap: &memory}
			cfg.GitHub.Targets = append(cfg.GitHub.Targets, review)
			h.runtime.workers = idleWorkers("org", 4)
			h.scaleSets.Stats["statistics:2"] = scaleset.Statistics{TotalAssignedJobs: 1}
			if err := h.store.SaveObserved(t.Context(), model.ObservedState{SchemaVersion: 1, Pools: []model.PoolObservation{{
				ID: "review", ScaleSetID: 2, ListenerID: "listener-review", TotalAssignedJobs: 1, MaxCapacity: 1, CapacityAcknowledged: true,
			}}}); err != nil {
				t.Fatal(err)
			}
			type observation struct{ zeros, workers, starts int }
			steps := []observation{{1, 4, 0}, {2, 3, 0}, {0, 4, 1}}
			switch tc.reviewGiB {
			case 4:
				steps = []observation{{1, 4, 0}, {2, 3, 0}, {2, 2, 0}, {0, 3, 1}}
			case 10:
				steps = []observation{{1, 4, 0}, {0, 4, 0}, {0, 4, 0}}
			}
			for i, want := range steps {
				result, err := h.controller.Step(t.Context())
				if err != nil {
					t.Fatal(err)
				}
				requests := h.runtime.startRequests()
				if result.Observed.Pools[0].ZeroCapacityConfirmations != want.zeros ||
					result.Observed.Pools[1].MaxCapacity != want.starts ||
					len(h.runtime.snapshot()) != want.workers || len(requests) != want.starts ||
					(len(requests) > 0 && requests[0].PoolID != "review") {
					t.Fatalf("step %d: pools=%+v workers=%d starts=%d", i+1, result.Observed.Pools, len(h.runtime.snapshot()), len(requests))
				}
			}
		})
	}
}

func TestContestedWarmStartWaitsForFreshDemand(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name        string
		review      int
		want        string
		memoryLimit bool
	}{
		{"review arrives", 1, "review", false},
		{"memory contracts", 1, "review", true},
		{"no review", 0, "org", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			h := competingPools(t)
			h.controller.config.GitHub.Targets[1].Priority = 20
			initial, err := h.controller.Step(t.Context())
			if err != nil || len(initial.Observed.Pools) != 2 || !initial.Observed.Pools[1].CapacityAcknowledged || initial.Observed.Pools[1].MaxCapacity < 1 || h.runtime.startCount() != 2 {
				t.Fatalf("initial review admission: %v pools=%+v", err, initial.Observed.Pools)
			}
			h.runtime.workers = h.runtime.workers[:1]
			h.runtime.workers[0].State = model.WorkerBusy
			h.scaleSets.Stats["statistics:1"] = scaleset.Statistics{TotalAssignedJobs: 1}
			h.scaleSets.Stats["statistics:2"] = scaleset.Statistics{TotalAssignedJobs: tc.review}
			if tc.memoryLimit {
				h.controller.config.Resources.WorkerMemoryBudget = 16 << 30
			} else {
				h.controller.config.Resources.MaximumConcurrentWorkers = 2
			}
			if _, err := h.controller.Step(t.Context()); err != nil {
				t.Fatal(err)
			}
			requireFirstVacancy(t, h, tc.want)
		})
	}
}

func TestAssignedReviewGetsFirstVacancyAcrossPollFailure(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name, failure, want string
	}{
		{"available", "", "review"},
		{"poll recovers", "statistics:2", "review"},
		{"ensure recovers", "ensure:review", "review"},
		{"assignment clears", "statistics:2", "org"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			h := competingPools(t)
			if _, err := h.controller.Step(t.Context()); err != nil {
				t.Fatal(err)
			}
			h.controller.config.Resources.MaximumConcurrentWorkers = 2
			h.runtime.workers[0].State = model.WorkerBusy
			h.scaleSets.Stats["statistics:1"] = scaleset.Statistics{TotalAssignedJobs: 1}
			h.scaleSets.Stats["statistics:2"] = scaleset.Statistics{TotalAssignedJobs: 1}
			for range 3 {
				result, err := h.controller.Step(t.Context())
				if err != nil {
					t.Fatal(err)
				}
				if !hasProblem(result.Observed.Problems, "assigned-job-capacity-unavailable", "review") {
					t.Fatal("missing blocked review assignment")
				}
				if len(h.runtime.snapshot()) != 2 || h.runtime.startCount() != 2 || h.runtime.workers[0].State != model.WorkerBusy {
					t.Fatal("replaced a regular worker or exceeded the limit while saturated")
				}
			}
			before := h.runtime.lists
			h.runtime.listAfter = func() {
				if h.runtime.lists == before+2 {
					h.runtime.workers = h.runtime.workers[:1]
				}
			}
			if failure := tc.failure; failure != "" {
				fault := &scaleset.Error{Kind: scaleset.ErrorForbidden, StatusCode: 403, Operation: "poll"}
				h.scaleSets.Errors[failure] = fault
				for range 2 {
					result, err := h.controller.Step(t.Context())
					if !errors.Is(err, fault) || len(result.Observed.Pools) != 2 {
						t.Fatalf("listener failure: %v pools=%+v", err, result.Observed.Pools)
					}
					if result.Observed.Pools[1].CapacityAcknowledged || h.runtime.startCount() != 2 || len(h.runtime.snapshot()) != 1 {
						t.Fatalf("lost vacancy during listener failure, starts=%d pools=%+v", h.runtime.startCount(), result.Observed.Pools)
					}
				}
				delete(h.scaleSets.Errors, failure)
				if tc.want == "org" {
					h.scaleSets.Stats["statistics:2"] = scaleset.Statistics{}
					h.scaleSets.Stats["statistics:1"] = scaleset.Statistics{TotalAssignedJobs: 2}
				}
			}
			if _, err := h.controller.Step(t.Context()); err != nil {
				t.Fatal(err)
			}
			requireFirstVacancy(t, h, tc.want)
		})
	}
}

func competingPools(t *testing.T) *harness {
	t.Helper()
	h := newHarness(t, model.ModeEnabled)
	cfg := &h.controller.config
	cfg.Resources.MaximumConcurrentWorkers = 4
	regular := &cfg.GitHub.Targets[0]
	regular.WarmIdle, regular.MaxCapacity, regular.Priority = 2, 2, 10
	review := *regular
	review.ID, review.RunnerGroup, review.ScaleSetName = "review", "ci-local-review", "review-ubuntu-24.04-x64"
	review.WarmIdle, review.Priority = 0, 0
	cfg.GitHub.Targets = append(cfg.GitHub.Targets, review)
	if err := cfg.Validate(); err != nil {
		t.Fatal(err)
	}
	return h
}

func requireFirstVacancy(t *testing.T, h *harness, pool string) {
	t.Helper()
	requests := h.runtime.startRequests()
	if len(requests) != 3 || requests[2].PoolID != pool || len(h.runtime.snapshot()) != 2 || h.runtime.workers[0].State != model.WorkerBusy {
		t.Fatalf("want exactly one %s start beside the busy regular, got %d starts, workers=%+v", pool, len(requests), h.runtime.snapshot())
	}
}

func TestUnavailablePoolOnlyDelaysExcessWarmStarts(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name                                  string
		limit, priority, assigned, warm, want int
	}{
		{"last slot", 1, 0, 1, 2, 1},
		{"waiting review", 2, 0, 1, 2, 1},
		{"spare slot", 3, 0, 1, 2, 2},
		{"lower priority", 2, 20, 1, 2, 2},
		{"no assignment", 2, 0, 0, 2, 2},
		{"no warm demand", 2, 0, 1, 0, 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			input := healthyInput()
			input.Config.Resources.MaximumConcurrentWorkers = tc.limit
			regular := &input.Config.GitHub.Targets[0]
			regular.WarmIdle, regular.MaxCapacity, regular.Priority = tc.warm, 2, 10
			review := *regular
			review.ID, review.WarmIdle, review.Priority = "review", 0, tc.priority
			input.Config.GitHub.Targets = append(input.Config.GitHub.Targets, review)
			input.Pools = append(input.Pools, PoolSnapshot{TargetID: "review", TotalAssignedJobs: tc.assigned, AssignmentsUnconfirmed: true})
			plan := BuildPlan(input)
			if totalStarts(plan.Start) != tc.want || plan.DesiredWorkers["org"] != tc.want || plan.AdvertisedCapacity["org"] != min(2, tc.limit) || plan.AdvertisedCapacity["review"] != 0 {
				t.Fatalf("desired=%v capacity=%v", plan.DesiredWorkers, plan.AdvertisedCapacity)
			}
		})
	}
}

func TestDrainLimitAfterFailedSave(t *testing.T) {
	t.Parallel()
	for _, limit := range []int{1, 0} {
		t.Run(fmt.Sprint(limit), func(t *testing.T) {
			h := newHarness(t, model.ModeEnabled)
			ctx := t.Context()
			if err := h.store.SaveObserved(ctx, model.ObservedState{SchemaVersion: 1, Pools: []model.PoolObservation{{
				ID: "org", ScaleSetID: 1, ListenerID: "listener-org", MaxCapacity: 3, DrainServiceCapacity: 3,
				CapacityAcknowledged: true, TotalAssignedJobs: 2 * limit,
			}}}); err != nil {
				t.Fatal(err)
			}
			if limit == 1 {
				h.runtime.workers = []model.Worker{{ID: "active", PoolID: "org", State: model.WorkerBusy}}
			}
			if err := h.store.SaveDesired(ctx, model.DesiredState{SchemaVersion: 1, Mode: model.ModeEnabled, TemporaryCapacityOverride: &limit}); err != nil {
				t.Fatal(err)
			}
			fault := errors.New("observed state write failed")
			h.controller.deps.State = &interruptedObservation{StateStore: h.store, closing: true, permanent: true, fault: fault}
			h.scaleSets.Stats["statistics:1"] = scaleset.Statistics{TotalAssignedJobs: 2 * limit}
			first, err := h.controller.Step(ctx)
			if !errors.Is(err, fault) || first.Observed.Pools[0].DrainServiceCapacity != limit {
				t.Fatalf("injected failure: %v pools=%+v", err, first.Observed.Pools)
			}
			h.controller.deps.State = h.store
			if err := h.store.SaveDesired(ctx, model.DesiredState{SchemaVersion: 1, Mode: model.ModeDisabled}); err != nil {
				t.Fatal(err)
			}
			h.scaleSets.Stats["statistics:1"] = scaleset.Statistics{TotalAssignedJobs: 1 + limit}
			next, err := h.controller.Step(ctx)
			if err != nil {
				t.Fatal(err)
			}
			pool := next.Observed.Pools[0]
			if !pool.CapacityAcknowledged || pool.MaxCapacity != 0 || pool.DrainServiceCapacity != limit ||
				h.runtime.startCount() != 0 || !hasProblem(next.Observed.Problems, "assigned-job-capacity-unavailable", "org") {
				t.Fatalf("starts=%d pool=%+v problems=%v", h.runtime.startCount(), pool, next.Observed.Problems)
			}
		})
	}
}

func TestDrainLimitAfterSupersededPoll(t *testing.T) {
	t.Parallel()
	h := newHarness(t, model.ModeEnabled)
	ctx, cancel := context.WithTimeout(t.Context(), 2*time.Second)
	defer cancel()
	if err := h.store.SaveObserved(ctx, model.ObservedState{SchemaVersion: 1, Pools: []model.PoolObservation{{
		ID: "org", ScaleSetID: 1, ListenerID: "listener-org", MaxCapacity: 3, DrainServiceCapacity: 3, CapacityAcknowledged: true,
	}}}); err != nil {
		t.Fatal(err)
	}
	one := 1
	if err := h.store.SaveDesired(ctx, model.DesiredState{SchemaVersion: 1, Mode: model.ModeEnabled, TemporaryCapacityOverride: &one}); err != nil {
		t.Fatal(err)
	}
	h.controller.config.GitHub.Targets[0].WarmIdle = 0
	if err := h.controller.setWatchIntervalForTest(time.Millisecond); err != nil {
		t.Fatal(err)
	}
	listener := newAssignmentOnCancelScaleSet(h.scaleSets)
	h.controller.deps.ScaleSets = listener
	done := make(chan error, 1)
	go func() {
		_, err := h.controller.Step(ctx)
		done <- err
	}()
	waitForSignal(t, listener.entered, "listener did not open")
	if err := h.store.SaveDesired(ctx, model.DesiredState{SchemaVersion: 1, Mode: model.ModeDisabled}); err != nil {
		t.Fatal(err)
	}
	if err := <-done; err != nil {
		t.Fatal(err)
	}
	saved, err := h.store.LoadObserved(ctx)
	if err != nil || fmt.Sprint(listener.capacitiesSnapshot()) != "[1 0]" || saved.Pools[0].DrainServiceCapacity != 1 || h.runtime.startCount() != 1 {
		t.Fatalf("retry: %v limits=%v pools=%+v starts=%d", err, listener.capacitiesSnapshot(), saved.Pools, h.runtime.startCount())
	}
}

func fundOnePerPool(t *testing.T, h *harness) {
	t.Helper()
	ctx := t.Context()
	for i := range h.controller.config.GitHub.Targets {
		target := &h.controller.config.GitHub.Targets[i]
		target.MaxCapacity, target.WarmIdle = 1, 0
	}
	if err := h.store.SaveDesired(ctx, model.DesiredState{SchemaVersion: 1, Mode: model.ModeEnabled}); err != nil {
		t.Fatal(err)
	}
	step, err := h.controller.Step(ctx)
	if err != nil || h.runtime.startCount() != 0 || len(step.Observed.Pools) != len(h.controller.config.GitHub.Targets) {
		t.Fatalf("funding: %v pools=%+v", err, step.Observed.Pools)
	}
	for _, p := range step.Observed.Pools {
		if !p.CapacityAcknowledged || p.MaxCapacity != 1 {
			t.Fatalf("missing live grant: %+v", p)
		}
	}
	if err := h.store.SaveDesired(ctx, model.DesiredState{SchemaVersion: 1, Mode: model.ModeDisabled}); err != nil {
		t.Fatal(err)
	}
}

func TestDrainLimitAfterEnsureFailure(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name                     string
		drain, assigned, started int
	}{
		{"confirmed work", 1, 1, 1},
		{"assignment cleared", 1, 0, 0},
		{"no service limit", 0, 1, 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			h := newHarness(t, model.ModeDisabled)
			if tc.drain > 0 {
				fundOnePerPool(t, h)
			}
			h.desktop.status = model.DesktopStatus{}
			ctx := t.Context()
			if err := h.store.SaveObserved(ctx, model.ObservedState{SchemaVersion: 1, Pools: []model.PoolObservation{{
				ID: "org", ScaleSetID: 1, ListenerID: "listener-org", TotalAssignedJobs: 1, DrainServiceCapacity: tc.drain, CapacityAcknowledged: true,
			}}}); err != nil {
				t.Fatal(err)
			}
			fault := &scaleset.Error{Kind: scaleset.ErrorForbidden, StatusCode: 403}
			h.scaleSets.Errors["ensure:org"] = fault
			failed, err := h.controller.Step(ctx)
			if !errors.Is(err, fault) || failed.Observed.Pools[0].CapacityAcknowledged || h.runtime.startCount() != 0 {
				t.Fatalf("ensure: %v pools=%+v starts=%d", err, failed.Observed.Pools, h.runtime.startCount())
			}
			delete(h.scaleSets.Errors, "ensure:org")
			h.scaleSets.Stats["statistics:1"] = scaleset.Statistics{TotalAssignedJobs: tc.assigned}
			next, err := h.controller.Step(ctx)
			if err != nil {
				t.Fatal(err)
			}
			pool := next.Observed.Pools[0]
			if !pool.CapacityAcknowledged || pool.MaxCapacity != 0 || pool.DrainServiceCapacity != tc.started ||
				h.runtime.startCount() != tc.started || h.desktop.startCount() != tc.started ||
				hasProblem(next.Observed.Problems, "assigned-job-capacity-unavailable", "org") != (tc.assigned > tc.started) {
				t.Fatalf("prior drain=%d starts=%d desktop=%d pool=%+v problems=%v", failed.Observed.Pools[0].DrainServiceCapacity, h.runtime.startCount(), h.desktop.startCount(), pool, next.Observed.Problems)
			}
		})
	}
}

func TestDrainLimitBelongsToScaleSet(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name                           string
		replacement                    string
		acknowledged                   bool
		drain, maximum, expectedStarts int
	}{
		{"new listener", "same", true, 1, 0, 1},
		{"new scale set", "ensure", true, 1, 0, 0},
		{"new scale set after disconnect", "retry", true, 1, 0, 0},
		{"recreated after not found", "poll", true, 1, 0, 0},
		{"legacy maximum without a current offer", "same", true, 0, 1, 0},
		{"unconfirmed maximum", "same", false, 0, 3, 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			h := newHarness(t, model.ModeDisabled)
			ctx := t.Context()
			if tc.drain > 0 {
				h.scaleSets.Identities["org"] = scaleset.Identity{ScaleSetID: 7, ListenerID: "before"}
				fundOnePerPool(t, h)
				delete(h.scaleSets.Identities, "org")
			}
			if err := h.store.SaveObserved(ctx, model.ObservedState{SchemaVersion: 1, Pools: []model.PoolObservation{{
				ID: "org", ScaleSetID: 7, ListenerID: "before", MaxCapacity: tc.maximum,
				DrainServiceCapacity: tc.drain, CapacityAcknowledged: tc.acknowledged,
			}}}); err != nil {
				t.Fatal(err)
			}
			if tc.replacement == "retry" {
				fault := &scaleset.Error{Kind: scaleset.ErrorForbidden, StatusCode: 403}
				h.scaleSets.Errors["ensure:org"] = fault
				if _, err := h.controller.Step(ctx); !errors.Is(err, fault) {
					t.Fatalf("ensure failure: %v", err)
				}
				delete(h.scaleSets.Errors, "ensure:org")
			}
			id := int64(1)
			if tc.replacement == "same" {
				id = 7
			}
			if tc.replacement == "poll" {
				h.scaleSets.Errors["statistics:7"] = &scaleset.Error{Kind: scaleset.ErrorNotFound, StatusCode: 404}
			} else {
				h.scaleSets.Identities["org"] = scaleset.Identity{ScaleSetID: id, ListenerID: "after"}
			}
			h.scaleSets.Stats[fmt.Sprintf("statistics:%d", id)] = scaleset.Statistics{TotalAssignedJobs: 1}
			next, err := h.controller.Step(ctx)
			if err != nil {
				t.Fatal(err)
			}
			pool := next.Observed.Pools[0]
			if pool.ScaleSetID != id || !pool.CapacityAcknowledged || pool.MaxCapacity != 0 || pool.TotalAssignedJobs != 1 ||
				pool.DrainServiceCapacity != tc.expectedStarts || h.runtime.startCount() != tc.expectedStarts {
				t.Fatalf("starts=%d pool=%+v", h.runtime.startCount(), pool)
			}
		})
	}
}

func TestDrainLimitRestartsZeroConfirmationsOnScaleSetReplacement(t *testing.T) {
	t.Parallel()
	h := newHarness(t, model.ModeDisabled)
	ctx := t.Context()
	if err := h.store.SaveObserved(ctx, model.ObservedState{SchemaVersion: 1, Pools: []model.PoolObservation{{
		ID: "org", ScaleSetID: 7, ListenerID: "before", CapacityAcknowledged: true, ZeroCapacityConfirmations: 1,
	}}}); err != nil {
		t.Fatal(err)
	}
	h.runtime.workers = []model.Worker{{ID: "idle", Name: "runner", PoolID: "org", RunnerID: 44, State: model.WorkerIdle}}
	h.scaleSets.Identities["org"] = scaleset.Identity{ScaleSetID: 1, ListenerID: "after"}
	first, err := h.controller.Step(ctx)
	if err != nil || first.Observed.Pools[0].ZeroCapacityConfirmations != 1 || !h.runtime.hasWorker("idle") {
		t.Fatalf("first poll: %v pools=%+v workers=%+v", err, first.Observed.Pools, first.Observed.Workers)
	}
	second, err := h.controller.Step(ctx)
	if err != nil || second.Observed.Pools[0].ZeroCapacityConfirmations != 2 || h.runtime.hasWorker("idle") {
		t.Fatalf("second poll: %v pools=%+v workers=%+v", err, second.Observed.Pools, second.Observed.Workers)
	}
}

func TestDrainLimitReservesPriorityUntilListenerRefresh(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name   string
		review int
		want   string
	}{
		{"review still assigned", 1, "review"},
		{"review cleared", 0, "org"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			h := competingPools(t)
			ctx := t.Context()
			fundOnePerPool(t, h)
			h.controller.config.Resources.MaximumConcurrentWorkers = 1
			if err := h.store.SaveObserved(ctx, model.ObservedState{SchemaVersion: 1, Pools: []model.PoolObservation{
				{ID: "org", ScaleSetID: 1, ListenerID: "regular", TotalAssignedJobs: 1, DrainServiceCapacity: 1, CapacityAcknowledged: true},
				{ID: "review", ScaleSetID: 2, ListenerID: "before", TotalAssignedJobs: 1, DrainServiceCapacity: 1, CapacityAcknowledged: true},
			}}); err != nil {
				t.Fatal(err)
			}
			h.scaleSets.Identities["review"] = scaleset.Identity{ScaleSetID: 2, ListenerID: "after"}
			h.scaleSets.Stats["statistics:1"] = scaleset.Statistics{TotalAssignedJobs: 1}
			h.scaleSets.Stats["statistics:2"] = scaleset.Statistics{TotalAssignedJobs: tc.review}
			if _, err := h.controller.Step(ctx); err != nil {
				t.Fatal(err)
			}
			if starts := h.runtime.startRequests(); len(starts) != 1 || starts[0].PoolID != tc.want {
				t.Fatalf("want one %s start, workers=%+v", tc.want, h.runtime.snapshot())
			}
		})
	}
}

func TestUnconfirmedAssignmentCannotStartAfterEnsureFailure(t *testing.T) {
	t.Parallel()
	for _, mode := range []model.Mode{model.ModeEnabled, model.ModeDisabled} {
		t.Run(string(mode), func(t *testing.T) {
			h := newHarness(t, mode)
			if mode == model.ModeEnabled {
				h.controller.config.GitHub.Targets[0].WarmIdle = 0
			}
			if err := h.store.SaveObserved(t.Context(), model.ObservedState{SchemaVersion: 1, Pools: []model.PoolObservation{{
				ID: "org", ScaleSetID: 1, ListenerID: "listener-org", TotalAssignedJobs: 1, MaxCapacity: 1, CapacityAcknowledged: true,
			}}}); err != nil {
				t.Fatal(err)
			}
			fault := &scaleset.Error{Kind: scaleset.ErrorForbidden, StatusCode: 403}
			h.scaleSets.Errors["ensure:org"] = fault
			result, err := h.controller.Step(t.Context())
			if !errors.Is(err, fault) || len(result.Observed.Pools) != 1 {
				t.Fatalf("ensure failure: %v pools=%+v", err, result.Observed.Pools)
			}
			if result.Observed.Pools[0].CapacityAcknowledged || result.Observed.Pools[0].TotalAssignedJobs != 1 {
				t.Fatal("lost or confirmed the last known assignment during listener failure")
			}
			delete(h.scaleSets.Errors, "ensure:org")
			if _, err := h.controller.Step(t.Context()); err != nil {
				t.Fatal(err)
			}
			if h.runtime.startCount() != 0 {
				t.Fatal("launched from a stale count before the replacement listener reported zero")
			}
		})
	}
}

func TestVacantReviewSlotSurvivesRegularWarmup(t *testing.T) {
	t.Parallel()
	h := competingPools(t)
	h.controller.config.Resources.MaximumConcurrentWorkers = 2
	for range 2 {
		result, err := h.controller.Step(t.Context())
		if err != nil {
			t.Fatal(err)
		}
		pools := result.Observed.Pools
		if len(pools) != 2 || pools[0].MaxCapacity != 1 || pools[1].MaxCapacity != 1 || !pools[0].CapacityAcknowledged || !pools[1].CapacityAcknowledged || h.runtime.startCount() != 1 || h.runtime.startRequests()[0].PoolID != "org" {
			t.Fatalf("want one warm regular and one open review slot, got %+v", pools)
		}
	}
	h.scaleSets.Stats["statistics:1"] = scaleset.Statistics{TotalAssignedJobs: 1}
	h.scaleSets.Stats["statistics:2"] = scaleset.Statistics{TotalAssignedJobs: 1}
	for range 3 {
		if _, err := h.controller.Step(t.Context()); err != nil {
			t.Fatal(err)
		}
		if h.runtime.startCount() != 2 || h.runtime.startRequests()[1].PoolID != "review" || len(h.runtime.snapshot()) != 2 {
			t.Fatalf("unserved review or duplicate start: workers=%+v", h.runtime.snapshot())
		}
	}
}

func TestVacantReviewSlotRespectsGrowthMargin(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name                         string
		budget, previous, wantReview int
	}{
		{"insufficient growth margin", 16, 0, 0},
		{"funded growth", 18, 0, 1},
		{"held offer", 16, 1, 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			in := healthyInput()
			in.Config.Resources.MaximumConcurrentWorkers = 2
			in.Config.Resources.WorkerMemoryBudget = config.ByteSize(tc.budget) << 30
			in.Config.GitHub.Targets = []config.Target{
				{ID: "org", Priority: 10, MaxCapacity: 2, WarmIdle: 2},
				{ID: "review", MaxCapacity: 1},
			}
			in.Pools = append(in.Pools, PoolSnapshot{TargetID: "review", Ready: true})
			in.CapacityHysteresis = map[string]int{"review": tc.previous}
			p := BuildPlan(in)
			if p.AdvertisedCapacity["review"] != tc.wantReview || totalStarts(p.Start) != 2-tc.wantReview || plansStart(p, "review") {
				t.Fatalf("capacity=%v starts=%v", p.AdvertisedCapacity, p.Start)
			}
		})
	}
}

func TestAssignedExcessBusyWorkerExitsDuringFirstPoll(t *testing.T) {
	t.Parallel()
	h := newHarness(t, model.ModeEnabled)
	h.controller.config.Resources.MaximumConcurrentWorkers = 6
	h.controller.config.GitHub.Targets[0].MaxCapacity = 6
	h.runtime.workers = idleWorkers("org", 6)
	h.runtime.workers[0].State = model.WorkerBusy
	h.runtime.listAfter = func() {
		if h.runtime.lists == 2 {
			h.runtime.workers = h.runtime.workers[1:]
		}
	}
	result, err := h.controller.Step(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	if result.Observed.Phase != model.PhaseDraining || result.Observed.Pools[0].MaxCapacity != 6 ||
		len(result.Observed.Problems) != 0 || len(h.runtime.snapshot()) != 5 {
		t.Fatalf("positive-to-empty poll: %+v", result.Observed)
	}
}

func TestEnabledQuiescePreservesAllWorkersWhenAssignmentArrives(t *testing.T) {
	t.Parallel()
	harness := newHarness(t, model.ModeEnabled)
	harness.runtime.workers = []model.Worker{
		{ID: "idle-1", Name: "runner-1", PoolID: "org", RunnerID: 41, State: model.WorkerIdle},
		{ID: "idle-2", Name: "runner-2", PoolID: "org", RunnerID: 42, State: model.WorkerIdle},
		{ID: "idle-3", Name: "runner-3", PoolID: "org", RunnerID: 43, State: model.WorkerIdle},
	}
	first, err := harness.controller.Step(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if first.Observed.Pools[0].ZeroCapacityConfirmations != 1 {
		t.Fatalf("first pool = %#v", first.Observed.Pools[0])
	}
	harness.scaleSets.Stats["statistics:1"] = scaleset.Statistics{TotalAssignedJobs: 1}
	second, err := harness.controller.Step(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if len(harness.runtime.snapshot()) != 3 || second.Observed.Pools[0].ZeroCapacityConfirmations != 0 {
		t.Fatalf("assignment during quiesce removed capacity: %#v", second.Observed)
	}
	for _, call := range harness.scaleSets.SnapshotCalls() {
		if call.Operation == "remove-runner" {
			t.Fatal("assignment during quiesce deregistered a worker")
		}
	}
}

func TestEnabledQuiesceResumesAfterRestartAndSecondZeroPoll(t *testing.T) {
	t.Parallel()
	harness := newHarness(t, model.ModeEnabled)
	harness.runtime.workers = []model.Worker{
		{ID: "idle-1", Name: "runner-1", PoolID: "org", RunnerID: 41, State: model.WorkerIdle},
		{ID: "idle-2", Name: "runner-2", PoolID: "org", RunnerID: 42, State: model.WorkerIdle},
		{ID: "idle-3", Name: "runner-3", PoolID: "org", RunnerID: 43, State: model.WorkerIdle},
	}
	first, err := harness.controller.Step(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if first.Observed.Pools[0].ZeroCapacityConfirmations != 1 {
		t.Fatalf("first pool = %#v", first.Observed.Pools[0])
	}
	restarted, err := NewReconciler(harness.controller.config, "test-version", harness.controller.deps)
	if err != nil {
		t.Fatal(err)
	}
	harness.controller = restarted
	second, err := harness.controller.Step(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if len(harness.runtime.snapshot()) != 3 || second.Observed.Pools[0].ZeroCapacityConfirmations != 1 {
		t.Fatalf("reused an empty poll across restart: %#v workers=%#v", second.Observed, harness.runtime.snapshot())
	}
	third, err := harness.controller.Step(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if len(harness.runtime.snapshot()) != 1 || third.Observed.Pools[0].ZeroCapacityConfirmations != 2 {
		t.Fatalf("two fresh empty polls did not quiesce: %#v workers=%#v", third.Observed, harness.runtime.snapshot())
	}
}

func TestSingleExcessIdleRunnerRemainsAvailableWithoutPoolQuiesce(t *testing.T) {
	t.Parallel()
	harness := newHarness(t, model.ModeEnabled)
	harness.runtime.workers = []model.Worker{
		{ID: "warm", Name: "runner-warm", PoolID: "org", RunnerID: 41, State: model.WorkerIdle},
		{ID: "canceled", Name: "runner-canceled", PoolID: "org", RunnerID: 42, State: model.WorkerIdle},
	}
	harness.scaleSets.Stats["statistics:1"] = scaleset.Statistics{TotalAssignedJobs: 1}
	if _, err := harness.controller.Step(context.Background()); err != nil {
		t.Fatal(err)
	}
	harness.scaleSets.Stats["statistics:1"] = scaleset.Statistics{}
	for range 3 {
		result, err := harness.controller.Step(context.Background())
		if err != nil {
			t.Fatal(err)
		}
		if result.Observed.Phase != model.PhaseReady || result.Observed.Pools[0].MaxCapacity != 3 {
			t.Fatalf("single excess worker interrupted pool service: %#v", result.Observed)
		}
	}
	if len(harness.runtime.snapshot()) != 2 {
		t.Fatalf("single excess worker was retired instead of left for natural convergence: %#v", harness.runtime.snapshot())
	}
	for _, call := range harness.scaleSets.SnapshotCalls() {
		if call.Operation == "remove-runner" {
			t.Fatal("single excess runner was deregistered while the pool remained available")
		}
	}
}

func TestMissingJITRegistrationReplacesOrphanedWarmContainerInSameStep(t *testing.T) {
	t.Parallel()
	harness := newHarness(t, model.ModeEnabled)
	harness.runtime.workers = []model.Worker{{
		ID: "orphan", Name: "runner-orphan", PoolID: "org", RunnerID: 42, State: model.WorkerIdle,
	}}
	harness.scaleSets.MissingRunners[42] = true

	result, err := harness.controller.Step(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	workers := harness.runtime.snapshot()
	if len(workers) != 1 || workers[0].ID == "orphan" || harness.runtime.startCount() != 1 {
		t.Fatalf("orphan was not replaced: observed=%#v workers=%#v starts=%d", result.Observed, workers, harness.runtime.startCount())
	}
	if result.Observed.Phase != model.PhaseReady || result.Observed.Pools[0].DesiredWorkers != 1 {
		t.Fatalf("replacement did not restore ready capacity: %#v", result.Observed)
	}
	for _, call := range harness.scaleSets.SnapshotCalls() {
		if call.Operation == "remove-runner" && call.ScaleSetID == 42 {
			t.Fatal("already-missing GitHub runner was deregistered instead of retiring only its idle container")
		}
	}
}

func TestMissingJITRegistrationFinalBusyRacePreservesWorker(t *testing.T) {
	t.Parallel()
	harness := newHarness(t, model.ModeEnabled)
	harness.runtime.workers = []model.Worker{{
		ID: "racing", Name: "runner-racing", PoolID: "org", RunnerID: 42, State: model.WorkerIdle,
	}}
	harness.runtime.acquireOnRemove = "racing"
	harness.scaleSets.MissingRunners[42] = true

	result, err := harness.controller.Step(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	workers := harness.runtime.snapshot()
	if len(workers) != 1 || workers[0].ID != "racing" || workers[0].State != model.WorkerBusy || harness.runtime.startCount() != 0 {
		t.Fatalf("final busy race was not preserved: observed=%#v workers=%#v", result.Observed, workers)
	}
	assertProblemCode(t, result.Observed.Problems, "unregistered-worker-became-busy")
}

func TestRunnerRegistrationLookupFailurePreservesIdleCapacity(t *testing.T) {
	t.Parallel()
	harness := newHarness(t, model.ModeEnabled)
	harness.runtime.workers = []model.Worker{{
		ID: "idle", Name: "runner-idle", PoolID: "org", RunnerID: 42, State: model.WorkerIdle,
	}}
	lookupErr := &scaleset.Error{Kind: scaleset.ErrorForbidden, Operation: "get runner", StatusCode: 403}
	harness.scaleSets.RunnerErrors[42] = lookupErr

	result, err := harness.controller.Step(context.Background())
	if !errors.Is(err, lookupErr) {
		t.Fatalf("error = %v, want registration lookup failure", err)
	}
	if !harness.runtime.hasWorker("idle") || harness.runtime.startCount() != 0 {
		t.Fatalf("uncertain registration mutated capacity: %#v", harness.runtime.snapshot())
	}
	assertProblemCode(t, result.Observed.Problems, "runner-registration-check-error")
}

func TestPostCapacityInventoryFailureSkipsMissingRegistrationCleanup(t *testing.T) {
	t.Parallel()
	harness := newHarness(t, model.ModeEnabled)
	harness.runtime.workers = []model.Worker{{
		ID: "idle", Name: "runner-idle", PoolID: "org", RunnerID: 42, State: model.WorkerIdle,
	}}
	harness.scaleSets.MissingRunners[42] = true
	refreshErr := errors.New("post-capacity Docker inventory failed")
	harness.runtime.listErr = refreshErr
	harness.runtime.listErrAt = 2

	result, err := harness.controller.Step(context.Background())
	if !errors.Is(err, refreshErr) {
		t.Fatalf("error = %v, want post-capacity inventory failure", err)
	}
	if !harness.runtime.hasWorker("idle") || harness.runtime.startCount() != 0 {
		t.Fatalf("stale inventory mutated worker capacity: %#v", harness.runtime.snapshot())
	}
	for _, call := range harness.scaleSets.SnapshotCalls() {
		if call.Operation == "runner-registration" && call.ScaleSetID == 42 {
			t.Fatal("registration was checked from stale pre-capacity worker state")
		}
	}
	assertProblemCode(t, result.Observed.Problems, "worker-refresh-error")
}

func TestUnregisteredWorkerPersistsWhenRemovalAndFinalInventoryFail(t *testing.T) {
	t.Parallel()
	harness := newHarness(t, model.ModeDisabled)
	harness.runtime.workers = []model.Worker{{
		ID: "orphan", Name: "runner-orphan", PoolID: "org", RunnerID: 42, State: model.WorkerIdle,
	}}
	harness.scaleSets.MissingRunners[42] = true
	removeErr := errors.New("graceful container removal failed")
	finalInventoryErr := errors.New("final Docker inventory failed")
	harness.runtime.removeErr = removeErr
	harness.runtime.listErr = finalInventoryErr
	harness.runtime.listErrAt = 3

	result, err := harness.controller.Step(context.Background())
	if !errors.Is(err, removeErr) || !errors.Is(err, finalInventoryErr) {
		t.Fatalf("error = %v, want removal and final inventory failures", err)
	}
	if len(result.Observed.Workers) != 1 || result.Observed.Workers[0].State != model.WorkerUnregistered {
		t.Fatalf("transient unregistered evidence was lost: %#v", result.Observed.Workers)
	}
	persisted, loadErr := harness.store.LoadObserved(context.Background())
	if loadErr != nil || len(persisted.Workers) != 1 || persisted.Workers[0].State != model.WorkerUnregistered {
		t.Fatalf("persisted workers = %#v, error = %v", persisted.Workers, loadErr)
	}
	assertProblemCode(t, result.Observed.Problems, "unregistered-worker-remove-error")
	assertProblemCode(t, result.Observed.Problems, "worker-final-inventory-error")
}

func TestStepLoadsTheJobCatalogIndependentOfWorkerCount(t *testing.T) {
	t.Parallel()
	loads := func(workers int) int {
		harness := newHarness(t, model.ModeDisabled)
		for index := range workers {
			name := fmt.Sprintf("runner-%d", index)
			harness.runtime.workers = append(harness.runtime.workers, model.Worker{ID: name, Name: name, PoolID: "org", RunnerID: int64(index + 1), State: model.WorkerIdle})
			harness.jobs.active["org\x00"+name] = "job-" + name
		}
		if _, err := harness.controller.Step(context.Background()); err != nil {
			t.Fatal(err)
		}
		return harness.jobs.loadCount()
	}
	one, many := loads(1), loads(8)
	if one == 0 || one != many {
		t.Fatalf("catalog loads per Step: 1 worker = %d, 8 workers = %d; want equal and non-zero", one, many)
	}
}

func TestDurableActiveJobOverridesJobWritableIdleState(t *testing.T) {
	t.Parallel()
	harness := newHarness(t, model.ModeDisabled)
	harness.runtime.workers = []model.Worker{{ID: "idle", Name: "runner", PoolID: "org", RunnerID: 44, State: model.WorkerIdle}}
	harness.jobs.active["org\x00runner"] = "job-1"
	harness.scaleSets.MissingRunners[44] = true
	for range 2 {
		if _, err := harness.controller.Step(context.Background()); err != nil {
			t.Fatal(err)
		}
	}
	if !harness.runtime.hasWorker("idle") {
		t.Fatal("job-writable idle state overrode durable active-job evidence")
	}
	for _, call := range harness.scaleSets.SnapshotCalls() {
		if call.Operation == "runner-registration" && call.ScaleSetID == 44 {
			t.Fatal("active-job evidence was ignored in favor of a registration lookup")
		}
	}
}

func TestDrainRetainsIdleWorkerForAssignedJobUntilHookReportsBusy(t *testing.T) {
	t.Parallel()
	harness := newHarness(t, model.ModeDisabled)
	harness.runtime.workers = []model.Worker{{ID: "assigned", Name: "assigned", PoolID: "org", State: model.WorkerIdle}}
	harness.scaleSets.Stats["statistics:1"] = scaleset.Statistics{TotalAssignedJobs: 1}

	first, err := harness.controller.Step(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if !harness.runtime.hasWorker("assigned") || first.Observed.Pools[0].MaxCapacity != 0 || first.Observed.Pools[0].TotalAssignedJobs != 1 {
		t.Fatalf("first drain removed an assigned-but-not-yet-busy worker: %#v", first.Observed)
	}

	harness.runtime.mu.Lock()
	harness.runtime.workers[0].State = model.WorkerBusy
	harness.runtime.workers[0].JobID = "job-1"
	harness.runtime.mu.Unlock()
	second, err := harness.controller.Step(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if !harness.runtime.hasWorker("assigned") || len(second.Observed.Workers) != 1 || second.Observed.Workers[0].State != model.WorkerBusy {
		t.Fatalf("assigned worker was not preserved after becoming busy: %#v", second.Observed.Workers)
	}
}

func TestDrainWarningNeverTerminatesBusyWork(t *testing.T) {
	t.Parallel()
	harness := newHarness(t, model.ModeDisabled)
	harness.runtime.workers = []model.Worker{{ID: "busy", PoolID: "org", State: model.WorkerBusy, JobID: "job-1"}}
	started := harness.now.Add(-21 * time.Minute)
	if err := harness.store.SaveObserved(context.Background(), model.ObservedState{
		SchemaVersion: 1, Phase: model.PhaseDraining, DrainStartedAt: &started,
		Pools: []model.PoolObservation{{ID: "org", ScaleSetID: 1, ListenerID: "listener-org"}},
	}); err != nil {
		t.Fatal(err)
	}
	result, err := harness.controller.Step(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	assertProblemCode(t, result.Observed.Problems, "drain-warning")
	if !harness.runtime.hasWorker("busy") {
		t.Fatal("warning threshold terminated busy work")
	}
}

func TestGamingRacePreservesNewlyBusyWorkerAndDefersShutdown(t *testing.T) {
	t.Parallel()
	harness := newHarness(t, model.ModeGaming)
	harness.runtime.workers = []model.Worker{{ID: "racing", PoolID: "org", State: model.WorkerIdle}}
	harness.runtime.acquireOnRemove = "racing"
	harness.desktop.status.RunningWSLCount = 1
	first, err := harness.controller.Step(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if !harness.runtime.hasWorker("racing") || first.Observed.Pools[0].ZeroCapacityConfirmations != 1 {
		t.Fatalf("first quiescence observation removed worker: %#v", first.Observed)
	}
	result, err := harness.controller.Step(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if harness.desktop.stopCount() != 0 || harness.desktop.wslCount() != 0 {
		t.Fatal("gaming shutdown proceeded after worker acquired work")
	}
	worker := harness.runtime.snapshot()[0]
	if worker.State != model.WorkerBusy {
		t.Fatalf("worker state = %s", worker.State)
	}
	if result.Observed.Phase != model.PhaseDegraded {
		t.Fatalf("phase = %s", result.Observed.Phase)
	}
	assertProblemCode(t, result.Observed.Problems, "worker-became-busy")
	assertProblemCode(t, result.Observed.Problems, "gaming-active-race")
}

func TestReconcilerRestartUsesInventoryWithoutDuplicateWorker(t *testing.T) {
	t.Parallel()
	harness := newHarness(t, model.ModeEnabled)
	if _, err := harness.controller.Step(context.Background()); err != nil {
		t.Fatal(err)
	}
	second, err := NewReconciler(harness.controller.config, "test-version", harness.controller.deps)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := second.Step(context.Background()); err != nil {
		t.Fatal(err)
	}
	if got := harness.runtime.startCount(); got != 1 {
		t.Fatalf("restart created duplicate worker; starts = %d", got)
	}
	if got := len(harness.runtime.snapshot()); got != 1 {
		t.Fatalf("worker count = %d", got)
	}
}

func TestConcurrentStepsAreSerializedAndIdempotent(t *testing.T) {
	t.Parallel()
	harness := newHarness(t, model.ModeEnabled)
	var wg sync.WaitGroup
	errorsSeen := make(chan error, 16)
	for range 16 {
		wg.Go(func() {
			_, err := harness.controller.Step(context.Background())
			errorsSeen <- err
		})
	}
	wg.Wait()
	close(errorsSeen)
	for err := range errorsSeen {
		if err != nil {
			t.Fatal(err)
		}
	}
	if got := harness.runtime.startCount(); got != 1 {
		t.Fatalf("concurrent reconciliations started %d workers", got)
	}
}

func TestControlStatusAndCommittedShutdownInterruptLongPoll(t *testing.T) {
	t.Parallel()
	harness := newHarness(t, model.ModeEnabled)
	blocking := newFirstBlockingScaleSet(harness.scaleSets)
	harness.controller.deps.ScaleSets = blocking
	handler, err := NewControlHandler(harness.controller, 1234)
	if err != nil {
		t.Fatal(err)
	}
	stepDone := make(chan error, 1)
	go func() {
		_, stepErr := harness.controller.Step(context.Background())
		stepDone <- stepErr
	}()
	waitForSignal(t, blocking.entered, "listener poll did not begin")

	statusDone := make(chan control.Response, 1)
	go func() {
		statusDone <- handler.Handle(context.Background(), control.Request{
			SchemaVersion: control.SchemaVersion, RequestID: "status-while-polling", Operation: control.OperationStatus,
		})
	}()
	var statusResp control.Response
	select {
	case statusResp = <-statusDone:
		if !statusResp.OK {
			t.Fatalf("status response = %#v", statusResp)
		}
	case <-time.After(250 * time.Millisecond):
		t.Fatal("status was blocked by the listener poll")
	}

	request := control.Request{
		SchemaVersion: control.SchemaVersion, RequestID: "shutdown-while-polling", Operation: control.OperationShutdown,
		Shutdown: &control.ShutdownRequest{
			Reason: "test", ExpectedProcessID: 1234, ExpectedVersion: "test-version",
			ExpectedActiveJobCount: statusResp.Status.ActiveJobCount, ExpectedActiveWorkerCount: statusResp.Status.ActiveWorkerCount,
		},
	}
	if response := handler.Handle(context.Background(), request); !response.OK {
		t.Fatalf("shutdown response = %#v", response)
	}
	commitDone := make(chan struct{})
	go func() {
		handler.CommitShutdown(request.RequestID)
		close(commitDone)
	}()
	waitForSignal(t, commitDone, "accepted shutdown was blocked by the listener poll")
	select {
	case stepErr := <-stepDone:
		if !errors.Is(stepErr, errShutdownRequested) {
			t.Fatalf("step error = %v, want %v", stepErr, errShutdownRequested)
		}
	case <-time.After(500 * time.Millisecond):
		t.Fatal("accepted shutdown did not cancel the listener poll promptly")
	}
}

func TestDesiredChangeCancelsLongPollAndImmediatelyAdvertisesZero(t *testing.T) {
	t.Parallel()
	harness := newHarness(t, model.ModeEnabled)
	blocking := newFirstBlockingScaleSet(harness.scaleSets)
	harness.controller.deps.ScaleSets = blocking
	if err := harness.controller.setWatchIntervalForTest(5 * time.Millisecond); err != nil {
		t.Fatal(err)
	}
	done := make(chan ReconcileResult, 1)
	go func() {
		result, _ := harness.controller.Step(context.Background())
		done <- result
	}()
	waitForSignal(t, blocking.entered, "listener poll did not begin")
	if err := harness.store.SaveDesired(context.Background(), model.DesiredState{SchemaVersion: 1, Mode: model.ModeDisabled, UpdatedAt: harness.now}); err != nil {
		t.Fatal(err)
	}
	select {
	case result := <-done:
		if len(result.Observed.Pools) != 1 || !result.Observed.Pools[0].CapacityAcknowledged || result.Observed.Pools[0].MaxCapacity != 0 {
			t.Fatalf("observed pools = %#v", result.Observed.Pools)
		}
	case <-time.After(time.Second):
		t.Fatal("desired-state change did not interrupt and replace the long poll")
	}
	if got := blocking.capacitiesSnapshot(); fmt.Sprint(got) != "[3 0]" {
		t.Fatalf("advertised capacities = %v, want [3 0]", got)
	}
}

func TestDesiredChangeCancelsEnsureRetryBeforeAnyCapacityPoll(t *testing.T) {
	t.Parallel()
	harness := newHarness(t, model.ModeEnabled)
	blocking := newFirstBlockingEnsure(harness.scaleSets)
	harness.controller.deps.ScaleSets = blocking
	if err := harness.controller.setWatchIntervalForTest(5 * time.Millisecond); err != nil {
		t.Fatal(err)
	}
	done := make(chan ReconcileResult, 1)
	go func() {
		result, _ := harness.controller.Step(context.Background())
		done <- result
	}()
	waitForSignal(t, blocking.entered, "scale-set ensure did not begin")
	if err := harness.store.SaveDesired(context.Background(), model.DesiredState{SchemaVersion: 1, Mode: model.ModeDisabled, UpdatedAt: harness.now}); err != nil {
		t.Fatal(err)
	}
	select {
	case result := <-done:
		if len(result.Observed.Pools) != 1 || result.Observed.Pools[0].MaxCapacity != 0 || !result.Observed.Pools[0].CapacityAcknowledged {
			t.Fatalf("replacement step did not advertise zero: %#v", result.Observed.Pools)
		}
	case <-time.After(time.Second):
		t.Fatal("desired change did not cancel Ensure promptly")
	}
}

func TestDesiredChangeCancelsDockerDesktopStart(t *testing.T) {
	t.Parallel()
	harness := newHarness(t, model.ModeEnabled)
	desktop := newBlockingDesktop()
	harness.controller.deps.Desktop = desktop
	if err := harness.controller.setWatchIntervalForTest(5 * time.Millisecond); err != nil {
		t.Fatal(err)
	}
	done := make(chan ReconcileResult, 1)
	go func() {
		result, _ := harness.controller.Step(context.Background())
		done <- result
	}()
	waitForSignal(t, desktop.entered, "Docker Desktop start did not begin")
	if err := harness.store.SaveDesired(context.Background(), model.DesiredState{SchemaVersion: 1, Mode: model.ModeDisabled, UpdatedAt: harness.now}); err != nil {
		t.Fatal(err)
	}
	select {
	case result := <-done:
		if len(result.Observed.Pools) != 1 || result.Observed.Pools[0].MaxCapacity != 0 || !result.Observed.Pools[0].CapacityAcknowledged {
			t.Fatalf("replacement step did not advertise zero: %#v", result.Observed.Pools)
		}
	case <-time.After(time.Second):
		t.Fatal("desired change did not cancel Docker Desktop start promptly")
	}
}

func TestPowerChangeCancelsLongPollAndImmediatelyAdvertisesZero(t *testing.T) {
	t.Parallel()
	harness := newHarness(t, model.ModeEnabled)
	harness.controller.config.Power.Policy = config.PowerACOnly
	acSince := harness.now.Add(-time.Minute)
	if err := harness.store.SaveObserved(context.Background(), model.ObservedState{SchemaVersion: 1, PowerGate: model.PowerGateState{ACSince: &acSince}}); err != nil {
		t.Fatal(err)
	}
	power := &mutablePower{snapshot: model.PowerSnapshot{ACConnected: true, ObservedAt: harness.now}}
	harness.controller.deps.Power = power
	blocking := newFirstBlockingScaleSet(harness.scaleSets)
	harness.controller.deps.ScaleSets = blocking
	if err := harness.controller.setWatchIntervalForTest(5 * time.Millisecond); err != nil {
		t.Fatal(err)
	}
	done := make(chan ReconcileResult, 1)
	go func() {
		result, _ := harness.controller.Step(context.Background())
		done <- result
	}()
	waitForSignal(t, blocking.entered, "listener poll did not begin")
	power.set(false)
	select {
	case result := <-done:
		if len(result.Observed.Pools) != 1 || !result.Observed.Pools[0].CapacityAcknowledged || result.Observed.Pools[0].MaxCapacity != 0 {
			t.Fatalf("observed pools = %#v", result.Observed.Pools)
		}
	case <-time.After(time.Second):
		t.Fatal("power change did not interrupt and replace the long poll")
	}
	if got := blocking.capacitiesSnapshot(); fmt.Sprint(got) != "[3 0]" {
		t.Fatalf("advertised capacities = %v, want [3 0]", got)
	}
}

func TestFreshAdmissionAfterJITPreventsStartAfterDesiredChange(t *testing.T) {
	t.Parallel()
	harness := newHarness(t, model.ModeEnabled)
	flipping := &desiredFlippingScaleSet{Client: harness.scaleSets, store: harness.store, now: harness.now}
	harness.controller.deps.ScaleSets = flipping
	result, err := harness.controller.Step(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if harness.runtime.startCount() != 0 {
		t.Fatal("worker started from a stale pre-JIT desired-state snapshot")
	}
	if len(result.Observed.Pools) != 1 || !result.Observed.Pools[0].CapacityAcknowledged || result.Observed.Pools[0].MaxCapacity != 0 {
		t.Fatalf("observed pools = %#v", result.Observed.Pools)
	}
}

func TestDesiredFlipAfterAcquireServicesAssignedJobWhileCapacityStaysZero(t *testing.T) {
	t.Parallel()
	harness := newHarness(t, model.ModeEnabled)
	harness.scaleSets.Stats["statistics:1"] = scaleset.Statistics{TotalAssignedJobs: 1}
	flipping := &desiredFlippingScaleSet{Client: harness.scaleSets, store: harness.store, now: harness.now, flipAfter: 2}
	harness.controller.deps.ScaleSets = flipping

	result, err := harness.controller.Step(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if harness.runtime.startCount() != 1 || len(result.Observed.Workers) != 1 {
		t.Fatalf("acquired job was stranded after desired flip: starts=%d observed=%#v", harness.runtime.startCount(), result.Observed)
	}
	if !result.Observed.Pools[0].CapacityAcknowledged || result.Observed.Pools[0].MaxCapacity != 0 || result.Observed.Pools[0].DrainServiceCapacity != 3 {
		t.Fatalf("drain reopened capacity or lost service obligation: %#v", result.Observed.Pools[0])
	}
}

func TestResourceDerivedPlanAdmitsOnlySafeMultiWorkerSlots(t *testing.T) {
	t.Parallel()
	harness := newHarness(t, model.ModeEnabled)
	harness.controller.config.GitHub.Targets[0].WarmIdle = 3
	harness.controller.deps.Resources = staticResources{snapshot: model.ResourceSnapshot{
		TotalMemoryBytes: 64 << 30, AvailableMemoryBytes: 24 << 30, CPUUtilizationPercent: 10,
	}}
	result, err := harness.controller.Step(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if harness.runtime.startCount() != 1 || result.Observed.Pools[0].MaxCapacity != 1 {
		t.Fatalf("starts=%d pools=%#v, want one 8-GiB slot above the 25%% floor", harness.runtime.startCount(), result.Observed.Pools)
	}
}

func TestLowMemoryStepRetainsSatisfiedIdleWarmCapacity(t *testing.T) {
	t.Parallel()
	harness := newHarness(t, model.ModeEnabled)
	harness.runtime.workers = []model.Worker{{ID: "idle", Name: "idle", PoolID: "org", RunnerID: 41, State: model.WorkerIdle}}
	harness.controller.deps.Resources = staticResources{snapshot: model.ResourceSnapshot{
		TotalMemoryBytes: 64 << 30, AvailableMemoryBytes: 20 << 30, CPUUtilizationPercent: 10,
	}}

	result, err := harness.controller.Step(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if !harness.runtime.hasWorker("idle") || harness.runtime.startCount() != 0 {
		t.Fatalf("low-memory step changed satisfied worker inventory: %#v", harness.runtime.snapshot())
	}
	if result.Observed.Phase != model.PhaseReady || result.Observed.ResourceGate != (model.ResourceGateState{}) {
		t.Fatalf("low-memory observed gate = %#v phase=%s", result.Observed.ResourceGate, result.Observed.Phase)
	}
	if len(result.Observed.Pools) != 1 || result.Observed.Pools[0].MaxCapacity != 1 || result.Observed.Pools[0].DesiredWorkers != 1 {
		t.Fatalf("low-memory pool observation = %#v", result.Observed.Pools)
	}
}

func TestFreshAdmissionReservesExactMixedProfileMemory(t *testing.T) {
	t.Parallel()
	harness := newHarness(t, model.ModeEnabled)
	harness.controller.config.Resources.MaximumConcurrentWorkers = 2
	highMemory := config.ByteSize(24 << 30)
	codeql := harness.controller.config.GitHub.Targets[0]
	codeql.ID = "codeql"
	codeql.RunnerGroup = "ci-local-codeql"
	codeql.ScaleSetName = "codeql-ubuntu-24.04-x64"
	codeql.Priority = 10
	codeql.Resources.Worker = &config.WorkerOverrides{Memory: &highMemory, MemorySwap: &highMemory}
	harness.controller.config.GitHub.Targets = append(harness.controller.config.GitHub.Targets, codeql)
	harness.controller.deps.Resources = staticResources{snapshot: model.ResourceSnapshot{
		TotalMemoryBytes: 64 << 30, AvailableMemoryBytes: 48 << 30, CPUUtilizationPercent: 10,
	}}

	if _, err := harness.controller.Step(context.Background()); err != nil {
		t.Fatal(err)
	}
	requests := harness.runtime.startRequests()
	if len(requests) != 2 || requests[0].PoolID != "org" || requests[1].PoolID != "codeql" {
		t.Fatalf("start requests = %#v", requests)
	}
	if requests[0].Limits.Memory != config.ByteSize(8<<30) || requests[1].Limits.Memory != highMemory {
		t.Fatalf("mixed start limits = %#v", requests)
	}
}

func TestFreshAdmissionSkipsNewlyOversizedStartAndContinuesSmallerPool(t *testing.T) {
	t.Parallel()
	harness := newHarness(t, model.ModeEnabled)
	harness.controller.config.Resources.MaximumConcurrentWorkers = 3
	harness.controller.config.GitHub.Targets[0].Priority = 10
	highMemory := config.ByteSize(24 << 30)
	codeql := harness.controller.config.GitHub.Targets[0]
	codeql.ID = "codeql"
	codeql.RunnerGroup = "ci-local-codeql"
	codeql.ScaleSetName = "codeql-ubuntu-24.04-x64"
	codeql.WarmIdle = 2
	codeql.MaxCapacity = 2
	codeql.Priority = 0
	codeql.Resources.Worker = &config.WorkerOverrides{Memory: &highMemory, MemorySwap: &highMemory}
	harness.controller.config.GitHub.Targets = append(harness.controller.config.GitHub.Targets, codeql)
	initial := model.ResourceSnapshot{TotalMemoryBytes: 128 << 30, AvailableMemoryBytes: 88 << 30, CPUUtilizationPercent: 10}
	contracted := initial
	contracted.AvailableMemoryBytes = 72 << 30
	harness.controller.deps.Resources = &sequenceResources{snapshots: []model.ResourceSnapshot{
		initial, initial, initial, contracted,
	}}

	if _, err := harness.controller.Step(context.Background()); err != nil {
		t.Fatal(err)
	}
	requests := harness.runtime.startRequests()
	if len(requests) != 2 || requests[0].PoolID != "codeql" || requests[1].PoolID != "org" {
		t.Fatalf("start requests = %#v, want one CodeQL start followed by the smaller ordinary start", requests)
	}
}

func TestFreshAdmissionJitterBoundsImmediateReruns(t *testing.T) {
	t.Parallel()
	harness := newHarness(t, model.ModeEnabled)
	resources := &jitterResources{}
	harness.controller.deps.Resources = resources
	trace := &callTrace{}
	harness.controller.deps.ScaleSets = &tracingScaleSet{Client: harness.scaleSets, trace: trace}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	_, err := harness.controller.Step(ctx)
	if err != nil {
		t.Fatalf("Step error = %v, want the step to poll after bounded reruns", err)
	}
	if reads := resources.count(); reads > 10 {
		t.Fatalf("resource reads = %d, want at most 10: four inner steps and the post-poll plan", reads)
	}
	if harness.runtime.startCount() != 0 {
		t.Fatal("worker started although every fresh admission declined")
	}
	polled := false
	for _, entry := range trace.snapshot() {
		polled = polled || strings.HasPrefix(entry, "statistics:")
	}
	if !polled {
		t.Fatalf("scale-set operations = %v, want a statistics poll", trace.snapshot())
	}
	stored, loadErr := harness.store.LoadObserved(context.Background())
	if loadErr != nil || stored.HeartbeatAt.IsZero() {
		t.Fatalf("observed checkpoint = %#v, %v; want a persisted heartbeat", stored, loadErr)
	}
}

type jitterResources struct {
	mu    sync.Mutex
	reads int
}

func (m *jitterResources) Snapshot(context.Context) (model.ResourceSnapshot, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.reads++
	available := uint64(23 << 30)
	if m.reads%2 == 1 {
		available = 24 << 30
	}
	return model.ResourceSnapshot{
		TotalMemoryBytes: 64 << 30, AvailableMemoryBytes: available, CPUUtilizationPercent: 10 + float64(m.reads%100)/1000,
	}, nil
}

func (m *jitterResources) count() int {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.reads
}

func TestMemoryReservationSaturatesAndFailsClosed(t *testing.T) {
	t.Parallel()
	maximum := ^uint64(0)
	reserved := saturatingAddUint64(maximum-4, 8)
	if reserved != maximum {
		t.Fatalf("saturated reservation = %d, want %d", reserved, maximum)
	}
	if available := availableAfterMemoryReservation(maximum-1, reserved); available != 0 {
		t.Fatalf("available memory after saturated stale reservation = %d, want fail-closed zero", available)
	}
}

func TestPollFailurePreservesIdleWorkerUntilCapacityAcknowledged(t *testing.T) {
	t.Parallel()
	harness := newHarness(t, model.ModeDisabled)
	harness.runtime.workers = []model.Worker{{ID: "idle", PoolID: "org", State: model.WorkerIdle}}
	if err := harness.store.SaveObserved(context.Background(), model.ObservedState{
		SchemaVersion: 1, Pools: []model.PoolObservation{{
			ID: "org", ScaleSetID: 1, ListenerID: "listener-org", MaxCapacity: 1, CapacityAcknowledged: true,
		}},
	}); err != nil {
		t.Fatal(err)
	}
	pollErr := &scaleset.Error{Kind: scaleset.ErrorServer, Operation: "poll", StatusCode: 503}
	harness.scaleSets.Errors["statistics:1"] = pollErr
	if err := harness.controller.SetBackoffForTest(BackoffPolicy{Initial: time.Millisecond, Maximum: time.Millisecond, Multiplier: 1, MaxAttempts: 1}); err != nil {
		t.Fatal(err)
	}
	result, err := harness.controller.Step(context.Background())
	if !errors.Is(err, pollErr) {
		t.Fatalf("error = %v, want poll failure", err)
	}
	if !harness.runtime.hasWorker("idle") {
		t.Fatal("idle worker was removed without a current capacity acknowledgement")
	}
	if result.Observed.Pools[0].CapacityAcknowledged || result.Observed.Pools[0].MaxCapacity != 1 {
		t.Fatalf("poll failure was persisted as an acknowledgement: %#v", result.Observed.Pools[0])
	}
}

func TestPollFailurePreservesDockerAndWSLDuringGamingDrain(t *testing.T) {
	t.Parallel()
	harness := newHarness(t, model.ModeGaming)
	harness.desktop.status.RunningWSLCount = 1
	if err := harness.store.SaveObserved(context.Background(), model.ObservedState{
		SchemaVersion: 1, Pools: []model.PoolObservation{{
			ID: "org", ScaleSetID: 1, ListenerID: "listener-org", MaxCapacity: 1, CapacityAcknowledged: true,
		}},
	}); err != nil {
		t.Fatal(err)
	}
	pollErr := &scaleset.Error{Kind: scaleset.ErrorServer, Operation: "poll", StatusCode: 503}
	harness.scaleSets.Errors["statistics:1"] = pollErr
	if err := harness.controller.SetBackoffForTest(BackoffPolicy{Initial: time.Millisecond, Maximum: time.Millisecond, Multiplier: 1, MaxAttempts: 1}); err != nil {
		t.Fatal(err)
	}
	if _, err := harness.controller.Step(context.Background()); !errors.Is(err, pollErr) {
		t.Fatalf("error = %v, want poll failure", err)
	}
	if harness.desktop.stopCount() != 0 || harness.desktop.wslCount() != 0 {
		t.Fatal("Docker or WSL was shut down without every listener acknowledging zero capacity")
	}
}

func TestDeletedScaleSetIdentityIsRecreated(t *testing.T) {
	t.Parallel()
	harness := newHarness(t, model.ModeEnabled)
	if err := harness.store.SaveObserved(context.Background(), model.ObservedState{
		SchemaVersion: 1,
		Pools:         []model.PoolObservation{{ID: "org", ScaleSetID: 99, ListenerID: "deleted-listener"}},
	}); err != nil {
		t.Fatal(err)
	}
	harness.scaleSets.Errors["statistics:99"] = &scaleset.Error{Kind: scaleset.ErrorNotFound, StatusCode: 404, Operation: "statistics"}
	result, err := harness.controller.Step(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if got := result.Observed.Pools[0].ScaleSetID; got == 99 || got == 0 {
		t.Fatalf("scale set ID = %d, want recreated identity", got)
	}
}

func TestTransientScaleSetErrorUsesRetryPolicy(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		harness := newHarness(t, model.ModeEnabled)
		flaky := &flakyEnsure{Client: harness.scaleSets, remaining: 1}
		harness.controller.deps.ScaleSets = flaky
		policy := BackoffPolicy{
			Initial: time.Second, Maximum: 4 * time.Second, Multiplier: 2, MaxAttempts: 3,
			Jitter: func(base time.Duration, _ float64) time.Duration { return base },
		}
		if err := harness.controller.SetBackoffForTest(policy); err != nil {
			t.Fatal(err)
		}
		start := time.Now()
		if _, err := harness.controller.Step(context.Background()); err != nil {
			t.Fatal(err)
		}
		if flaky.attemptCount() != 2 {
			t.Fatalf("ensure attempts = %d", flaky.attemptCount())
		}
		if elapsed := time.Since(start); elapsed != time.Second {
			t.Fatalf("retry backoff elapsed = %s, want one 1s policy wait", elapsed)
		}
	})
}

func TestCorruptObservedStateQuarantinesAndAdvertisesZeroWithoutLifecycleMutation(t *testing.T) {
	t.Parallel()
	harness := newHarness(t, model.ModeEnabled)
	badStore := &corruptObservedStore{Store: harness.store}
	harness.controller.deps.State = badStore
	result, err := harness.controller.Step(context.Background())
	if err == nil || !badStore.quarantined {
		t.Fatalf("error=%v quarantined=%v", err, badStore.quarantined)
	}
	foundZero := false
	for _, call := range harness.scaleSets.SnapshotCalls() {
		if call.Operation == "statistics" && call.MaxCapacity == 0 {
			foundZero = true
		}
	}
	if !foundZero || len(result.Observed.Pools) != 1 || !result.Observed.Pools[0].CapacityAcknowledged || result.Observed.Pools[0].MaxCapacity != 0 {
		t.Fatalf("corrupt recovery did not prove zero capacity: result=%#v calls=%#v", result, harness.scaleSets.SnapshotCalls())
	}
	if result.CheckpointAgeValid {
		t.Fatal("quarantined corrupt checkpoint reported a freshness age")
	}
	if harness.runtime.startCount() != 0 || len(result.Plan.Start) != 0 || len(result.Plan.Remove) != 0 {
		t.Fatalf("corrupt recovery performed lifecycle mutation: %#v", result.Plan)
	}
}

func TestTransientObservedLoadDoesNotQuarantineOrDisableFleet(t *testing.T) {
	t.Parallel()
	harness := newHarness(t, model.ModeEnabled)
	badStore := &transientObservedStore{Store: harness.store}
	harness.controller.deps.State = badStore
	result, err := harness.controller.Step(context.Background())
	if err == nil {
		t.Fatal("expected transient observed load to surface as a retryable step error")
	}
	if badStore.quarantined {
		t.Fatal("transient observed load quarantined a valid checkpoint")
	}
	desired, err := harness.store.LoadDesired(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if desired.Mode != model.ModeEnabled {
		t.Fatalf("desired mode = %q, want enabled preserved across transient observed read", desired.Mode)
	}
	assertProblemCode(t, result.Observed.Problems, "observed-state-error")
}

func TestMissingDesiredStateDefaultsDisabled(t *testing.T) {
	t.Parallel()
	harness := newHarness(t, model.ModeDisabled)
	harness.store = statepkg.NewMemoryStore()
	harness.controller.deps.State = harness.store
	result, err := harness.controller.Step(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	desired, err := harness.store.LoadDesired(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if desired.Mode != model.ModeDisabled || result.Observed.Pools[0].MaxCapacity != 0 {
		t.Fatalf("desired = %#v observed = %#v", desired, result.Observed)
	}
}

func TestControllerLogsNeverContainJITConfiguration(t *testing.T) {
	t.Parallel()
	harness := newHarness(t, model.ModeEnabled)
	harness.scaleSets.JIT = scaleset.NewRunnerJITConfig([]byte("DO-NOT-LOG-THIS-JIT"), 101)
	logger := &testLogSink{}
	harness.controller.deps.Logs = logger
	if _, err := harness.controller.Step(context.Background()); err != nil {
		t.Fatal(err)
	}
	if strings.Contains(logger.String(), "DO-NOT-LOG-THIS-JIT") {
		t.Fatal("JIT configuration appeared in structured controller events")
	}
}

func TestPreStartFailureDeregistersJITButAmbiguousStartDoesNot(t *testing.T) {
	t.Parallel()
	for _, test := range []struct {
		name       string
		startError error
		wantRemove bool
	}{
		{name: "pre-start", startError: &WorkerStartError{Err: errors.New("create failed")}, wantRemove: true},
		{name: "ambiguous-after-start", startError: &WorkerStartError{Err: errors.New("stream response lost"), RunnerMayBeActive: true}, wantRemove: false},
	} {
		t.Run(test.name, func(t *testing.T) {
			t.Parallel()
			harness := newHarness(t, model.ModeEnabled)
			harness.runtime.startErr = test.startError
			if _, err := harness.controller.Step(context.Background()); err == nil {
				t.Fatal("expected worker start failure")
			}
			removed := false
			for _, call := range harness.scaleSets.SnapshotCalls() {
				removed = removed || call.Operation == "remove-runner"
			}
			if removed != test.wantRemove {
				t.Fatalf("runner removed=%t, want %t; calls=%#v", removed, test.wantRemove, harness.scaleSets.SnapshotCalls())
			}
		})
	}
}

type testEngineMemory struct {
	mu    sync.Mutex
	total uint64
	err   error
	calls int
}

func (p *testEngineMemory) EngineMemoryTotal(context.Context) (uint64, error) {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.calls++
	if p.err != nil {
		return 0, p.err
	}
	return p.total, nil
}

func (p *testEngineMemory) callCount() int {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.calls
}

func newProbeReconciler(t *testing.T, cfg config.Config, desktop *testDesktop, probe *testEngineMemory) *Reconciler {
	t.Helper()
	store := statepkg.NewMemoryStore()
	now := time.Date(2026, 7, 9, 20, 0, 0, 0, time.UTC)
	if err := store.SaveDesired(context.Background(), model.DesiredState{SchemaVersion: 1, Mode: model.ModeEnabled, UpdatedAt: now}); err != nil {
		t.Fatal(err)
	}
	controller, err := NewReconciler(cfg, "test-version", Dependencies{
		ScaleSets:    scaleset.NewFake(),
		Workers:      &testRuntime{},
		Desktop:      desktop,
		Power:        staticPower{snapshot: model.PowerSnapshot{ACConnected: true, ObservedAt: now}},
		Resources:    staticResources{snapshot: model.ResourceSnapshot{TotalMemoryBytes: 64 << 30, AvailableMemoryBytes: 64 << 30, CPUUtilizationPercent: 10}},
		State:        store,
		Jobs:         &testJobLookup{active: map[string]string{}},
		EngineMemory: probe,
	})
	if err != nil {
		t.Fatal(err)
	}
	return controller
}

func TestStepProbesEngineMemoryOncePerVMLifecycle(t *testing.T) {
	t.Parallel()
	desktop := &testDesktop{status: model.DesktopStatus{DesktopRunning: true, EngineReachable: true}}
	probe := &testEngineMemory{total: 8 << 30}
	cfg := validControllerConfig()
	cfg.Resources.WorkerMemoryBudget = config.ByteSize(36 << 30)
	controller := newProbeReconciler(t, cfg, desktop, probe)

	result, err := controller.Step(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if probe.callCount() != 1 {
		t.Fatalf("probe calls after first step = %d, want 1", probe.callCount())
	}
	if !hasProblem(result.Observed.Problems, "worker-memory-budget-exceeds-engine-memory", "") {
		t.Fatalf("problems = %#v, want budget cross-check clamp against the 8GiB probe", result.Observed.Problems)
	}

	if _, err := controller.Step(context.Background()); err != nil {
		t.Fatal(err)
	}
	if probe.callCount() != 1 {
		t.Fatalf("probe calls after second step = %d, want cached 1", probe.callCount())
	}

	desktop.mu.Lock()
	desktop.status = model.DesktopStatus{}
	desktop.startErr = errors.New("start blocked for the test")
	desktop.mu.Unlock()
	_, _ = controller.Step(context.Background())
	if probe.callCount() != 1 {
		t.Fatalf("probe calls while engine down = %d, want no probe", probe.callCount())
	}
	desktop.mu.Lock()
	desktop.startErr = nil
	desktop.mu.Unlock()
	if _, err := controller.Step(context.Background()); err != nil {
		t.Fatal(err)
	}
	if probe.callCount() != 2 {
		t.Fatalf("probe calls after engine recovery = %d, want re-probe 2", probe.callCount())
	}
}

func TestStepKeepsEngineMemoryProbeThroughUnknownDesktopStatus(t *testing.T) {
	t.Parallel()
	desktop := &testDesktop{status: model.DesktopStatus{DesktopRunning: true, EngineReachable: true}}
	probe := &testEngineMemory{total: 8 << 30}
	cfg := validControllerConfig()
	cfg.Resources.WorkerMemoryBudget = config.ByteSize(36 << 30)
	controller := newProbeReconciler(t, cfg, desktop, probe)

	if _, err := controller.Step(context.Background()); err != nil {
		t.Fatal(err)
	}
	if probe.callCount() != 1 {
		t.Fatalf("probe calls after first step = %d, want 1", probe.callCount())
	}

	desktop.mu.Lock()
	desktop.statusErr = errors.New("status query timed out for the test")
	desktop.mu.Unlock()
	_, _ = controller.Step(context.Background())
	if controller.engineMemoryTotal != 8<<30 {
		t.Fatalf("cached probe after unknown status = %d, want the 8GiB probe retained", controller.engineMemoryTotal)
	}

	desktop.mu.Lock()
	desktop.statusErr = nil
	desktop.mu.Unlock()
	probe.mu.Lock()
	probe.err = errors.New("re-probe blocked for the test")
	probe.mu.Unlock()
	if _, err := controller.Step(context.Background()); err != nil {
		t.Fatal(err)
	}
	if probe.callCount() != 1 {
		t.Fatalf("probe calls after recovery = %d, want the cached probe with no re-probe", probe.callCount())
	}
	if controller.engineMemoryTotal != 8<<30 {
		t.Fatalf("cached probe after recovery = %d, want the 8GiB probe retained", controller.engineMemoryTotal)
	}
}

func TestBudgetBasisStartBurstDoesNotDeflateFloorInput(t *testing.T) {
	t.Parallel()
	store := statepkg.NewMemoryStore()
	now := time.Date(2026, 7, 9, 20, 0, 0, 0, time.UTC)
	if err := store.SaveDesired(context.Background(), model.DesiredState{SchemaVersion: 1, Mode: model.ModeEnabled, UpdatedAt: now}); err != nil {
		t.Fatal(err)
	}
	runtime := &testRuntime{}
	desktop := &testDesktop{status: model.DesktopStatus{DesktopRunning: true, EngineReachable: true}}
	cfg := validControllerConfig()
	cfg.GitHub.Targets[0].WarmIdle = 3
	cfg.Resources.WorkerMemoryBudget = config.ByteSize(36 << 30)
	controller, err := NewReconciler(cfg, "test-version", Dependencies{
		ScaleSets:    scaleset.NewFake(),
		Workers:      runtime,
		Desktop:      desktop,
		Power:        staticPower{snapshot: model.PowerSnapshot{ACConnected: true, ObservedAt: now}},
		Resources:    staticResources{snapshot: model.ResourceSnapshot{TotalMemoryBytes: 64 << 30, AvailableMemoryBytes: 20 << 30, CPUUtilizationPercent: 10}},
		State:        store,
		Jobs:         &testJobLookup{active: map[string]string{}},
		EngineMemory: &testEngineMemory{total: 40 << 30},
	})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := controller.Step(context.Background()); err != nil {
		t.Fatal(err)
	}
	if got := len(runtime.startRequests()); got != 3 {
		t.Fatalf("start requests = %d, want the full 3-worker warm burst", got)
	}
}

func TestStepSkipsEngineMemoryProbeWithoutBudget(t *testing.T) {
	t.Parallel()
	desktop := &testDesktop{status: model.DesktopStatus{DesktopRunning: true, EngineReachable: true}}
	probe := &testEngineMemory{total: 8 << 30}
	controller := newProbeReconciler(t, validControllerConfig(), desktop, probe)

	if _, err := controller.Step(context.Background()); err != nil {
		t.Fatal(err)
	}
	if probe.callCount() != 0 {
		t.Fatalf("probe calls without a configured budget = %d, want 0", probe.callCount())
	}
}

type harness struct {
	controller *Reconciler
	store      *statepkg.MemoryStore
	runtime    *testRuntime
	desktop    *testDesktop
	scaleSets  *scaleset.Fake
	jobs       *testJobLookup
	now        time.Time
}

func TestObservedStateRecordsWhyTheControllerDrainsAndClearsItOnRecovery(t *testing.T) {
	t.Parallel()
	harness := newHarness(t, model.ModeEnabled)
	harness.runtime.workers = []model.Worker{
		{ID: "idle-1", Name: "runner-1", PoolID: "org", RunnerID: 41, State: model.WorkerIdle},
		{ID: "idle-2", Name: "runner-2", PoolID: "org", RunnerID: 42, State: model.WorkerIdle},
		{ID: "idle-3", Name: "runner-3", PoolID: "org", RunnerID: 43, State: model.WorkerIdle},
	}

	first, err := harness.controller.Step(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if first.Observed.Phase != model.PhaseDraining {
		t.Fatalf("phase = %s, want draining", first.Observed.Phase)
	}
	if first.Observed.QuiesceReason != model.QuiesceReasonExcessWorkers {
		t.Fatalf("quiesce reason = %q, want %q", first.Observed.QuiesceReason, model.QuiesceReasonExcessWorkers)
	}
	if first.Observed.DrainStartedAt == nil {
		t.Fatal("a drain that names its reason must also stamp when it started")
	}

	if _, err := harness.controller.Step(context.Background()); err != nil {
		t.Fatal(err)
	}
	third, err := harness.controller.Step(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if third.Observed.Phase != model.PhaseReady {
		t.Fatalf("phase = %s, want ready once the pool converged", third.Observed.Phase)
	}
	if third.Observed.QuiesceReason != "" {
		t.Fatalf("quiesce reason = %q, want it cleared once the controller is no longer draining", third.Observed.QuiesceReason)
	}
}

func TestObservedStateSeparatesAnOperatorDrainFromAConvergenceQuiesce(t *testing.T) {
	t.Parallel()
	harness := newHarness(t, model.ModeDisabled)
	harness.runtime.workers = []model.Worker{{ID: "idle", Name: "runner", PoolID: "org", RunnerID: 44, State: model.WorkerIdle}}

	result, err := harness.controller.Step(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if result.Observed.Phase != model.PhaseDraining {
		t.Fatalf("phase = %s, want draining", result.Observed.Phase)
	}
	if result.Observed.QuiesceReason != model.QuiesceReasonOperatorDisabled {
		t.Fatalf("quiesce reason = %q, want the operator-requested drain to be distinguishable", result.Observed.QuiesceReason)
	}
}

func newHarness(t *testing.T, mode model.Mode) *harness {
	t.Helper()
	store := statepkg.NewMemoryStore()
	now := time.Now().UTC()
	if err := store.SaveDesired(context.Background(), model.DesiredState{SchemaVersion: 1, Mode: mode, UpdatedAt: now}); err != nil {
		t.Fatal(err)
	}
	runtime := &testRuntime{}
	desktop := &testDesktop{status: model.DesktopStatus{DesktopRunning: true, EngineReachable: true}}
	scaleSets := scaleset.NewFake()
	jobs := &testJobLookup{active: map[string]string{}}
	controller, err := NewReconciler(validControllerConfig(), "test-version", Dependencies{
		ScaleSets: scaleSets,
		Workers:   runtime,
		Desktop:   desktop,
		Power:     staticPower{snapshot: model.PowerSnapshot{ACConnected: true, ObservedAt: now}},
		Resources: staticResources{snapshot: model.ResourceSnapshot{TotalMemoryBytes: 64 << 30, AvailableMemoryBytes: 64 << 30, CPUUtilizationPercent: 10}},
		State:     store,
		Jobs:      jobs,
	})
	if err != nil {
		t.Fatal(err)
	}
	return &harness{controller: controller, store: store, runtime: runtime, desktop: desktop, scaleSets: scaleSets, jobs: jobs, now: now}
}

type testJobLookup struct {
	mu     sync.Mutex
	active map[string]string
	err    error
	loads  int
}

func (l *testJobLookup) Load(context.Context) (jobindex.Catalog, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.loads++
	if l.err != nil {
		return jobindex.Catalog{}, l.err
	}
	catalog := jobindex.Catalog{SchemaVersion: jobindex.SchemaVersion}
	for key, jobID := range l.active {
		poolID, runnerName, _ := strings.Cut(key, "\x00")
		catalog.Records = append(catalog.Records, jobindex.Record{PoolID: poolID, RunnerName: runnerName, JobID: jobID, JobStartedAt: time.Unix(1, 0)})
	}
	return catalog, nil
}

func (l *testJobLookup) loadCount() int {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.loads
}

func validControllerConfig() config.Config {
	return config.Config{
		SchemaVersion: config.SupportedSchemaVersion,
		Host:          config.Host{ID: "melo-desk-001", RunnerNamePrefix: "melo-desk-001"},
		Controller: config.Controller{
			ReconcileInterval:    config.Duration{Duration: 5 * time.Second},
			ShutdownPollInterval: config.Duration{Duration: time.Second},
			LocalProbeTimeout:    config.Duration{Duration: 15 * time.Second},
			StartupTimeout:       config.Duration{Duration: 2 * time.Minute},
		},
		Release: config.Release{CompatibilityManifest: `C:\Users\runner\AppData\Local\ci-runner\release.json`},
		GitHub: config.GitHub{
			RequestTimeout: config.Duration{Duration: 70 * time.Second},
			Retry: config.Retry{
				Initial: config.Duration{Duration: time.Second}, Maximum: config.Duration{Duration: time.Minute},
				Multiplier: 2, JitterRatio: 0.2, MaxAttempts: 6,
			},
			Targets: []config.Target{{
				ID: "org", URL: "https://github.com/melodic-software", Scope: config.ScopeOrganization,
				ClientID: "Iv23liABCDEF1234", InstallationID: 12345, SecretID: "melodic-org-host", RunnerGroup: "ci-local-melo-desk-001",
				ScaleSetName: "melodic-ubuntu-24.04-x64", WarmIdle: 1, MaxCapacity: 3, Priority: 0,
			}},
		},
		Resources: config.Resources{
			MaximumConcurrentWorkers:  3,
			Worker:                    config.Worker{CPUs: 2, Memory: config.ByteSize(8 << 30), MemorySwap: config.ByteSize(8 << 30), PIDs: 4096},
			MinimumAvailableMemoryPct: 25, MemoryCapacityIncreaseMarginPct: 25, CPUBlockPercent: 75, CPUResumePercent: 60,
			CPUObservationWindow: config.Duration{Duration: time.Minute}, CPUHysteresisWindow: config.Duration{Duration: time.Minute},
		},
		Power: config.Power{Policy: config.PowerAlways, StableACWindow: config.Duration{Duration: 30 * time.Second}},
		Drain: config.Drain{
			WarningAfter:           config.Duration{Duration: 20 * time.Minute},
			IdleConfirmationWindow: config.Duration{Duration: 2 * time.Second},
		},
		DockerDesktop: config.DockerDesktop{StartTimeout: config.Duration{Duration: 2 * time.Minute}, StopTimeout: config.Duration{Duration: 2 * time.Minute}},
		WorkerImage:   config.WorkerImage{PullTimeout: config.Duration{Duration: 20 * time.Minute}},
		Logs: config.Logs{
			Docker:                    config.DockerLogs{Driver: "local", MaxSize: config.ByteSize(10 << 20), MaxFiles: 3},
			Controller:                config.LogClass{MaxFileSize: config.ByteSize(10 << 20), Retention: config.Duration{Duration: 14 * 24 * time.Hour}, TotalCap: config.ByteSize(512 << 20)},
			Diagnostics:               config.LogClass{MaxFileSize: config.ByteSize(100 << 20), Retention: config.Duration{Duration: 14 * 24 * time.Hour}, TotalCap: config.ByteSize(2 << 30)},
			RawDiagnosticMaxInput:     config.ByteSize(512 << 20),
			CleanupEvery:              config.Duration{Duration: 24 * time.Hour},
			WorkerFinalizationTimeout: config.Duration{Duration: 2 * time.Minute},
		},
		Paths: config.Paths{
			Secrets: `C:\Users\runner\AppData\Local\ci-runner\secrets`, State: `C:\Users\runner\AppData\Local\ci-runner\state`,
			Logs: `C:\Users\runner\AppData\Local\ci-runner\logs`, Diagnostics: `C:\Users\runner\AppData\Local\ci-runner\diagnostics`,
		},
	}
}

type testRuntime struct {
	mu              sync.Mutex
	workers         []model.Worker
	requests        []StartWorkerRequest
	starts          int
	lists           int
	listErr         error
	listErrAt       int
	listAfter       func()
	forced          []string
	acquireOnRemove string
	removeErr       error
	trace           *callTrace
	closed          bool
	startErr        error
}

func (r *testRuntime) List(ctx context.Context) ([]model.Worker, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	r.lists++
	if r.trace != nil {
		r.trace.add("workers:list")
	}
	if r.listAfter != nil {
		r.listAfter()
	}
	if r.listErr != nil && (r.listErrAt == 0 || r.lists == r.listErrAt) {
		return nil, r.listErr
	}
	result := append([]model.Worker(nil), r.workers...)
	for index := range result {
		if result[index].RunnerID == 0 {
			result[index].RunnerID = int64(index + 1000)
			r.workers[index].RunnerID = result[index].RunnerID
		}
	}
	return result, nil
}

func (r *testRuntime) Start(ctx context.Context, request StartWorkerRequest) (model.Worker, error) {
	if err := ctx.Err(); err != nil {
		return model.Worker{}, err
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	r.starts++
	r.requests = append(r.requests, request)
	if r.startErr != nil {
		return model.Worker{}, r.startErr
	}
	worker := model.Worker{ID: request.Name, Name: request.Name, PoolID: request.PoolID, RunnerID: request.JITConfig.RunnerID(), State: model.WorkerIdle}
	r.workers = append(r.workers, worker)
	if r.trace != nil {
		r.trace.add("start:" + request.PoolID)
	}
	return worker, nil
}

func (r *testRuntime) RemoveIfIdle(ctx context.Context, id string) (bool, error) {
	if err := ctx.Err(); err != nil {
		return false, err
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	for index := range r.workers {
		if r.workers[index].ID != id {
			continue
		}
		if r.removeErr != nil {
			return false, r.removeErr
		}
		if r.acquireOnRemove == id {
			r.workers[index].State = model.WorkerBusy
			r.workers[index].JobID = "raced-job"
			return false, nil
		}
		if r.workers[index].State == model.WorkerBusy {
			return false, nil
		}
		r.workers = append(r.workers[:index], r.workers[index+1:]...)
		if r.trace != nil {
			r.trace.add("remove:" + id)
		}
		return true, nil
	}
	return true, nil
}

func (r *testRuntime) ForceStop(_ context.Context, id string) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.forced = append(r.forced, id)
	for index := range r.workers {
		if r.workers[index].ID == id {
			r.workers = append(r.workers[:index], r.workers[index+1:]...)
			break
		}
	}
	return nil
}

func (r *testRuntime) Close() error {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.closed = true
	return nil
}

func (r *testRuntime) startCount() int { r.mu.Lock(); defer r.mu.Unlock(); return r.starts }
func (r *testRuntime) listCount() int  { r.mu.Lock(); defer r.mu.Unlock(); return r.lists }
func (r *testRuntime) startRequests() []StartWorkerRequest {
	r.mu.Lock()
	defer r.mu.Unlock()
	return append([]StartWorkerRequest(nil), r.requests...)
}
func (r *testRuntime) snapshot() []model.Worker {
	r.mu.Lock()
	defer r.mu.Unlock()
	return append([]model.Worker(nil), r.workers...)
}
func (r *testRuntime) hasWorker(id string) bool {
	for _, worker := range r.snapshot() {
		if worker.ID == id {
			return true
		}
	}
	return false
}
func (r *testRuntime) forceStops() []string {
	r.mu.Lock()
	defer r.mu.Unlock()
	return append([]string(nil), r.forced...)
}
func (r *testRuntime) closedValue() bool { r.mu.Lock(); defer r.mu.Unlock(); return r.closed }

type testDesktop struct {
	mu           sync.Mutex
	status       model.DesktopStatus
	statusErr    error
	startErr     error
	starts       int
	stops        int
	wslShutdowns int
	trace        *callTrace
}

func (d *testDesktop) Status(context.Context) (model.DesktopStatus, error) {
	d.mu.Lock()
	defer d.mu.Unlock()
	if d.statusErr != nil {
		return model.DesktopStatus{}, d.statusErr
	}
	return d.status, nil
}
func (d *testDesktop) Start(context.Context, time.Duration) error {
	d.mu.Lock()
	defer d.mu.Unlock()
	d.starts++
	if d.trace != nil {
		d.trace.add("desktop:start")
	}
	if d.startErr != nil {
		return d.startErr
	}
	d.status.DesktopRunning = true
	d.status.EngineReachable = true
	return nil
}
func (d *testDesktop) Stop(context.Context, time.Duration) error {
	d.mu.Lock()
	defer d.mu.Unlock()
	d.stops++
	d.status.DesktopRunning = false
	d.status.EngineReachable = false
	return nil
}
func (d *testDesktop) ShutdownAllWSL(context.Context) error {
	d.mu.Lock()
	defer d.mu.Unlock()
	d.wslShutdowns++
	d.status.RunningWSLCount = 0
	return nil
}
func (d *testDesktop) stopCount() int { d.mu.Lock(); defer d.mu.Unlock(); return d.stops }
func (d *testDesktop) wslCount() int  { d.mu.Lock(); defer d.mu.Unlock(); return d.wslShutdowns }
func (d *testDesktop) startCount() int {
	d.mu.Lock()
	defer d.mu.Unlock()
	return d.starts
}
func (d *testDesktop) setStartError(err error) {
	d.mu.Lock()
	defer d.mu.Unlock()
	d.startErr = err
}

type staticPower struct {
	snapshot model.PowerSnapshot
	err      error
}

func (m staticPower) Snapshot(context.Context) (model.PowerSnapshot, error) { return m.snapshot, m.err }

type countingPower struct {
	mu    sync.Mutex
	calls int
	err   error
}

func (p *countingPower) Snapshot(context.Context) (model.PowerSnapshot, error) {
	p.mu.Lock()
	p.calls++
	p.mu.Unlock()
	return model.PowerSnapshot{}, p.err
}
func (p *countingPower) callCount() int { p.mu.Lock(); defer p.mu.Unlock(); return p.calls }

func TestGenuinePollFailureRecordsStatisticsErrorWithUnderlyingCause(t *testing.T) {
	t.Parallel()
	harness := newHarness(t, model.ModeEnabled)
	logs := &testLogSink{}
	harness.controller.deps.Logs = logs
	harness.scaleSets.Errors["statistics:1"] = &scaleset.Error{
		Kind: scaleset.ErrorForbidden, StatusCode: 403, Operation: "statistics",
		Err: errors.New(`activity_id="act-123" github_request_id="req-xyz"`),
	}

	result, _ := harness.controller.Step(context.Background())

	assertProblemCode(t, result.Observed.Problems, "scale-set-statistics-error")
	if result.Observed.Phase != model.PhaseDegraded {
		t.Fatalf("genuine poll failure did not degrade the phase: %#v", result.Observed)
	}
	event, found := logs.find("scale-set-statistics-error")
	if !found {
		t.Fatalf("genuine poll failure was not logged: %s", logs)
	}
	if !strings.Contains(event.Message, "HTTP 403") {
		t.Fatalf("poll failure message dropped the classified status: %q", event.Message)
	}
	if !strings.Contains(event.Cause, "github_request_id") || !strings.Contains(event.Cause, "req-xyz") {
		t.Fatalf("poll failure log dropped the underlying GitHub detail: %q", event.Cause)
	}
}

func TestPollSupersededConsultsOnlyTheResultError(t *testing.T) {
	t.Parallel()
	if pollSuperseded(&scaleset.Error{Kind: scaleset.ErrorTransport, Operation: "statistics", Err: errors.New("connection reset")}) {
		t.Fatal("a genuine scale-set failure was classified as a benign supersession")
	}
	if !pollSuperseded(context.Canceled) {
		t.Fatal("a canceled in-flight poll was not classified as a supersession")
	}
	if !pollSuperseded(fmt.Errorf("poll: %w", context.Canceled)) {
		t.Fatal("a wrapped cancellation was not classified as a supersession")
	}
}

type delayedScaleSet struct {
	scaleset.Client
	mu    sync.Mutex
	calls int
	delay time.Duration
}

func (s *delayedScaleSet) Statistics(ctx context.Context, identity scaleset.Identity, maximum int) (scaleset.Statistics, error) {
	s.mu.Lock()
	s.calls++
	s.mu.Unlock()
	timer := time.NewTimer(s.delay)
	defer timer.Stop()
	select {
	case <-ctx.Done():
		return scaleset.Statistics{}, ctx.Err()
	case <-timer.C:
		return s.Client.Statistics(ctx, identity, maximum)
	}
}
func (s *delayedScaleSet) callCount() int { s.mu.Lock(); defer s.mu.Unlock(); return s.calls }

type staticResources struct {
	snapshot model.ResourceSnapshot
	err      error
}

func (m staticResources) Snapshot(context.Context) (model.ResourceSnapshot, error) {
	return m.snapshot, m.err
}

type slowResources struct {
	ResourceMonitor
	delay time.Duration
}

func (m slowResources) Snapshot(ctx context.Context) (model.ResourceSnapshot, error) {
	time.Sleep(m.delay)
	return m.ResourceMonitor.Snapshot(ctx)
}

type sequenceResources struct {
	mu        sync.Mutex
	snapshots []model.ResourceSnapshot
	next      int
}

func (m *sequenceResources) Snapshot(context.Context) (model.ResourceSnapshot, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if len(m.snapshots) == 0 {
		return model.ResourceSnapshot{}, errors.New("test resource sequence is empty")
	}
	index := m.next
	if index >= len(m.snapshots) {
		index = len(m.snapshots) - 1
	} else {
		m.next++
	}
	return m.snapshots[index], nil
}

type callTrace struct {
	mu      sync.Mutex
	entries []string
}

func (t *callTrace) add(value string) {
	t.mu.Lock()
	defer t.mu.Unlock()
	t.entries = append(t.entries, value)
}
func (t *callTrace) snapshot() []string {
	t.mu.Lock()
	defer t.mu.Unlock()
	return append([]string(nil), t.entries...)
}

type tracingScaleSet struct {
	scaleset.Client
	trace *callTrace
}

func (s *tracingScaleSet) Statistics(ctx context.Context, identity scaleset.Identity, max int) (scaleset.Statistics, error) {
	s.trace.add(fmt.Sprintf("statistics:%d", max))
	return s.Client.Statistics(ctx, identity, max)
}
func (s *tracingScaleSet) RemoveRunner(ctx context.Context, poolID string, runnerID int64) error {
	s.trace.add(fmt.Sprintf("deregister:%s:%d", poolID, runnerID))
	return s.Client.RemoveRunner(ctx, poolID, runnerID)
}

type runnerRemovalFailureClient struct {
	scaleset.Client
	failRunnerID int64
	err          error
}

func (s *runnerRemovalFailureClient) RemoveRunner(ctx context.Context, poolID string, runnerID int64) error {
	if runnerID == s.failRunnerID {
		return s.err
	}
	return s.Client.RemoveRunner(ctx, poolID, runnerID)
}

type flakyEnsure struct {
	scaleset.Client
	mu        sync.Mutex
	remaining int
	attempts  int
}

func (s *flakyEnsure) Ensure(ctx context.Context, definition scaleset.Definition, previous *scaleset.Identity) (scaleset.Identity, error) {
	s.mu.Lock()
	s.attempts++
	shouldFail := s.remaining > 0
	if shouldFail {
		s.remaining--
	}
	s.mu.Unlock()
	if shouldFail {
		return scaleset.Identity{}, &scaleset.Error{Kind: scaleset.ErrorRateLimited, StatusCode: 429, RetryAfterSeconds: 1}
	}
	return s.Client.Ensure(ctx, definition, previous)
}
func (s *flakyEnsure) attemptCount() int { s.mu.Lock(); defer s.mu.Unlock(); return s.attempts }

type firstBlockingScaleSet struct {
	scaleset.Client
	entered    chan struct{}
	once       sync.Once
	mu         sync.Mutex
	calls      int
	capacities []int
}

type firstBlockingEnsure struct {
	scaleset.Client
	entered chan struct{}
	mu      sync.Mutex
	calls   int
}

func newFirstBlockingEnsure(client scaleset.Client) *firstBlockingEnsure {
	return &firstBlockingEnsure{Client: client, entered: make(chan struct{})}
}

func (s *firstBlockingEnsure) Ensure(ctx context.Context, definition scaleset.Definition, previous *scaleset.Identity) (scaleset.Identity, error) {
	s.mu.Lock()
	s.calls++
	call := s.calls
	if call == 1 {
		close(s.entered)
	}
	s.mu.Unlock()
	if call == 1 {
		<-ctx.Done()
		return scaleset.Identity{}, ctx.Err()
	}
	return s.Client.Ensure(ctx, definition, previous)
}

func newFirstBlockingScaleSet(client scaleset.Client) *firstBlockingScaleSet {
	return &firstBlockingScaleSet{Client: client, entered: make(chan struct{})}
}

func (s *firstBlockingScaleSet) Statistics(ctx context.Context, identity scaleset.Identity, max int) (scaleset.Statistics, error) {
	s.mu.Lock()
	s.calls++
	call := s.calls
	s.capacities = append(s.capacities, max)
	s.mu.Unlock()
	if call == 1 {
		s.once.Do(func() { close(s.entered) })
		<-ctx.Done()
		return scaleset.Statistics{}, ctx.Err()
	}
	return s.Client.Statistics(ctx, identity, max)
}

func (s *firstBlockingScaleSet) capacitiesSnapshot() []int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return append([]int(nil), s.capacities...)
}

type mutablePower struct {
	mu       sync.Mutex
	snapshot model.PowerSnapshot
}

type blockingDesktop struct {
	mu      sync.Mutex
	status  model.DesktopStatus
	entered chan struct{}
	once    sync.Once
}

func newBlockingDesktop() *blockingDesktop {
	return &blockingDesktop{entered: make(chan struct{})}
}

func (d *blockingDesktop) Status(context.Context) (model.DesktopStatus, error) {
	d.mu.Lock()
	defer d.mu.Unlock()
	return d.status, nil
}

func (d *blockingDesktop) Start(ctx context.Context, _ time.Duration) error {
	d.once.Do(func() { close(d.entered) })
	<-ctx.Done()
	return ctx.Err()
}

func (d *blockingDesktop) Stop(context.Context, time.Duration) error { return nil }
func (d *blockingDesktop) ShutdownAllWSL(context.Context) error      { return nil }

func (p *mutablePower) Snapshot(context.Context) (model.PowerSnapshot, error) {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.snapshot, nil
}

func (p *mutablePower) set(connected bool) {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.snapshot.ACConnected = connected
}

type desiredFlippingScaleSet struct {
	scaleset.Client
	store     StateStore
	now       time.Time
	once      sync.Once
	flipAfter int
	jitCalls  int
}

func (s *desiredFlippingScaleSet) CreateJITConfig(ctx context.Context, identity scaleset.Identity, runnerName string) (scaleset.JITConfig, error) {
	s.jitCalls++
	flipAfter := s.flipAfter
	if flipAfter <= 0 {
		flipAfter = 1
	}
	jit, err := s.Client.CreateJITConfig(ctx, identity, runnerName)
	if err != nil {
		return jit, err
	}
	if s.jitCalls >= flipAfter {
		var saveErr error
		s.once.Do(func() {
			saveErr = s.store.SaveDesired(context.Background(), model.DesiredState{SchemaVersion: 1, Mode: model.ModeDisabled, UpdatedAt: s.now})
		})
		return jit, saveErr
	}
	return jit, nil
}

func waitForSignal(t *testing.T, signal <-chan struct{}, message string) {
	t.Helper()
	select {
	case <-signal:
	case <-time.After(time.Second):
		t.Fatal(message)
	}
}

func requireStepStopped(t *testing.T, err error) {
	t.Helper()
	if err != nil && !errors.Is(err, context.Canceled) {
		t.Fatalf("canceled step returned %v, want nil or context.Canceled", err)
	}
}

type corruptObservedStore struct {
	statepkg.Store
	quarantined bool
}

func (*corruptObservedStore) LoadObserved(context.Context) (model.ObservedState, error) {
	return model.ObservedState{}, fmt.Errorf("%w: decode observed.json: invalid character", statepkg.ErrCorruptObserved)
}

func (s *corruptObservedStore) QuarantineObserved(context.Context) error {
	s.quarantined = true
	return nil
}

type transientObservedStore struct {
	statepkg.Store
	quarantined bool
}

func (*transientObservedStore) LoadObserved(context.Context) (model.ObservedState, error) {
	return model.ObservedState{}, fmt.Errorf("lock state: %w", errors.New("sharing violation"))
}

func (s *transientObservedStore) QuarantineObserved(context.Context) error {
	s.quarantined = true
	return nil
}

type testLogSink struct {
	mu            sync.Mutex
	events        []LogEvent
	contexts      []context.Context
	contextErrors []error
	deadlines     []bool
}

func (s *testLogSink) Write(ctx context.Context, event LogEvent) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.events = append(s.events, event)
	s.contexts = append(s.contexts, ctx)
	s.contextErrors = append(s.contextErrors, ctx.Err())
	_, hasDeadline := ctx.Deadline()
	s.deadlines = append(s.deadlines, hasDeadline)
	return nil
}

func TestWriteLogDetachesCancellationAndPreservesValues(t *testing.T) {
	harness := newHarness(t, model.ModeEnabled)
	logs := &testLogSink{}
	harness.controller.deps.Logs = logs
	type traceKey struct{}
	ctx, cancel := context.WithCancel(context.WithValue(context.Background(), traceKey{}, "trace-123"))
	cancel()

	harness.controller.writeLog(ctx, LogEvent{Code: "cancellation-diagnostic"})

	logs.mu.Lock()
	defer logs.mu.Unlock()
	if len(logs.contexts) != 1 {
		t.Fatalf("log contexts = %d, want 1", len(logs.contexts))
	}
	if err := logs.contextErrors[0]; err != nil {
		t.Fatalf("diagnostic context was canceled during the sink call: %v", err)
	}
	if !logs.deadlines[0] {
		t.Fatal("diagnostic context has no bounded write deadline")
	}
	if got := logs.contexts[0].Value(traceKey{}); got != "trace-123" {
		t.Fatalf("diagnostic context value = %v, want trace-123", got)
	}
}
func (s *testLogSink) String() string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return fmt.Sprintf("%#v", s.events)
}

func indexOf(values []string, target string) int {
	for index, value := range values {
		if value == target {
			return index
		}
	}
	return -1
}

func assertProblemCode(t *testing.T, problems []model.Problem, code string) {
	t.Helper()
	for _, problem := range problems {
		if problem.Code == code {
			return
		}
	}
	t.Fatalf("problem %q not found in %#v", code, problems)
}

// TestStepPersistsObservedProblemsWhenTheCycleIsCancelled pins that the degraded phase and problem
// record still land when the cycle context is cancelled mid-write.
func TestStepPersistsObservedProblemsWhenTheCycleIsCancelled(t *testing.T) {
	t.Parallel()
	harness := newHarness(t, model.ModeEnabled)
	harness.runtime.listErr = errors.New("managed worker inventory unavailable")
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	probe := &cancellingStateStore{StateStore: harness.store, cancelCycle: cancel}
	harness.controller.deps.State = probe

	if _, err := harness.controller.Step(ctx); !errors.Is(err, context.Canceled) {
		t.Fatalf("step error = %v, want context.Canceled", err)
	}

	attempted, attached := probe.observedSaves()
	if attempted == 0 {
		t.Fatal("no observed-state write was attempted")
	}
	if attached > 0 {
		t.Errorf("%d of %d observed-state writes ran on the cancelled cycle context, want 0", attached, attempted)
	}
	stored, err := harness.store.LoadObserved(context.Background())
	if err != nil {
		t.Fatalf("load persisted observed state: %v", err)
	}
	if stored.Phase != model.PhaseDegraded {
		t.Errorf("persisted phase = %q, want %q", stored.Phase, model.PhaseDegraded)
	}
	assertProblemCode(t, stored.Problems, "worker-inventory-error")
}

// TestPersistObservedDetachesFromCancellationButStaysBounded pins both halves: detached, so a
// cancelled cycle cannot lose the record; bounded, so a wedged state lock cannot hold the Step.
func TestPersistObservedDetachesFromCancellationButStaysBounded(t *testing.T) {
	t.Parallel()
	harness := newHarness(t, model.ModeEnabled)
	deadlines := &deadlineRecordingStateStore{StateStore: harness.store}
	harness.controller.deps.State = deadlines
	ctx, cancel := context.WithCancel(context.Background())
	cancel()

	observed := model.ObservedState{
		SchemaVersion: 1, Phase: model.PhaseDegraded, HeartbeatAt: harness.now,
		Problems: []model.Problem{{Code: "worker-inventory-error", Message: "managed-worker inventory failed", Retryable: true, At: harness.now}},
	}
	if err := harness.controller.persistObserved(ctx, observed); err != nil {
		t.Fatalf("persist observed on a cancelled cycle context: %v", err)
	}
	stored, err := harness.store.LoadObserved(context.Background())
	if err != nil {
		t.Fatalf("load persisted observed state: %v", err)
	}
	if stored.Phase != model.PhaseDegraded {
		t.Errorf("persisted phase = %q, want %q", stored.Phase, model.PhaseDegraded)
	}

	deadline, ok := deadlines.lastDeadline()
	if !ok {
		t.Fatal("observed write ran on a context with no deadline; a wedged state lock would block the cycle indefinitely")
	}
	if remaining := time.Until(deadline); remaining <= 0 || remaining > ObservedPersistTimeout {
		t.Errorf("observed write deadline is %s away, want within (0, %s]", remaining, ObservedPersistTimeout)
	}
}

type deadlineRecordingStateStore struct {
	StateStore

	mu       sync.Mutex
	deadline time.Time
	hasValue bool
}

func (s *deadlineRecordingStateStore) SaveObserved(ctx context.Context, observed model.ObservedState) error {
	deadline, ok := ctx.Deadline()
	s.mu.Lock()
	s.deadline, s.hasValue = deadline, ok
	s.mu.Unlock()
	return s.StateStore.SaveObserved(ctx, observed)
}

func (s *deadlineRecordingStateStore) lastDeadline() (time.Time, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.deadline, s.hasValue
}

type cancellingStateStore struct {
	StateStore
	cancelCycle context.CancelFunc

	mu        sync.Mutex
	attempted int
	attached  int
}

func (s *cancellingStateStore) SaveObserved(ctx context.Context, observed model.ObservedState) error {
	s.cancelCycle()
	s.mu.Lock()
	s.attempted++
	if ctx.Err() != nil {
		s.attached++
	}
	s.mu.Unlock()
	return s.StateStore.SaveObserved(ctx, observed)
}

func (s *cancellingStateStore) observedSaves() (attempted, attached int) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.attempted, s.attached
}

type snapshotTrackingRuntime struct {
	*testRuntime
	mu            sync.Mutex
	fullLists     int
	snapshotLists int
}

func (r *snapshotTrackingRuntime) List(ctx context.Context) ([]model.Worker, error) {
	r.mu.Lock()
	r.fullLists++
	r.mu.Unlock()
	return r.testRuntime.List(ctx)
}

func (r *snapshotTrackingRuntime) ListSnapshot(ctx context.Context) ([]model.Worker, error) {
	r.mu.Lock()
	r.snapshotLists++
	r.mu.Unlock()
	return r.testRuntime.List(ctx)
}

func (r *snapshotTrackingRuntime) counts() (full, snapshots int) {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.fullLists, r.snapshotLists
}

type delayedStatisticsScaleSets struct {
	ScaleSetClient
	delay time.Duration
}

func (s delayedStatisticsScaleSets) Statistics(ctx context.Context, identity scaleset.Identity, advertisedCapacity int) (scaleset.Statistics, error) {
	timer := time.NewTimer(s.delay)
	defer timer.Stop()
	select {
	case <-ctx.Done():
		return scaleset.Statistics{}, ctx.Err()
	case <-timer.C:
	}
	return s.ScaleSetClient.Statistics(ctx, identity, advertisedCapacity)
}

func TestPollCadenceAndRefreshesUseListSnapshotInsteadOfFullList(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		harness := newHarness(t, model.ModeEnabled)
		tracker := &snapshotTrackingRuntime{testRuntime: harness.runtime}
		harness.controller.deps.Workers = tracker
		harness.controller.deps.ScaleSets = delayedStatisticsScaleSets{
			ScaleSetClient: harness.scaleSets,
			delay:          2*harness.controller.config.Controller.ReconcileInterval.Duration + time.Second,
		}

		if _, err := harness.controller.Step(context.Background()); err != nil {
			t.Fatalf("Step error = %v", err)
		}
		fullLists, snapshotLists := tracker.counts()
		if fullLists != 1 {
			t.Fatalf("full List calls = %d, want 1 (step start only)", fullLists)
		}
		if snapshotLists < 3 {
			t.Fatalf("ListSnapshot calls = %d, want at least 3 (poll cadence ticks + post-poll/final refreshes)", snapshotLists)
		}
	})
}

type cancellingDesiredStore struct {
	statepkg.Store
	cancel context.CancelFunc
}

func (s cancellingDesiredStore) LoadDesired(ctx context.Context) (model.DesiredState, error) {
	s.cancel()
	return model.DesiredState{}, ctx.Err()
}

type cancellingPower struct {
	cancel context.CancelFunc
}

func (p cancellingPower) Snapshot(ctx context.Context) (model.PowerSnapshot, error) {
	p.cancel()
	return model.PowerSnapshot{}, ctx.Err()
}

func TestWatchSafetyInputsIgnoresWatchCancellationDuringProbes(t *testing.T) {
	t.Parallel()
	cases := []struct {
		name      string
		powerMode config.PowerPolicy
		failPower bool
	}{
		{name: "load-desired-canceled", powerMode: config.PowerAlways, failPower: false},
		{name: "power-snapshot-canceled", powerMode: config.PowerACOnly, failPower: true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			synctest.Test(t, func(t *testing.T) {
				harness := newHarness(t, model.ModeEnabled)
				harness.controller.config.Power.Policy = tc.powerMode
				watchCtx, stopWatch := context.WithCancel(context.Background())
				defer stopWatch()
				stepCtx, cancelStep := context.WithCancelCause(context.Background())
				defer cancelStep(nil)

				if tc.failPower {
					harness.controller.deps.Power = cancellingPower{cancel: stopWatch}
				} else {
					harness.controller.deps.State = cancellingDesiredStore{Store: harness.store, cancel: stopWatch}
				}

				done := make(chan struct{})
				go func() {
					defer close(done)
					harness.controller.watchSafetyInputs(
						watchCtx,
						model.DesiredState{SchemaVersion: 1, Mode: model.ModeEnabled},
						model.PowerSnapshot{ACConnected: true},
						cancelStep,
						false,
					)
				}()
				<-done
				if cause := context.Cause(stepCtx); cause != nil {
					t.Fatalf("step context canceled with %v, want nil when watch context stops during probe", cause)
				}
			})
		})
	}
}
