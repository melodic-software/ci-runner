package controller

import (
	"context"
	"errors"
	"fmt"
	"testing"

	"github.com/melodic-software/ci-runner/internal/model"
)

func TestCanceledPollForgetsPreviousAssignmentAuthority(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		mode  model.Mode
		offer int
	}{{model.ModeEnabled, 3}, {model.ModeDisabled, 0}} {
		t.Run(string(tc.mode), func(t *testing.T) {
			h := newHarness(t, tc.mode)
			h.controller.config.GitHub.Targets[0].WarmIdle = 0
			if err := h.store.SaveObserved(t.Context(), model.ObservedState{SchemaVersion: 1, Pools: []model.PoolObservation{{
				ID: "org", ScaleSetID: 1, ListenerID: "listener-org", TotalAssignedJobs: 2,
				MaxCapacity: tc.offer, DrainServiceCapacity: 3, CapacityAcknowledged: true,
			}}}); err != nil {
				t.Fatal(err)
			}
			h.runtime.workers = []model.Worker{{ID: "a", PoolID: "org", State: model.WorkerBusy}, {ID: "b", PoolID: "org", State: model.WorkerBusy}}
			listener := newFirstBlockingScaleSet(h.scaleSets)
			h.controller.deps.ScaleSets = listener
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			done := make(chan error, 1)
			go func() {
				_, err := h.controller.Step(ctx)
				done <- err
			}()
			waitForSignal(t, listener.entered, "listener did not open")
			cancel()
			if err := <-done; !errors.Is(err, context.Canceled) || fmt.Sprint(listener.capacitiesSnapshot()) != fmt.Sprintf("[%d]", tc.offer) {
				t.Fatalf("cancel: %v offers=%v", err, listener.capacitiesSnapshot())
			}
			saved, err := h.store.LoadObserved(t.Context())
			if err != nil || saved.Phase != model.PhaseDegraded || len(saved.Pools) != 1 {
				t.Fatalf("saved: %v %+v", err, saved.Pools)
			}
			prior := saved.Pools[0]
			_, starts, _ := restartDraining(t, h, 0)
			if prior.CapacityAcknowledged || prior.TotalAssignedJobs != 2 || prior.DrainServiceCapacity != 0 ||
				prior.ZeroCapacityConfirmations != 0 || starts != 0 {
				t.Fatalf("canceled snapshot=%+v restart starts=%d", prior, starts)
			}
		})
	}
}
