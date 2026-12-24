package controller

import (
	"context"
	"errors"
	"testing"
	"testing/synctest"
	"time"

	"github.com/melodic-software/ci-runner/internal/model"
)

type storeWedgedByCancellation struct {
	StateStore
	cancelStep  context.CancelFunc
	cancelOn    int
	saves       int
	cancelledAt time.Time
}

func (s *storeWedgedByCancellation) SaveObserved(ctx context.Context, observed model.ObservedState) error {
	s.saves++
	if s.saves == s.cancelOn {
		s.cancelledAt = time.Now()
		s.cancelStep()
	}
	if s.cancelledAt.IsZero() {
		return s.StateStore.SaveObserved(ctx, observed)
	}
	<-ctx.Done()
	return ctx.Err()
}

func TestCancelledStepReturnsWithinDetachedPersistDrain(t *testing.T) {
	t.Parallel()
	const runsToHitRandomSelectChoice = 20
	for _, tc := range []struct {
		name     string
		mode     model.Mode
		cancelOn int
		runs     int
	}{
		{"cancelled in pre-poll checkpoint", model.ModeEnabled, 1, 1},
		{"cancelled in cadence checkpoint", model.ModeEnabled, 2, 1},
		{"cancelled in cadence checkpoint while disabled", model.ModeDisabled, 2, runsToHitRandomSelectChoice},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			for range tc.runs {
				synctest.Test(t, func(t *testing.T) {
					if drained := cancelledStepDrain(t, tc.mode, tc.cancelOn); drained > StepDetachedPersistDrain {
						t.Fatalf("Step returned %s after its cancellation, want at most StepDetachedPersistDrain (%s), or the watchdog reports a healthy Step as abandoned; "+
							"stop saving once the context is cancelled: return on ctx.Err() before each repeated SaveObserved, and remove any extra detached one; "+
							"raise serialObservedPersistsPerCancelledStep only for a fixed number of saves that must run in series; "+
							"raising it for a save in a loop, a shorter ObservedPersistTimeout, or fewer cases or runs here is not a fix", drained, StepDetachedPersistDrain)
					}
				})
			}
		})
	}
}

// cancelledStepDrain reports how long Step kept running after its context was cancelled.
func cancelledStepDrain(t *testing.T, mode model.Mode, cancelOn int) time.Duration {
	t.Helper()
	h := newHarness(t, mode)
	h.controller.deps.ScaleSets = newFirstBlockingScaleSet(h.scaleSets)
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	store := &storeWedgedByCancellation{StateStore: h.store, cancelStep: cancel, cancelOn: cancelOn}
	h.controller.deps.State = store

	if _, err := h.controller.Step(ctx); !errors.Is(err, context.Canceled) {
		t.Fatalf("Step error = %v, want context.Canceled", err)
	}
	return time.Since(store.cancelledAt)
}
