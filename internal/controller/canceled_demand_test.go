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
			saveAssignedOffer(t, h, tc.offer)
			h.runtime.workers = busyPair()
			listener := newFirstBlockingScaleSet(h.scaleSets)
			h.controller.deps.ScaleSets = listener
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			done := startStep(ctx, h.controller)
			waitForSignal(t, listener.entered, "listener did not open")
			cancel()
			if err := (<-done).err; !errors.Is(err, context.Canceled) || fmt.Sprint(listener.capacitiesSnapshot()) != fmt.Sprintf("[%d]", tc.offer) {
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
