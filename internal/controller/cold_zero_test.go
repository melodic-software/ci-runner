package controller

import (
	"errors"
	"fmt"
	"reflect"
	"testing"
	"testing/synctest"
	"time"

	"github.com/melodic-software/ci-runner/internal/model"
	"github.com/melodic-software/ci-runner/internal/scaleset"
)

func TestColdZeroRequiresTwoFreshPolls(t *testing.T) {
	t.Parallel()
	for _, shutdown := range []bool{false, true} {
		for _, hidden := range []bool{false, true} {
			t.Run(fmt.Sprintf("shutdown_%t/hidden_assignment_%t", shutdown, hidden), func(t *testing.T) {
				synctest.Test(t, func(t *testing.T) {
					h := newHarness(t, model.ModeDisabled)
					ctx := t.Context()
					h.runtime.workers = []model.Worker{{ID: "idle", Name: "runner", PoolID: "org", RunnerID: 44, State: model.WorkerIdle}}
					first, err := h.controller.Step(ctx)
					if err != nil || first.Observed.Pools[0].ZeroCapacityConfirmations != 1 {
						t.Fatalf("first zero: %v %+v", err, first.Observed.Pools)
					}
					before, err := h.store.LoadObserved(ctx)
					if err != nil {
						t.Fatal(err)
					}
					deps := h.controller.deps
					if hidden {
						store := &lostPollSave{StateStore: h.store, Client: h.scaleSets, failBefore: true, fault: errors.New("outage")}
						h.controller.deps.State, h.controller.deps.ScaleSets = store, store
						h.scaleSets.Stats["statistics:1"] = scaleset.Statistics{TotalAssignedJobs: 1}
						step, err := h.controller.Step(ctx)
						if !errors.Is(err, store.fault) || store.lost != 2 || step.Observed.Pools[0].TotalAssignedJobs != 1 {
							t.Fatalf("hidden assignment: %v %+v", err, step.Observed.Pools)
						}
						h.scaleSets.Stats["statistics:1"] = scaleset.Statistics{}
					}
					saved, err := h.store.LoadObserved(ctx)
					if err != nil || !reflect.DeepEqual(before, saved) {
						t.Fatalf("persisted state changed: %v %+v", err, saved.Pools)
					}
					cfg := h.controller.config
					fresh, err := NewReconciler(cfg, "test-version", deps)
					if err != nil {
						t.Fatal(err)
					}
					offset := len(h.scaleSets.SnapshotCalls())
					started := time.Now()
					wait := cfg.Controller.ReconcileInterval.Duration
					if shutdown {
						wait = cfg.Controller.ShutdownPollInterval.Duration
						if err := fresh.Shutdown(ctx); err != nil {
							t.Fatal(err)
						}
					} else {
						if _, err := fresh.Step(ctx); err != nil {
							t.Fatal(err)
						}
						if h.runtime.hasWorker("idle") {
							time.Sleep(wait)
							if _, err := fresh.Step(ctx); err != nil {
								t.Fatal(err)
							}
						}
					}
					var polls []int
					for _, call := range h.scaleSets.SnapshotCalls()[offset:] {
						if call.Operation == "statistics" {
							polls = append(polls, call.MaxCapacity)
						}
					}
					elapsed := time.Since(started)
					t.Logf("polls=%v elapsed=%v scheduler=%v idle=%t", polls, elapsed, wait, h.runtime.hasWorker("idle"))
					if fmt.Sprint(polls) != "[0 0]" || elapsed != wait || h.runtime.hasWorker("idle") {
						t.Fatal("two successful post-restart zero polls required")
					}
				})
			})
		}
	}
}
