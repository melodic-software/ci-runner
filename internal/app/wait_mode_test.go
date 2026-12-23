package app

import (
	"context"
	"fmt"
	"testing"
	"time"

	"github.com/melodic-software/ci-runner/internal/model"
	"github.com/melodic-software/ci-runner/internal/state"
)

type observationSequenceStore struct {
	state.Store
	observations []model.ObservedState
	loads        *int
}

func (s observationSequenceStore) LoadObserved(context.Context) (model.ObservedState, error) {
	observed := s.observations[min(*s.loads, len(s.observations)-1)]
	*s.loads++
	return observed, nil
}

func TestWaitForModeIgnoresObservationsOlderThanTheRequest(t *testing.T) {
	t.Parallel()
	degraded := []model.Problem{{Code: "docker-start-timeout", Message: "timed out"}}
	for _, tc := range []struct {
		mode         model.Mode
		stale, fresh model.Phase
		code         int
		out, errOut  string
	}{
		{mode: model.ModeEnabled, stale: model.PhaseReady, fresh: model.PhaseDegraded, code: ExitOperationTimedOut, errOut: "docker-start-timeout: timed out\n"},
		{mode: model.ModeDisabled, stale: model.PhaseDegraded, fresh: model.PhaseDisabled, code: ExitOK, out: "Host reached disabled phase.\n"},
		{mode: model.ModeGaming, stale: model.PhaseGaming, fresh: model.PhaseGaming, code: ExitOK, out: "Host reached gaming phase.\n"},
	} {
		application, out, errOut := newTestApplication(t, "", state.NewMemoryStore(), nil)
		requestedAt := application.dependencies.Now()
		loads := 0
		application.dependencies.Store = observationSequenceStore{Store: state.NewMemoryStore(), loads: &loads, observations: []model.ObservedState{
			{SchemaVersion: 1, Phase: tc.stale, HeartbeatAt: requestedAt.Add(-time.Nanosecond), Problems: degraded},
			{SchemaVersion: 1, Phase: tc.fresh, HeartbeatAt: requestedAt, Problems: degraded},
		}}
		code := application.requestMode(context.Background(), tc.mode, true)
		if code != tc.code || loads != 2 || out.String() != "Requested "+string(tc.mode)+" mode.\n"+tc.out || errOut.String() != tc.errOut {
			t.Errorf("%s: exit code %d after %d loads, output %q / %q", tc.mode, code, loads, out.String(), errOut.String())
		}
	}
}

type blockedObservationStore struct{ state.Store }

func (blockedObservationStore) LoadObserved(ctx context.Context) (model.ObservedState, error) {
	<-ctx.Done()
	return model.ObservedState{}, fmt.Errorf("lock state: %w", ctx.Err())
}

func TestWaitForModeHandlesADeadlineDuringALoad(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		mode        model.Mode
		code        int
		out, errOut string
	}{
		{mode: model.ModeEnabled, code: ExitRuntime, errOut: "read observed state: lock state: context deadline exceeded\n"},
		{mode: model.ModeDisabled, code: ExitOK, out: "Detached; the controller will continue the requested transition.\n"},
	} {
		application, out, errOut := newTestApplication(t, "", blockedObservationStore{state.NewMemoryStore()}, nil)
		ctx, cancel := context.WithTimeout(context.Background(), time.Millisecond)
		code := application.waitForMode(ctx, tc.mode, time.Time{})
		cancel()
		if code != tc.code || out.String() != tc.out || errOut.String() != tc.errOut {
			t.Errorf("%s: exit code %d, output %q / %q", tc.mode, code, out.String(), errOut.String())
		}
	}
}
