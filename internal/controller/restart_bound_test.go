package controller

import (
	"errors"
	"fmt"
	"reflect"
	"testing"

	"github.com/melodic-software/ci-runner/internal/model"
	"github.com/melodic-software/ci-runner/internal/scaleset"
)

func TestLostWritesWithPriorDemand(t *testing.T) {
	for _, offer := range []int{0, 1} {
		for _, saved := range []int{0, 1, 2} {
			t.Run(fmt.Sprintf("offer_%d/assigned_%d", offer, saved), func(t *testing.T) {
				h := prepareDrainOffer(t, 3, 3, offer, true)
				ctx := t.Context()
				old, err := h.store.LoadObserved(ctx)
				if err != nil {
					t.Fatal(err)
				}
				old.Pools[0].TotalAssignedJobs = saved
				if err := h.store.SaveObserved(ctx, old); err != nil {
					t.Fatal(err)
				}
				fault := errors.New("observation store unavailable")
				outage := &interruptedObservation{StateStore: h.store, permanent: true, fault: fault}
				h.controller.deps.State = outage
				h.scaleSets.Stats["statistics:1"] = scaleset.Statistics{}
				step, err := h.controller.Step(ctx)
				if !errors.Is(err, fault) || outage.attempts < 3 || !step.Observed.Pools[0].CapacityAcknowledged || step.Observed.Pools[0].MaxCapacity != offer {
					t.Fatalf("invalid setup: err=%v attempts=%d offer=%v", err, outage.attempts, step.Observed.Pools)
				}
				after, err := h.store.LoadObserved(ctx)
				if err != nil || !reflect.DeepEqual(old, after) {
					t.Fatal("saved snapshot changed")
				}
				control := newHarness(t, model.ModeDisabled)
				if err := control.store.SaveObserved(ctx, old); err != nil {
					t.Fatal(err)
				}
				pending := offer + 1
				unchanged, normal, normalHeld := restartDraining(t, control, pending)
				pool, starts, held := restartDraining(t, h, pending)
				t.Logf("saved=%d pending=%d reduced=%d control=%d starts=%d limit=%d", saved, pending, offer, normal, starts, pool.DrainServiceCapacity)
				if starts != normal || starts != 0 || !held || !normalHeld || pool.DrainServiceCapacity != 0 || unchanged.DrainServiceCapacity != 0 {
					t.Error("restart trusted a superseded limit")
				}
			})
		}
	}
}

func TestPartialCapacityAfterRestart(t *testing.T) {
	for _, tc := range []struct {
		prior string
		busy  bool
	}{
		{"zero", false}, {"zero", true},
		{"saved", false}, {"saved", true},
		{"live", false}, {"live", true},
	} {
		t.Run(fmt.Sprintf("%s/busy_%t", tc.prior, tc.busy), func(t *testing.T) {
			ctx := t.Context()
			var h *harness
			switch tc.prior {
			case "saved":
				h = prepareDrainOffer(t, 3, 3, 1, true)
			case "live":
				h = liveDrainOffer(t, 3, 1)
			default:
				h = newHarness(t, model.ModeDisabled)
				h.controller.config.GitHub.Targets[0].WarmIdle = 0
			}
			h.controller.backoff.MaxAttempts = 1
			existing := 0
			if tc.busy {
				h.runtime.workers = []model.Worker{{ID: "busy", PoolID: "org", State: model.WorkerBusy}}
				existing = 1
			}
			h.scaleSets.Stats["statistics:1"] = scaleset.Statistics{TotalAssignedJobs: 2}
			if tc.prior == "zero" {
				if _, err := h.controller.Step(ctx); err != nil || h.runtime.startCount() != 0 {
					t.Fatalf("unfunded: %v starts=%d", err, h.runtime.startCount())
				}
				one := 1
				if err := h.store.SaveDesired(ctx, model.DesiredState{SchemaVersion: 1, Mode: model.ModeEnabled, TemporaryCapacityOverride: &one}); err != nil {
					t.Fatal(err)
				}
			}
			probe := &launchObserver{Client: h.scaleSets, h: h}
			h.controller.deps.ScaleSets = probe
			fault := &scaleset.Error{Kind: scaleset.ErrorTransport, Operation: "poll"}
			h.scaleSets.Errors["statistics:1"] = fault
			if _, err := h.controller.Step(ctx); !errors.Is(err, fault) || probe.offer != 1 || h.runtime.startCount() != 0 {
				t.Fatalf("failed offer: %v offer=%d starts=%d", err, probe.offer, h.runtime.startCount())
			}
			delete(h.scaleSets.Errors, "statistics:1")
			if err := h.store.SaveDesired(ctx, model.DesiredState{SchemaVersion: 1, Mode: model.ModeEnabled}); err != nil {
				t.Fatal(err)
			}
			for _, want := range []int{1, 2, 2} {
				step, err := h.controller.Step(ctx)
				pool := step.Observed.Pools[0]
				if err != nil || !pool.CapacityAcknowledged || pool.MaxCapacity < want || (want == 1 && pool.MaxCapacity != 1) ||
					h.runtime.startCount() != want-existing || (tc.busy && !h.runtime.hasWorker("busy")) {
					t.Fatalf("want=%d err=%v starts=%d pool=%+v", want, err, h.runtime.startCount(), pool)
				}
			}
		})
	}
}

func TestPartialCapacityWhilePeerShrinkIsUnconfirmed(t *testing.T) {
	h := competingPools(t)
	ctx := t.Context()
	h.controller.config.Resources.MaximumConcurrentWorkers = 3
	h.controller.config.GitHub.Targets[0].WarmIdle = 0
	h.controller.backoff.MaxAttempts = 1
	first, err := h.controller.Step(ctx)
	if err != nil || first.Observed.Pools[0].MaxCapacity != 1 || first.Observed.Pools[1].MaxCapacity != 2 || h.runtime.startCount() != 0 {
		t.Fatalf("initial offers: %v pools=%+v", err, first.Observed.Pools)
	}
	h.controller.config.GitHub.Targets[1].Priority = 20
	h.scaleSets.Stats["statistics:1"] = scaleset.Statistics{TotalAssignedJobs: 2}
	fault := &scaleset.Error{Kind: scaleset.ErrorTransport, Operation: "poll"}
	h.scaleSets.Errors["statistics:2"] = fault
	for i, want := range []int{1, 1, 2, 2} {
		var wantErr error
		if i == 0 {
			wantErr = fault
		}
		step, err := h.controller.Step(ctx)
		regular, review := step.Observed.Pools[0], step.Observed.Pools[1]
		if !errors.Is(err, wantErr) || !regular.CapacityAcknowledged || regular.MaxCapacity != want ||
			review.CapacityAcknowledged != (i > 0) || h.runtime.startCount() != want {
			t.Fatalf("step=%d want=%d err=%v starts=%d pools=%+v", i, want, err, h.runtime.startCount(), step.Observed.Pools)
		}
		delete(h.scaleSets.Errors, "statistics:2")
	}
}

func TestUntrustedStartupThenReenable(t *testing.T) {
	for _, busy := range []bool{false, true} {
		t.Run(fmt.Sprint(busy), func(t *testing.T) {
			h := newHarness(t, model.ModeDisabled)
			ctx := t.Context()
			h.controller.config.GitHub.Targets[0].WarmIdle = 0
			h.controller.backoff.MaxAttempts = 1
			existing := 0
			if busy {
				h.runtime.workers = []model.Worker{{ID: "busy", PoolID: "org", State: model.WorkerBusy}}
				existing = 1
			}
			if err := h.store.SaveObserved(ctx, model.ObservedState{SchemaVersion: 1, Pools: []model.PoolObservation{{
				ID: "org", ScaleSetID: 1, ListenerID: "listener-org", TotalAssignedJobs: 2,
			}}}); err != nil {
				t.Fatal(err)
			}
			h.scaleSets.Stats["statistics:1"] = scaleset.Statistics{TotalAssignedJobs: 2}
			for range 3 {
				step, err := h.controller.Step(ctx)
				if err != nil || h.runtime.startCount() != 0 || (busy && !h.runtime.hasWorker("busy")) || !hasProblem(step.Observed.Problems, "assigned-job-capacity-unavailable", "org") {
					t.Fatalf("drain: err=%v starts=%d problems=%+v", err, h.runtime.startCount(), step.Observed.Problems)
				}
			}
			if err := h.store.SaveDesired(ctx, model.DesiredState{SchemaVersion: 1, Mode: model.ModeEnabled}); err != nil {
				t.Fatal(err)
			}
			probe := &launchObserver{Client: h.scaleSets, h: h}
			h.controller.deps.ScaleSets = probe
			fault := &scaleset.Error{Kind: scaleset.ErrorTransport, Operation: "poll"}
			h.scaleSets.Errors["statistics:1"] = fault
			if _, err := h.controller.Step(ctx); !errors.Is(err, fault) || h.runtime.startCount() != 0 {
				t.Fatalf("offer not confirmed: err=%v starts=%d", err, h.runtime.startCount())
			}
			delete(h.scaleSets.Errors, "statistics:1")
			_, err := h.controller.Step(ctx)
			if err != nil || probe.starts != 0 || probe.offer < 2 || h.runtime.startCount() != 2-existing || (busy && !h.runtime.hasWorker("busy")) {
				t.Fatalf("recovery: err=%v earlier=%d offer=%d starts=%d", err, probe.starts, probe.offer, h.runtime.startCount())
			}
		})
	}
}
