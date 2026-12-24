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
	for _, tc := range []struct {
		name     string
		mode     model.Mode
		cancelOn int
	}{
		{"cancelled in pre-poll checkpoint", model.ModeEnabled, 1},
		{"cancelled in cadence checkpoint", model.ModeEnabled, 2},
		{"cancelled in cadence checkpoint while disabled", model.ModeDisabled, 2},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			synctest.Test(t, func(t *testing.T) {
				h := newHarness(t, tc.mode)
				h.controller.deps.ScaleSets = newFirstBlockingScaleSet(h.scaleSets)
				ctx, cancel := context.WithCancel(t.Context())
				defer cancel()
				store := &storeWedgedByCancellation{StateStore: h.store, cancelStep: cancel, cancelOn: tc.cancelOn}
				h.controller.deps.State = store

				if _, err := h.controller.Step(ctx); !errors.Is(err, context.Canceled) {
					t.Fatalf("Step error = %v, want context.Canceled", err)
				}
				if drained := time.Since(store.cancelledAt); drained > StepDetachedPersistDrain {
					t.Fatalf("Step returned %s after its cancellation, want at most StepDetachedPersistDrain (%s), or the watchdog reports a healthy Step as abandoned; "+
						"remove the extra detached SaveObserved, or set serialObservedPersistsPerCancelledStep to the number that run in series; "+
						"a shorter ObservedPersistTimeout or fewer cases here is not a fix", drained, StepDetachedPersistDrain)
				}
			})
		})
	}
}
