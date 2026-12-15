package controller

import (
	"context"
	"errors"
	"fmt"
	"testing"
	"testing/synctest"
	"time"

	"github.com/melodic-software/ci-runner/internal/model"
	"github.com/melodic-software/ci-runner/internal/scaleset"
)

type interruptedObservation struct {
	StateStore
	closing, replace, permanent, expire bool
	fault                               error
	attempts                            int
	deadline                            time.Time
	newDeadline                         bool
}

func (s *interruptedObservation) SaveObserved(ctx context.Context, observed model.ObservedState) error {
	if s.closing && (len(observed.Pools) != 1 || !observed.Pools[0].CapacityAcknowledged) {
		return s.StateStore.SaveObserved(ctx, observed)
	}
	s.attempts++
	deadline, ok := ctx.Deadline()
	if s.attempts == 1 {
		s.deadline = deadline
	}
	s.newDeadline = s.newDeadline || !ok || !s.deadline.Equal(deadline)
	if s.expire {
		<-ctx.Done()
		return ctx.Err()
	}
	fail := s.permanent || s.attempts == 1
	if !fail || s.replace {
		if err := s.StateStore.SaveObserved(ctx, observed); err != nil {
			return err
		}
	}
	if fail {
		return s.fault
	}
	return nil
}

func TestDrainLimitClosingSaveBudget(t *testing.T) {
	t.Parallel()
	for _, expire := range []bool{false, true} {
		t.Run(fmt.Sprintf("expired_%t", expire), func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				h := newHarness(t, model.ModeEnabled)
				store := &interruptedObservation{StateStore: h.store, closing: true, permanent: true, expire: expire, fault: errors.New("outage")}
				h.controller.deps.State = store
				err := h.controller.persistObserved(t.Context(), model.ObservedState{
					Pools: []model.PoolObservation{{ID: "org", CapacityAcknowledged: true, MaxCapacity: 1}},
				})
				wantErr, attempts := store.fault, 2
				if expire {
					wantErr, attempts = context.DeadlineExceeded, 1
				}
				if !errors.Is(err, wantErr) || store.attempts != attempts || store.newDeadline {
					t.Fatalf("err=%v attempts=%d changed deadline=%t", err, store.attempts, store.newDeadline)
				}
			})
		})
	}
}

type drainTransition struct {
	name                           string
	prior, offered, assigned, want int
}

func TestDrainLimitAcrossInterruptedSave(t *testing.T) {
	t.Parallel()
	for _, tc := range []drainTransition{
		{"first positive", 0, 1, 1, 1},
		{"shrink", 3, 1, 2, 1},
		{"zero with work", 3, 0, 2, 3},
		{"empty zero", 3, 0, 0, 0},
	} {
		for _, permanent := range []bool{false, true} {
			for _, replace := range []bool{false, true} {
				t.Run(fmt.Sprintf("%s/permanent_%t/replaced_%t", tc.name, permanent, replace), func(t *testing.T) {
					store := &interruptedObservation{permanent: permanent, replace: replace}
					err := tc.checkRestart(t, store)
					if store.attempts != 2 || store.newDeadline {
						t.Fatalf("attempts=%d changed deadline=%t", store.attempts, store.newDeadline)
					}
					if permanent && !errors.Is(err, store.fault) {
						t.Fatalf("lost failure: %v", err)
					}
					if !permanent && err != nil {
						t.Fatalf("closing save recovered but reported failure: %v", err)
					}
				})
			}
		}
	}
}

func prepareDrainOffer(t *testing.T, prior, drain, offered int, acknowledged bool) *harness {
	t.Helper()
	h := newHarness(t, model.ModeEnabled)
	ctx := t.Context()
	h.controller.config.GitHub.Targets[0].WarmIdle = 0
	if err := h.store.SaveObserved(ctx, model.ObservedState{SchemaVersion: 1, Pools: []model.PoolObservation{{
		ID: "org", ScaleSetID: 1, ListenerID: "listener-org", MaxCapacity: prior,
		DrainServiceCapacity: drain, CapacityAcknowledged: acknowledged,
	}}}); err != nil {
		t.Fatal(err)
	}
	if err := h.store.SaveDesired(ctx, model.DesiredState{SchemaVersion: 1, Mode: model.ModeEnabled, TemporaryCapacityOverride: &offered}); err != nil {
		t.Fatal(err)
	}
	return h
}

func liveDrainOffer(t *testing.T, prior, offer int) *harness {
	t.Helper()
	h := prepareDrainOffer(t, prior, prior, prior, true)
	ctx := t.Context()
	step, err := h.controller.Step(ctx)
	if err != nil || !step.Observed.Pools[0].CapacityAcknowledged || step.Observed.Pools[0].MaxCapacity != prior || h.runtime.startCount() != 0 {
		t.Fatalf("initial offer: %v pools=%+v", err, step.Observed.Pools)
	}
	h.scaleSets.Calls = nil
	if err := h.store.SaveDesired(ctx, model.DesiredState{SchemaVersion: 1, Mode: model.ModeEnabled, TemporaryCapacityOverride: &offer}); err != nil {
		t.Fatal(err)
	}
	return h
}

func requireColdHold(t *testing.T, h *harness, pending int) {
	t.Helper()
	pool, starts, blocked := restartDraining(t, h, pending)
	if starts != 0 || pool.DrainServiceCapacity != 0 || pool.TotalAssignedJobs != pending || blocked != (pending > 0) {
		t.Fatalf("cold drain: starts=%d problem=%t pool=%+v", starts, blocked, pool)
	}
}

func restartDraining(t *testing.T, h *harness, pending int) (model.PoolObservation, int, bool) {
	t.Helper()
	fresh := newHarness(t, model.ModeDisabled)
	fresh.controller.deps.State = h.store
	if err := h.store.SaveDesired(t.Context(), model.DesiredState{SchemaVersion: 1, Mode: model.ModeDisabled}); err != nil {
		t.Fatal(err)
	}
	fresh.scaleSets.Stats["statistics:1"] = scaleset.Statistics{TotalAssignedJobs: pending}
	next, err := fresh.controller.Step(t.Context())
	if err != nil || len(next.Observed.Pools) != 1 || !next.Observed.Pools[0].CapacityAcknowledged || next.Observed.Pools[0].MaxCapacity != 0 {
		t.Fatalf("restart: %v pools=%+v", err, next.Observed.Pools)
	}
	return next.Observed.Pools[0], fresh.runtime.startCount(), hasProblem(next.Observed.Problems, "assigned-job-capacity-unavailable", "org")
}

func (tc drainTransition) checkRestart(t *testing.T, store *interruptedObservation) error {
	t.Helper()
	h := liveDrainOffer(t, tc.prior, tc.offered)
	logs := &testLogSink{}
	h.controller.deps.Logs = logs
	store.StateStore, store.closing, store.fault = h.store, true, errors.New("closing save failed")
	h.controller.deps.State = store
	h.scaleSets.Stats["statistics:1"] = scaleset.Statistics{TotalAssignedJobs: tc.assigned}
	first, err := h.controller.Step(t.Context())
	if len(first.Observed.Pools) != 1 || first.Observed.Pools[0].DrainServiceCapacity != tc.want ||
		first.Observed.Pools[0].MaxCapacity != tc.offered || !first.Observed.Pools[0].CapacityAcknowledged {
		t.Fatalf("err=%v first=%+v", err, first.Observed.Pools)
	}
	if logs.hasCode("observed-save-recovered") == store.permanent {
		t.Fatalf("incorrect recovery event for permanent=%t", store.permanent)
	}
	saved, loadErr := h.store.LoadObserved(t.Context())
	if loadErr != nil {
		t.Fatal(loadErr)
	}
	requireColdHold(t, h, max(1, tc.assigned))
	if store.permanent && !store.replace && saved.Pools[0].DrainServiceCapacity != min(tc.prior, tc.offered) {
		t.Fatalf("unresolved offer was not bounded: %+v", saved.Pools[0])
	}
	if !store.permanent || store.replace {
		if !saved.Pools[0].CapacityAcknowledged || saved.Pools[0].MaxCapacity != tc.offered || saved.Pools[0].DrainServiceCapacity != tc.want {
			t.Fatalf("missing acknowledgement: %+v", saved.Pools[0])
		}
	}
	return err
}

func TestDrainLimitCheckpointErrorWithSpareSlot(t *testing.T) {
	t.Parallel()
	for _, replaced := range []bool{false, true} {
		for _, outage := range []bool{false, true} {
			t.Run(fmt.Sprintf("replaced_%t/persistent_%t", replaced, outage), func(t *testing.T) {
				h := competingPools(t)
				ctx := t.Context()
				h.controller.config.Resources.MaximumConcurrentWorkers = 2
				h.controller.config.GitHub.Targets[0].WarmIdle = 0
				h.controller.config.GitHub.Targets[0].MaxCapacity = 3
				h.controller.config.GitHub.Targets[1].MaxCapacity = 1
				if err := h.store.SaveObserved(ctx, model.ObservedState{SchemaVersion: 1, Pools: []model.PoolObservation{
					{ID: "org", ScaleSetID: 1, ListenerID: "regular", TotalAssignedJobs: 1, MaxCapacity: 3, DrainServiceCapacity: 3, CapacityAcknowledged: true},
					{ID: "review", ScaleSetID: 2, ListenerID: "review", MaxCapacity: 1, DrainServiceCapacity: 1, CapacityAcknowledged: true},
				}}); err != nil {
					t.Fatal(err)
				}
				h.runtime.workers = []model.Worker{{ID: "busy", PoolID: "org", State: model.WorkerBusy}}
				h.scaleSets.Stats["statistics:1"] = scaleset.Statistics{TotalAssignedJobs: 2}
				h.scaleSets.Stats["statistics:2"] = scaleset.Statistics{TotalAssignedJobs: 1}
				store := &interruptedObservation{StateStore: h.store, replace: replaced, permanent: outage, fault: errors.New("checkpoint failed")}
				h.controller.deps.State = store
				for step := range 3 {
					result, err := h.controller.Step(ctx)
					var wantErr error
					if step == 0 || outage {
						wantErr = store.fault
					}
					if !errors.Is(err, wantErr) || len(result.Observed.Pools) != 2 {
						t.Fatalf("step %d: %v pools=%+v", step, err, result.Observed.Pools)
					}
					starts := h.runtime.startRequests()
					sibling := result.Observed.Pools[1]
					if !sibling.CapacityAcknowledged || sibling.MaxCapacity != 1 || len(starts) != 1 ||
						starts[0].PoolID != "review" || len(h.runtime.snapshot()) != 2 || h.runtime.snapshot()[0].State != model.WorkerBusy {
						t.Fatalf("step %d: starts=%v pools=%+v workers=%+v", step, starts, result.Observed.Pools, h.runtime.snapshot())
					}
				}
				var org, review []int
				for _, call := range h.scaleSets.SnapshotCalls() {
					if call.Operation == "statistics" {
						if call.ScaleSetID == 1 {
							org = append(org, call.MaxCapacity)
						} else {
							review = append(review, call.MaxCapacity)
						}
					}
				}
				if fmt.Sprint(org) != "[1 1 1]" || fmt.Sprint(review) != "[1 1 1]" {
					t.Fatalf("offered org=%v review=%v", org, review)
				}
			})
		}
	}
}

func TestMixedPollFailuresAreAmbiguous(t *testing.T) {
	denied := &scaleset.Error{Kind: scaleset.ErrorForbidden, StatusCode: 403, Operation: "poll"}
	ambiguous := errors.Join(denied, &scaleset.Error{Kind: scaleset.ErrorTransport})
	for _, tc := range []struct {
		cause    error
		rejected bool
	}{{denied, true}, {ambiguous, false}} {
		if got := rejectedPoll(fmt.Errorf("listener: %w", tc.cause)); got != tc.rejected {
			t.Fatalf("cause=%v rejected=%t want=%t", tc.cause, got, tc.rejected)
		}
	}
}

func TestDrainLimitUnconfirmedOffer(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name         string
		prior, drain int
		acknowledged bool
		fault        error
	}{
		{"first rejected", 0, 0, true, &scaleset.Error{Kind: scaleset.ErrorForbidden, StatusCode: 403}},
		{"first reply lost", 0, 0, true, &scaleset.Error{Kind: scaleset.ErrorTransport}},
		{"stale maximum", 3, 0, false, &scaleset.Error{Kind: scaleset.ErrorTransport}},
		{"shrink rejected", 3, 3, true, &scaleset.Error{Kind: scaleset.ErrorForbidden, StatusCode: 403, Operation: "poll"}},
		{"wrapped rejection", 3, 3, true, fmt.Errorf("listener: %w", &scaleset.Error{Kind: scaleset.ErrorForbidden, StatusCode: 403, Operation: "poll"})},
		{"shrink reply lost", 3, 3, true, &scaleset.Error{Kind: scaleset.ErrorTransport}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			h := prepareDrainOffer(t, tc.prior, tc.drain, 1, tc.acknowledged)
			if tc.drain > 0 {
				h = liveDrainOffer(t, tc.prior, 1)
			}
			h.controller.backoff.MaxAttempts = 1
			h.scaleSets.Errors["statistics:1"] = tc.fault
			result, err := h.controller.Step(t.Context())
			if !errors.Is(err, tc.fault) || len(result.Observed.Pools) != 1 || result.Observed.Pools[0].CapacityAcknowledged {
				t.Fatalf("err=%v pools=%+v", err, result.Observed.Pools)
			}
			var offered []int
			for _, call := range h.scaleSets.SnapshotCalls() {
				if call.Operation == "statistics" {
					offered = append(offered, call.MaxCapacity)
				}
			}
			if fmt.Sprint(offered) != "[1]" {
				t.Fatalf("offered=%v", offered)
			}
			requireColdHold(t, h, 2)
			want := tc.drain
			if scaleset.IsKind(tc.fault, scaleset.ErrorTransport) {
				want = min(want, 1)
			}
			if result.Observed.Pools[0].DrainServiceCapacity != want {
				t.Fatalf("initial=%+v want=%d", result.Observed.Pools, want)
			}
		})
	}
}
