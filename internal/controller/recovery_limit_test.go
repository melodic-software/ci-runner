package controller

import (
	"context"
	"errors"
	"fmt"
	"reflect"
	"testing"
	"testing/synctest"
	"time"

	"github.com/melodic-software/ci-runner/internal/model"
	"github.com/melodic-software/ci-runner/internal/scaleset"
)

type recoverySequence struct {
	scaleset.Client
	errors    []error
	listeners []string
}

type gatedPolls struct {
	scaleset.Client
	release chan struct{}
	offers  chan int
}

func (s gatedPolls) Statistics(ctx context.Context, id scaleset.Identity, offer int) (scaleset.Statistics, error) {
	s.offers <- offer
	select {
	case <-ctx.Done():
		return scaleset.Statistics{}, ctx.Err()
	case <-s.release:
		return s.Client.Statistics(ctx, id, offer)
	}
}

func TestRecoveryLimitTwoOpenPolls(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		h := competingPools(t)
		h.controller.config.Controller.ReconcileInterval.Duration = time.Second
		h.controller.config.GitHub.Targets[0].WarmIdle = 0
		gate := gatedPolls{Client: h.scaleSets, release: make(chan struct{}), offers: make(chan int, 16)}
		h.controller.deps.ScaleSets = gate
		done := make(chan error, 1)
		go func() {
			_, err := h.controller.Step(t.Context())
			done <- err
		}()
		synctest.Wait()
		time.Sleep(3 * time.Second)
		synctest.Wait()
		close(gate.release)
		if err := <-done; err != nil {
			t.Fatal(err)
		}
		close(gate.offers)
		var offers []int
		for n := range gate.offers {
			offers = append(offers, n)
		}
		if !reflect.DeepEqual(offers, []int{2, 2}) {
			t.Fatalf("healthy offers were restarted: %v", offers)
		}
	})
}

func (s *recoverySequence) Statistics(ctx context.Context, id scaleset.Identity, limit int) (scaleset.Statistics, error) {
	s.listeners = append(s.listeners, id.ListenerID)
	stats, err := s.Client.Statistics(ctx, id, limit)
	if err == nil && len(s.errors) > 0 {
		err, s.errors = s.errors[0], s.errors[1:]
	}
	return stats, err
}

func TestRecoveryLimitEnsureFailureWithHealthyPeer(t *testing.T) {
	t.Parallel()
	h := competingPools(t)
	ctx := t.Context()
	if _, err := h.controller.Step(ctx); err != nil {
		t.Fatal(err)
	}
	h.scaleSets.Errors["ensure:org"] = &scaleset.Error{Kind: scaleset.ErrorForbidden, StatusCode: 403, Operation: "ensure"}
	recorder := &notifyingStateStore{StateStore: h.store, saved: make(chan model.ObservedState, 8)}
	h.controller.deps.State = recorder
	if _, err := h.controller.Step(ctx); err == nil || len(recorder.saved) < 2 {
		t.Fatalf("failed ensure: %v saves=%d", err, len(recorder.saved))
	}
	checkpoint := <-recorder.saved
	if checkpoint.Pools[0].CapacityAcknowledged || checkpoint.Pools[0].DrainServiceCapacity != 2 {
		t.Fatalf("no offer was sent to org: %+v", checkpoint.Pools)
	}
	if err := h.store.SaveObserved(ctx, checkpoint); err != nil {
		t.Fatal(err)
	}
	requireColdHold(t, h, 2)
}

func TestRecoveryLimitDenialAfterSubmission(t *testing.T) {
	t.Parallel()
	for _, op := range []string{"acquire jobs", "acknowledge message", "poll"} {
		t.Run(op, func(t *testing.T) {
			h := liveDrainOffer(t, 3, 1)
			denied := &scaleset.Error{Operation: op, StatusCode: 403, Kind: scaleset.ErrorForbidden}
			client := &recoverySequence{Client: h.scaleSets, errors: []error{denied}}
			if op == "poll" {
				client.errors = []error{&scaleset.Error{Kind: scaleset.ErrorTransport}, denied}
			}
			h.controller.backoff = BackoffPolicy{Initial: time.Millisecond, Maximum: time.Millisecond, Multiplier: 1, MaxAttempts: 2}
			h.controller.deps.ScaleSets = client
			step, err := h.controller.Step(t.Context())
			if !errors.Is(err, denied) || len(client.errors) != 0 || step.Observed.Pools[0].DrainServiceCapacity != 1 {
				t.Fatalf("attempts=%v err=%v pools=%+v", client.listeners, err, step.Observed.Pools)
			}
			requireColdHold(t, h, 2)
		})
	}
}

func TestRecoveryLimitReenableAfterHeldDrain(t *testing.T) {
	t.Parallel()
	for _, reject := range []bool{true, false} {
		t.Run(fmt.Sprint(reject), func(t *testing.T) {
			h := liveDrainOffer(t, 3, 0)
			ctx := t.Context()
			h.controller.backoff.MaxAttempts = 1
			h.runtime.workers = []model.Worker{{ID: "busy", PoolID: "org", State: model.WorkerBusy}}
			fault := &scaleset.Error{Kind: scaleset.ErrorTransport, Operation: "poll"}
			h.controller.deps.ScaleSets = missingReply{Client: h.scaleSets, fault: fault}
			if _, err := h.controller.Step(ctx); !errors.Is(err, fault) {
				t.Fatal(err)
			}
			if err := h.store.SaveDesired(ctx, model.DesiredState{SchemaVersion: 1, Mode: model.ModeDisabled}); err != nil {
				t.Fatal(err)
			}
			h.controller.deps.ScaleSets = h.scaleSets
			h.scaleSets.Stats["statistics:1"] = scaleset.Statistics{TotalAssignedJobs: 2}
			for range 2 {
				step, err := h.controller.Step(ctx)
				if err != nil || h.runtime.startCount() != 0 || !h.runtime.hasWorker("busy") || !hasProblem(step.Observed.Problems, "assigned-job-capacity-unavailable", "org") {
					t.Fatalf("drain: %v workers=%+v pools=%+v", err, h.runtime.snapshot(), step.Observed.Pools)
				}
			}
			if err := h.store.SaveDesired(ctx, model.DesiredState{SchemaVersion: 1, Mode: model.ModeEnabled}); err != nil {
				t.Fatal(err)
			}
			probe := &launchObserver{Client: h.scaleSets, h: h}
			h.controller.deps.ScaleSets = probe
			if reject {
				h.scaleSets.Errors["statistics:1"] = fault
				if _, err := h.controller.Step(ctx); !errors.Is(err, fault) || h.runtime.startCount() != 0 {
					t.Fatalf("unconfirmed: %v starts=%d", err, h.runtime.startCount())
				}
				delete(h.scaleSets.Errors, "statistics:1")
			}
			step, err := h.controller.Step(ctx)
			if err != nil || probe.starts != 0 || probe.offer < 2 || h.runtime.startCount() != 1 || !h.runtime.hasWorker("busy") {
				t.Fatalf("recovery: %v pre=%d offer=%d starts=%d workers=%+v pools=%+v", err, probe.starts, probe.offer, h.runtime.startCount(), h.runtime.snapshot(), step.Observed.Pools)
			}
			if _, err := h.controller.Step(ctx); err != nil || h.runtime.startCount() != 1 {
				t.Fatalf("repeated start: %v starts=%d", err, h.runtime.startCount())
			}
		})
	}
}

func TestRecoveryLimitTransferAcrossWriteFailure(t *testing.T) {
	t.Parallel()
	for _, lost := range []bool{false, true} {
		t.Run(fmt.Sprint(lost), func(t *testing.T) {
			h := competingPools(t)
			ctx := t.Context()
			cfg := &h.controller.config
			cfg.Resources.MaximumConcurrentWorkers = 3
			org, review := &cfg.GitHub.Targets[0], &cfg.GitHub.Targets[1]
			org.WarmIdle, org.MaxCapacity, org.Priority = 0, 3, 0
			review.MaxCapacity, review.Priority = 1, 10
			if err := h.store.SaveObserved(ctx, model.ObservedState{SchemaVersion: 1, Pools: []model.PoolObservation{
				{ID: "org", ScaleSetID: 1, ListenerID: "regular", CapacityAcknowledged: true},
				{ID: "review", ScaleSetID: 2, ListenerID: "review", CapacityAcknowledged: true},
			}}); err != nil {
				t.Fatal(err)
			}
			h.scaleSets.Stats["statistics:2"] = scaleset.Statistics{TotalAssignedJobs: 1}
			fault := errors.New("disk unavailable")
			h.controller.deps.State = &interruptedObservation{StateStore: h.store, permanent: true, fault: fault}
			h.controller.backoff.MaxAttempts = 1
			if lost {
				h.scaleSets.Errors["statistics:1"] = &scaleset.Error{Kind: scaleset.ErrorTransport}
			}
			for step, want := range [][2]int{{3, 0}, {2, 0}, {2, 1}} {
				offset := len(h.scaleSets.SnapshotCalls())
				if _, err := h.controller.Step(ctx); !errors.Is(err, fault) {
					t.Fatalf("step %d: %v", step, err)
				}
				got := [2]int{-1, -1}
				for _, call := range h.scaleSets.SnapshotCalls()[offset:] {
					if call.Operation == "statistics" {
						got[call.ScaleSetID-1] = call.MaxCapacity
					}
				}
				if got != want {
					t.Fatalf("step %d offered %v, want %v", step, got, want)
				}
				delete(h.scaleSets.Errors, "statistics:1")
			}
		})
	}
}

func TestRecoveryLimitSiblingAfterLostIncrease(t *testing.T) {
	t.Parallel()
	prev := model.ObservedState{Pools: []model.PoolObservation{
		{ID: "org", ScaleSetID: 1, MaxCapacity: 0, CapacityAcknowledged: false},
		{ID: "review", ScaleSetID: 2, MaxCapacity: 0, CapacityAcknowledged: true},
	}}
	plan := map[string]int{"org": 2, "review": 1}
	if got := sequenceCapacityTransfer(prev, plan); !reflect.DeepEqual(got, map[string]int{"org": 2, "review": 0}) {
		t.Fatalf("first transfer=%v", got)
	}
	prev.Pools[0].CapacityAcknowledged, prev.Pools[0].MaxCapacity = true, 2
	if got := sequenceCapacityTransfer(prev, plan); !reflect.DeepEqual(got, plan) {
		t.Fatalf("second transfer=%v", got)
	}
}

func TestRecoveryLimitSessionChangeResetsEmptyCount(t *testing.T) {
	t.Parallel()
	h := newHarness(t, model.ModeDisabled)
	for index, listener := range []string{"old", "new", "new"} {
		h.scaleSets.Identities["org"] = scaleset.Identity{ScaleSetID: 1, ListenerID: listener}
		step, err := h.controller.Step(t.Context())
		want := []int{1, 1, 2}[index]
		if err != nil || step.Observed.Pools[0].ZeroCapacityConfirmations != want {
			t.Fatalf("step %d: %v %+v", index, err, step.Observed.Pools)
		}
	}
}

func TestRecoveryLimitSilentListener(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name            string
		failures, calls int
	}{
		{"redelivery", 1, 2},
		{"fresh session", 2, 3},
		{"still silent", 4, 4},
	} {
		t.Run(tc.name, func(t *testing.T) {
			h := newHarness(t, model.ModeDisabled)
			ctx := t.Context()
			h.runtime.workers = []model.Worker{{ID: "busy", PoolID: "org", State: model.WorkerBusy}}
			if _, err := h.controller.Step(ctx); err != nil {
				t.Fatal(err)
			}
			h.controller.backoff = BackoffPolicy{Initial: time.Millisecond, Maximum: time.Millisecond, Multiplier: 1, MaxAttempts: 2}
			client := &recoverySequence{Client: h.scaleSets}
			h.controller.deps.ScaleSets = client
			for range tc.failures {
				client.errors = append(client.errors, &scaleset.Error{Kind: scaleset.ErrorTransport, Operation: "poll", Err: scaleset.ErrStatisticsStale})
			}
			step, err := h.controller.Step(ctx)
			if len(client.listeners) != tc.calls || !h.runtime.hasWorker("busy") || h.runtime.startCount() != 0 ||
				(client.listeners[0] == client.listeners[tc.calls-1]) != (tc.calls == 2) {
				t.Fatalf("err=%v calls=%v workers=%+v", err, client.listeners, h.runtime.snapshot())
			}
			pool := step.Observed.Pools[0]
			want := 1
			if tc.failures == tc.calls {
				want = 0
			}
			if pool.ZeroCapacityConfirmations != want || pool.CapacityAcknowledged != (want > 0) ||
				(want == 0 && !errors.Is(err, scaleset.ErrStatisticsStale)) || (want > 0 && err != nil) {
				t.Fatalf("err=%v pool=%+v", err, pool)
			}
		})
	}
}
