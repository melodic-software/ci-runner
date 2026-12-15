package controller

import (
	"context"
	"errors"
	"fmt"
	"testing"

	"github.com/melodic-software/ci-runner/internal/scaleset"
)

func TestDiagnosticInterruptedRestart(t *testing.T) {
	t.Parallel()
	for _, tc := range []drainTransition{
		{"first positive", 0, 1, 1, 1},
		{"shrink", 3, 1, 2, 1},
		{"zero with work", 3, 0, 2, 3},
		{"empty zero", 3, 0, 0, 0},
	} {
		for _, replace := range []bool{false, true} {
			t.Run(fmt.Sprintf("%s/replaced_%t", tc.name, replace), func(t *testing.T) {
				tc.checkRestart(t, &interruptedObservation{permanent: true, replace: replace})
			})
		}
	}
}

type missingReply struct {
	scaleset.Client
	fault error
}

func (s missingReply) Statistics(ctx context.Context, id scaleset.Identity, offer int) (scaleset.Statistics, error) {
	if _, err := s.Client.Statistics(ctx, id, offer); err != nil {
		return scaleset.Statistics{}, err
	}
	return scaleset.Statistics{}, s.fault
}

func TestDiagnosticLostAcknowledgement(t *testing.T) {
	t.Parallel()
	for _, tc := range []drainTransition{
		{"first positive", 0, 1, 1, 1},
		{"shrink", 3, 1, 2, 1},
		{"zero with work", 3, 0, 2, 3},
		{"empty zero", 3, 0, 0, 0},
	} {
		for _, rejected := range []bool{false, true} {
			t.Run(fmt.Sprintf("%s/rejected_%t", tc.name, rejected), func(t *testing.T) {
				h := liveDrainOffer(t, tc.prior, tc.offered)
				h.controller.backoff.MaxAttempts = 1
				fault := &scaleset.Error{Kind: scaleset.ErrorTransport}
				h.controller.deps.ScaleSets = missingReply{Client: h.scaleSets, fault: fault}
				want := min(tc.prior, tc.offered)
				if rejected {
					fault = &scaleset.Error{Kind: scaleset.ErrorForbidden, StatusCode: 403, Operation: "poll"}
					h.scaleSets.Errors["statistics:1"] = fault
					want = tc.prior
				}
				h.scaleSets.Stats["statistics:1"] = scaleset.Statistics{TotalAssignedJobs: tc.assigned}
				result, err := h.controller.Step(t.Context())
				if !errors.Is(err, fault) || len(result.Observed.Pools) != 1 || result.Observed.Pools[0].CapacityAcknowledged {
					t.Fatalf("missing fault: %v pools=%+v", err, result.Observed.Pools)
				}
				var offers []int
				for _, call := range h.scaleSets.SnapshotCalls() {
					if call.Operation == "statistics" {
						offers = append(offers, call.MaxCapacity)
					}
				}
				if len(offers) != 1 || offers[0] != tc.offered {
					t.Fatalf("offers=%v want %d", offers, tc.offered)
				}
				pending := max(1, tc.assigned)
				if got := result.Observed.Pools[0].DrainServiceCapacity; got != want {
					t.Fatalf("prior=%d offered=%d wantDrain=%d gotDrain=%d", tc.prior, tc.offered, want, got)
				}
				requireColdHold(t, h, pending)
			})
		}
	}
}
