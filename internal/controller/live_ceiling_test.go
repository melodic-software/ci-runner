package controller

import (
	"errors"
	"testing"

	"github.com/melodic-software/ci-runner/internal/model"
	"github.com/melodic-software/ci-runner/internal/scaleset"
)

func TestLiveCeilingFundsGrowthFromLastPoll(t *testing.T) {
	t.Parallel()
	for _, held := range []int{0, 1} {
		h := prepareDrainOffer(t, 1-held, 1-held, held, true)
		fault := errors.New("store unavailable")
		h.controller.deps.State = &interruptedObservation{StateStore: h.store, permanent: true, fault: fault}
		first, err := h.controller.Step(t.Context())
		if !errors.Is(err, fault) || !first.Observed.Pools[0].CapacityAcknowledged || first.Observed.Pools[0].MaxCapacity != held {
			t.Fatalf("initial offer=%d err=%v pools=%+v", held, err, first.Observed.Pools)
		}
		h.controller.deps.Resources = &mutableResources{snapshot: model.ResourceSnapshot{
			TotalMemoryBytes: 64 << 30, AvailableMemoryBytes: 25 << 30, CPUUtilizationPercent: 10,
		}}
		if err := h.store.SaveDesired(t.Context(), model.DesiredState{SchemaVersion: 1, Mode: model.ModeEnabled}); err != nil {
			t.Fatal(err)
		}
		step, err := h.controller.Step(t.Context())
		if !errors.Is(err, fault) || !step.Observed.Pools[0].CapacityAcknowledged || step.Observed.Pools[0].MaxCapacity != held {
			t.Fatalf("held=%d err=%v pools=%+v", held, err, step.Observed.Pools)
		}
	}
}

func TestLiveCeilingRetainsListenerWithoutAnySavedObservation(t *testing.T) {
	t.Parallel()
	h := newHarness(t, model.ModeDisabled)
	h.runtime.workers = []model.Worker{{ID: "idle", Name: "runner", PoolID: "org", RunnerID: 44, State: model.WorkerIdle}}
	fault := errors.New("observation store unavailable")
	h.controller.deps.State = &interruptedObservation{StateStore: h.store, permanent: true, fault: fault}
	var listener string
	for _, want := range []int{1, 2} {
		step, err := h.controller.Step(t.Context())
		if !errors.Is(err, fault) || len(step.Observed.Pools) != 1 {
			t.Fatalf("poll %d: %v pools=%+v", want, err, step.Observed.Pools)
		}
		pool := step.Observed.Pools[0]
		if want == 1 {
			listener = pool.ListenerID
		}
		if listener == "" || pool.ListenerID != listener || !pool.CapacityAcknowledged || pool.MaxCapacity != 0 ||
			pool.ZeroCapacityConfirmations != want || h.runtime.hasWorker("idle") != (want == 1) {
			t.Fatalf("poll %d: first listener=%q pool=%+v idle=%t", want, listener, pool, h.runtime.hasWorker("idle"))
		}
	}
}

func TestLiveCeilingFailedEnsureAfterZeroAllowsHealthyPeer(t *testing.T) {
	t.Parallel()
	h := competingPools(t)
	ctx := t.Context()
	if err := h.store.SaveDesired(ctx, model.DesiredState{SchemaVersion: 1, Mode: model.ModeDisabled}); err != nil {
		t.Fatal(err)
	}
	initial, err := h.controller.Step(ctx)
	if err != nil || len(initial.Observed.Pools) != 2 {
		t.Fatalf("initial poll: %v pools=%+v", err, initial.Observed.Pools)
	}
	for _, pool := range initial.Observed.Pools {
		if !pool.CapacityAcknowledged || pool.MaxCapacity != 0 {
			t.Fatalf("expected a confirmed zero: %+v", pool)
		}
	}
	fault := &scaleset.Error{Kind: scaleset.ErrorForbidden, Operation: "ensure", StatusCode: 403}
	h.scaleSets.Errors["ensure:org"] = fault
	if _, err := h.controller.Step(ctx); !errors.Is(err, fault) {
		t.Fatalf("failed ensure while disabled: %v", err)
	}
	if err := h.store.SaveDesired(ctx, model.DesiredState{SchemaVersion: 1, Mode: model.ModeEnabled}); err != nil {
		t.Fatal(err)
	}
	step, err := h.controller.Step(ctx)
	if !errors.Is(err, fault) || len(step.Observed.Pools) != 2 {
		t.Fatalf("reenable: %v pools=%+v", err, step.Observed.Pools)
	}
	offline, healthy := step.Observed.Pools[0], step.Observed.Pools[1]
	if offline.CapacityAcknowledged || offline.MaxCapacity != 0 || !healthy.CapacityAcknowledged || healthy.MaxCapacity != 2 {
		t.Fatalf("failed ensure blocked healthy peer: %+v", step.Observed.Pools)
	}
}

func TestLiveCeilingLostClosePreservesConfirmedPrePollStarts(t *testing.T) {
	t.Parallel()
	h := newHarness(t, model.ModeEnabled)
	ctx := t.Context()
	h.controller.config.GitHub.Targets[0].WarmIdle = 0
	h.scaleSets.Stats["statistics:1"] = scaleset.Statistics{TotalAssignedJobs: 2}
	store := &lostPollSave{StateStore: h.store, Client: h.scaleSets, fault: errors.New("lost closing save")}
	h.controller.deps.State, h.controller.deps.ScaleSets = store, store
	first, err := h.controller.Step(ctx)
	if !errors.Is(err, store.fault) || store.lost != 2 || h.runtime.startCount() != 2 ||
		!first.Observed.Pools[0].CapacityAcknowledged || first.Observed.Pools[0].MaxCapacity != 3 {
		t.Fatalf("first poll: %v lost=%d starts=%d pools=%+v", err, store.lost, h.runtime.startCount(), first.Observed.Pools)
	}
	h.runtime.workers = nil
	probe := &launchObserver{Client: h.scaleSets, h: h}
	h.controller.deps.State, h.controller.deps.ScaleSets = h.store, probe
	if _, err := h.controller.Step(ctx); err != nil || probe.polls != 1 || probe.offer != 3 || probe.starts != 4 || h.runtime.startCount() != 4 {
		t.Fatalf("second poll: %v polls=%d offer=%d starts before=%d total=%d", err, probe.polls, probe.offer, probe.starts, h.runtime.startCount())
	}
}
