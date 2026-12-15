package controller

import (
	"context"
	"errors"
	"fmt"
	"sync/atomic"
	"testing"

	"github.com/melodic-software/ci-runner/internal/model"
	"github.com/melodic-software/ci-runner/internal/scaleset"
)

type lostPollSave struct {
	StateStore
	scaleset.Client
	returned   atomic.Bool
	failBefore bool
	lost       int
	fault      error
}

func (s *lostPollSave) Statistics(ctx context.Context, id scaleset.Identity, capacity int) (scaleset.Statistics, error) {
	stats, err := s.Client.Statistics(ctx, id, capacity)
	s.returned.Store(true)
	return stats, err
}

func (s *lostPollSave) SaveObserved(ctx context.Context, observed model.ObservedState) error {
	if s.returned.Load() {
		s.lost++
		return s.fault
	}
	if s.failBefore {
		return s.fault
	}
	return s.StateStore.SaveObserved(ctx, observed)
}

func TestPollHistoryRequiresConsecutiveEmptyResults(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name                        string
		failed, failBefore, restart bool
	}{
		{"assignment", false, false, false},
		{"poll failure", true, false, false},
		{"assignment during outage", false, true, false},
		{"poll failure during outage", true, true, false},
		{"restart after assignment", false, false, true},
		{"restart after failed poll", true, false, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			h := newHarness(t, model.ModeDisabled)
			ctx := t.Context()
			h.runtime.workers = []model.Worker{{ID: "idle", Name: "runner", PoolID: "org", RunnerID: 44, State: model.WorkerIdle}}
			first, err := h.controller.Step(ctx)
			if err != nil || first.Observed.Pools[0].ZeroCapacityConfirmations != 1 {
				t.Fatalf("initial zero: %v %+v", err, first.Observed.Pools)
			}

			store := &lostPollSave{StateStore: h.store, Client: h.scaleSets, failBefore: tc.failBefore, fault: errors.New("lost close")}
			h.controller.deps.State, h.controller.deps.ScaleSets = store, store
			rejected := &scaleset.Error{Kind: scaleset.ErrorForbidden, StatusCode: 403}
			if tc.failed {
				h.scaleSets.Errors["statistics:1"] = rejected
			} else {
				h.scaleSets.Stats["statistics:1"] = scaleset.Statistics{TotalAssignedJobs: 1}
			}
			second, err := h.controller.Step(ctx)
			if !errors.Is(err, store.fault) || errors.Is(err, rejected) != tc.failed || store.lost != 2 ||
				second.Observed.Pools[0].ZeroCapacityConfirmations != 0 || !h.runtime.hasWorker("idle") {
				t.Fatalf("interruption: %v lost=%d pools=%+v", err, store.lost, second.Observed.Pools)
			}
			saved, err := h.store.LoadObserved(ctx)
			if err != nil {
				t.Fatal(err)
			}
			h.controller.deps.State, h.controller.deps.ScaleSets = h.store, h.scaleSets
			if tc.restart {
				h.controller, err = NewReconciler(h.controller.config, "test-version", h.controller.deps)
				if err != nil {
					t.Fatal(err)
				}
			}
			delete(h.scaleSets.Errors, "statistics:1")
			h.scaleSets.Stats["statistics:1"] = scaleset.Statistics{}
			third, err := h.controller.Step(ctx)
			if err != nil || third.Observed.Pools[0].ZeroCapacityConfirmations != 1 || !h.runtime.hasWorker("idle") {
				t.Fatalf("saved=%+v next=%+v idle=%t err=%v", saved.Pools[0], third.Observed.Pools, h.runtime.hasWorker("idle"), err)
			}
			for _, call := range h.scaleSets.SnapshotCalls() {
				if call.Operation == "remove-runner" {
					t.Fatal("deregistered before the second consecutive empty poll")
				}
			}
			fourth, err := h.controller.Step(ctx)
			if err != nil || fourth.Observed.Pools[0].ZeroCapacityConfirmations != 2 || h.runtime.hasWorker("idle") {
				t.Fatalf("stable zero: %v %+v workers=%+v", err, fourth.Observed.Pools, h.runtime.snapshot())
			}
		})
	}
}

func TestPollHistoryDiscardsObsoleteAssignmentAfterLostSave(t *testing.T) {
	t.Parallel()
	for _, failed := range []bool{false, true} {
		t.Run(fmt.Sprintf("failed_%t", failed), func(t *testing.T) {
			h := newHarness(t, model.ModeEnabled)
			ctx := t.Context()
			h.controller.config.GitHub.Targets[0].WarmIdle = 0
			if err := h.store.SaveObserved(ctx, model.ObservedState{SchemaVersion: 1, Pools: []model.PoolObservation{{
				ID: "org", ScaleSetID: 1, ListenerID: "listener-org", TotalAssignedJobs: 2,
				MaxCapacity: 3, DrainServiceCapacity: 3, CapacityAcknowledged: true,
			}}}); err != nil {
				t.Fatal(err)
			}
			h.runtime.workers = []model.Worker{{ID: "a", PoolID: "org", State: model.WorkerBusy}, {ID: "b", PoolID: "org", State: model.WorkerBusy}}
			store := &lostPollSave{StateStore: h.store, Client: h.scaleSets, fault: errors.New("lost close")}
			h.controller.deps.State, h.controller.deps.ScaleSets = store, store
			if failed {
				h.scaleSets.Errors["statistics:1"] = &scaleset.Error{Kind: scaleset.ErrorForbidden, StatusCode: 403}
			}
			first, err := h.controller.Step(ctx)
			if !errors.Is(err, store.fault) || store.lost != 2 || first.Observed.Pools[0].CapacityAcknowledged == failed ||
				first.Observed.Pools[0].MaxCapacity != 3 || h.runtime.startCount() != 0 {
				t.Fatalf("interruption: %v lost=%d pools=%+v", err, store.lost, first.Observed.Pools)
			}
			h.controller.deps.State, h.controller.deps.ScaleSets = h.store, h.scaleSets
			delete(h.scaleSets.Errors, "statistics:1")
			h.runtime.workers = nil
			if err := h.store.SaveDesired(ctx, model.DesiredState{SchemaVersion: 1, Mode: model.ModeDisabled}); err != nil {
				t.Fatal(err)
			}
			next, err := h.controller.Step(ctx)
			if err != nil || h.runtime.startCount() != 0 || next.Observed.Pools[0].ZeroCapacityConfirmations != 1 {
				t.Fatalf("err=%v starts=%d pools=%+v", err, h.runtime.startCount(), next.Observed.Pools)
			}
		})
	}
}
