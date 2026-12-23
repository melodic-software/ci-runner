package controller

import (
	"errors"
	"fmt"
	"testing"

	"github.com/melodic-software/ci-runner/internal/model"
	"github.com/melodic-software/ci-runner/internal/scaleset"
)

func TestRecoveryBoundaryLostZeroReset(t *testing.T) {
	t.Parallel()
	for _, loseAll := range []bool{false, true} {
		t.Run(fmt.Sprintf("all_writes_lost_%t", loseAll), func(t *testing.T) {
			h := newHarness(t, model.ModeDisabled)
			ctx := t.Context()
			first, err := h.controller.Step(ctx)
			if err != nil || first.Observed.Pools[0].ZeroCapacityConfirmations != 1 {
				t.Fatalf("first poll: %v %+v", err, first.Observed.Pools)
			}
			store := &lostPollSave{StateStore: h.store, Client: h.scaleSets, failBefore: loseAll, fault: errors.New("lost close")}
			h.controller.deps.State, h.controller.deps.ScaleSets = store, store
			h.scaleSets.Stats["statistics:1"] = scaleset.Statistics{TotalAssignedJobs: 1}
			result, err := h.controller.Step(ctx)
			if !errors.Is(err, store.fault) || store.lost != 2 || result.Observed.Pools[0].ZeroCapacityConfirmations != 0 {
				t.Fatalf("interruption: %v %+v", err, result.Observed.Pools)
			}

			fresh := newHarness(t, model.ModeDisabled)
			fresh.controller.deps.State = h.store
			next, err := fresh.controller.Step(ctx)
			if err != nil {
				t.Fatal(err)
			}
			drained := shutdownDrained(next.Observed, fresh.controller.config.GitHub.Targets)
			if next.Observed.Pools[0].ZeroCapacityConfirmations != 1 || drained {
				t.Fatalf("confirmations=%d drained=%t", next.Observed.Pools[0].ZeroCapacityConfirmations, drained)
			}
		})
	}
}

func TestRecoveryBoundaryColdAssignment(t *testing.T) {
	t.Parallel()
	for _, loseClose := range []bool{false, true} {
		t.Run(fmt.Sprintf("closing_writes_lost_%t", loseClose), func(t *testing.T) {
			h := newHarness(t, model.ModeEnabled)
			ctx := t.Context()
			h.controller.config.GitHub.Targets[0].WarmIdle = 0
			saveAssignedOffer(t, h, 3)
			h.runtime.workers = busyPair()
			var fault error
			if loseClose {
				fault = errors.New("lost close")
				store := &lostPollSave{StateStore: h.store, Client: h.scaleSets, fault: fault}
				h.controller.deps.State, h.controller.deps.ScaleSets = store, store
			}
			first, err := h.controller.Step(ctx)
			if !errors.Is(err, fault) || !first.Observed.Pools[0].CapacityAcknowledged || first.Observed.Pools[0].MaxCapacity != 3 ||
				first.Observed.Pools[0].TotalAssignedJobs != 0 || h.runtime.startCount() != 0 {
				t.Fatalf("first poll: %v %+v", err, first.Observed.Pools)
			}
			saved, err := h.store.LoadObserved(ctx)
			if err != nil {
				t.Fatal(err)
			}
			pool, starts, _ := restartDraining(t, h, 0)
			if starts != 0 {
				t.Fatalf("savedAssigned=%d savedAck=%t starts=%d currentAssigned=%d", saved.Pools[0].TotalAssignedJobs, saved.Pools[0].CapacityAcknowledged, starts, pool.TotalAssignedJobs)
			}
		})
	}
}
