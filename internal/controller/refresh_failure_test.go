package controller

import (
	"context"
	"errors"
	"slices"
	"testing"
	"testing/synctest"
	"time"

	"github.com/melodic-software/ci-runner/internal/jobindex"
	"github.com/melodic-software/ci-runner/internal/model"
	statepkg "github.com/melodic-software/ci-runner/internal/state"
)

type failingJobLookup struct {
	testJobLookup
	failAt int
}

func (l *failingJobLookup) Load(ctx context.Context) (jobindex.Catalog, error) {
	catalog, err := l.testJobLookup.Load(ctx)
	if l.loadCount() == l.failAt {
		return jobindex.Catalog{}, errors.New("job index unavailable")
	}
	return catalog, err
}

func TestJobIndexRefreshFailureBlocksNewWork(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		code    string
		failAt  int
		workers []model.Worker
	}{
		{code: "job-index-pre-poll-refresh-error", failAt: 1},
		{code: "job-index-refresh-error", failAt: 2, workers: []model.Worker{
			{ID: "worker", PoolID: "org", Name: "worker", RunnerID: 7, State: model.WorkerIdle},
		}},
	} {
		t.Run(tc.code, func(t *testing.T) {
			t.Parallel()
			h := newHarness(t, model.ModeEnabled)
			h.controller.config.GitHub.Targets[0].WarmIdle = 1
			h.runtime.workers = tc.workers
			h.controller.deps.Jobs = &failingJobLookup{failAt: tc.failAt}
			result, err := h.controller.Step(t.Context())
			codes := make([]string, 0, len(result.Observed.Problems))
			for _, problem := range result.Observed.Problems {
				codes = append(codes, problem.Code)
			}
			if err == nil || !result.NewWorkBlocked || result.Observed.Phase != model.PhaseDegraded || !slices.Contains(codes, tc.code) {
				t.Fatalf("error = %v, blocked = %t, phase = %s, problems = %v", err, result.NewWorkBlocked, result.Observed.Phase, codes)
			}
			if result.Observed.Resources != (model.ResourceSnapshot{}) {
				t.Fatalf("resources = %+v, want none after a failed refresh", result.Observed.Resources)
			}
		})
	}
}

type vanishingDesiredStore struct {
	statepkg.Store
	loads int
}

func (s *vanishingDesiredStore) LoadDesired(ctx context.Context) (model.DesiredState, error) {
	s.loads++
	if s.loads > 1 {
		return model.DesiredState{}, statepkg.ErrNotFound
	}
	return s.Store.LoadDesired(ctx)
}

func TestVanishedDesiredStateStopsPlannedStarts(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		h := newHarness(t, model.ModeEnabled)
		h.controller.config.GitHub.Targets[0].WarmIdle = 1
		h.controller.deps.State = &vanishingDesiredStore{Store: h.store}
		ctx, cancel := context.WithCancelCause(t.Context())
		defer cancel(nil)
		_, err := h.controller.step(ctx, cancel, map[string]withdrawnOffer{})
		if !errors.Is(err, errReconcileInputsChanged) || h.runtime.startCount() != 0 {
			t.Fatalf("error = %v, starts = %d, want changed inputs and no start", err, h.runtime.startCount())
		}
	})
}

func TestSafetyWatchTreatsMissingDesiredStateAsDisabled(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		h := newHarness(t, model.ModeEnabled)
		h.controller.deps.State = statepkg.NewMemoryStore()
		watch := func(mode model.Mode) error {
			watchCtx, stop := context.WithTimeout(t.Context(), time.Minute)
			defer stop()
			stepCtx, cancel := context.WithCancelCause(t.Context())
			defer cancel(nil)
			h.controller.watchSafetyInputs(watchCtx, model.DesiredState{SchemaVersion: 1, Mode: mode}, model.PowerSnapshot{ACConnected: true}, cancel, false)
			return context.Cause(stepCtx)
		}
		if cause := watch(model.ModeEnabled); !errors.Is(cause, errReconcileInputsChanged) {
			t.Errorf("enabled baseline cause = %v, want changed inputs", cause)
		}
		if cause := watch(model.ModeDisabled); cause != nil {
			t.Errorf("disabled baseline cause = %v, want none", cause)
		}
	})
}

func TestBackoffDelayStaysWithinTheConfiguredMaximum(t *testing.T) {
	t.Parallel()
	policy := BackoffPolicy{Initial: time.Second, Maximum: 5 * time.Second, Multiplier: 2, MaxAttempts: 9}
	got := make([]time.Duration, 0, 5)
	for attempt := range 5 {
		got = append(got, policy.delay(attempt+1, nil))
	}
	want := []time.Duration{time.Second, 2 * time.Second, 4 * time.Second, 5 * time.Second, 5 * time.Second}
	if !slices.Equal(got, want) {
		t.Fatalf("delays = %v, want %v", got, want)
	}
}
