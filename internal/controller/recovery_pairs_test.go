package controller

import (
	"context"
	"errors"
	"fmt"
	"reflect"
	"testing"
	"testing/synctest"

	"github.com/melodic-software/ci-runner/internal/model"
	"github.com/melodic-software/ci-runner/internal/scaleset"
)

type lostListenerResult struct {
	scaleset.Client
	fault    error
	accepted bool
}

func (s *lostListenerResult) Statistics(ctx context.Context, id scaleset.Identity, offer int) (scaleset.Statistics, error) {
	_, err := s.Client.Statistics(ctx, id, offer)
	s.accepted = err == nil
	return scaleset.Statistics{}, s.fault
}

func TestRecoveryInputPairs(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name                               string
		prior, offer, current, left, right int
		lostWrites, bothAccepted           bool
		wantLeft, wantRight                int
	}{
		{"first positive", 0, 1, 1, 1, 0, false, false, 1, 0},
		{"smaller positive", 3, 1, 2, 2, 0, false, false, 1, 2},
		{"zero with lost replies", 3, 0, 1, 0, 1, false, true, 0, 1},
		{"zero with lost closing writes", 3, 0, 1, 0, 1, true, true, 0, 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				var saved [2]model.ObservedState
				var desired [2]model.DesiredState
				var started [2]int
				for side, assigned := range []int{tc.left, tc.right} {
					h := liveDrainOffer(t, tc.prior, tc.offer)
					ctx := t.Context()
					h.controller.backoff.MaxAttempts = 1
					h.scaleSets.Stats["statistics:1"] = scaleset.Statistics{TotalAssignedJobs: assigned}
					fault := &scaleset.Error{Kind: scaleset.ErrorTransport, Operation: "poll"}
					client := &lostListenerResult{Client: h.scaleSets, fault: fault}
					if tc.lostWrites {
						h.controller.deps.State = &interruptedObservation{StateStore: h.store, fault: fault, closing: true, permanent: true}
					} else {
						h.controller.deps.ScaleSets = client
						if side == 1 && !tc.bothAccepted {
							h.scaleSets.Errors["statistics:1"] = fault
						}
					}
					result, err := h.controller.Step(ctx)
					if !errors.Is(err, fault) || len(result.Observed.Pools) != 1 ||
						result.Observed.Pools[0].CapacityAcknowledged != tc.lostWrites ||
						(!tc.lostWrites && client.accepted != (side == 0 || tc.bothAccepted)) {
						t.Fatalf("side=%d invalid fault=%v result=%+v", side, err, result.Observed.Pools)
					}
					var offers []int
					for _, call := range h.scaleSets.SnapshotCalls() {
						if call.Operation == "statistics" {
							offers = append(offers, call.MaxCapacity)
						}
					}
					if fmt.Sprint(offers) != fmt.Sprintf("[%d]", tc.offer) {
						t.Fatalf("offered=%v", offers)
					}
					saved[side], err = h.store.LoadObserved(ctx)
					if err != nil {
						t.Fatal(err)
					}
					saved[side].Controller.ProcessCPUSeconds = 0
					desired[side], err = h.store.LoadDesired(ctx)
					if err != nil {
						t.Fatal(err)
					}
					_, started[side], _ = restartDraining(t, h, tc.current)
				}
				if !reflect.DeepEqual(saved[0], saved[1]) || !reflect.DeepEqual(desired[0], desired[1]) {
					t.Fatalf("histories distinguishable: observed=%+v desired=%+v", saved, desired)
				}
				if started != [2]int{} || saved[0].Pools[0].DrainServiceCapacity != min(tc.wantLeft, tc.wantRight) || tc.wantLeft == tc.wantRight {
					t.Fatalf("invalid pair starts=%v", started)
				}
				t.Logf("identical recovery inputs, starts=%v, different outcome targets=[%d %d]", started, tc.wantLeft, tc.wantRight)
			})
		})
	}
}

func TestCheckpointBeforeRejectedShrink(t *testing.T) {
	h := liveDrainOffer(t, 3, 1)
	ctx := t.Context()
	recorder := &notifyingStateStore{StateStore: h.store, saved: make(chan model.ObservedState, 8)}
	h.controller.deps.State = recorder
	fault := &scaleset.Error{Kind: scaleset.ErrorForbidden, StatusCode: 403, Operation: "poll"}
	h.scaleSets.Errors["statistics:1"] = fault
	if _, err := h.controller.Step(ctx); !errors.Is(err, fault) || len(recorder.saved) < 2 {
		t.Fatalf("fault=%v saves=%d", err, len(recorder.saved))
	}
	before, after := <-recorder.saved, <-recorder.saved
	if before.Pools[0].DrainServiceCapacity != 1 || after.Pools[0].DrainServiceCapacity != 3 {
		t.Fatalf("rejected reduction: before=%+v after=%+v", before.Pools, after.Pools)
	}
	requireColdHold(t, h, 2)
	if err := h.store.SaveObserved(ctx, before); err != nil {
		t.Fatal(err)
	}
	requireColdHold(t, h, 2)
}
