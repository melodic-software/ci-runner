package controller

import (
	"context"
	"testing"

	"github.com/melodic-software/ci-runner/internal/model"
	"github.com/melodic-software/ci-runner/internal/scaleset"
)

type stepOutcome struct {
	result ReconcileResult
	err    error
}

func startStep(ctx context.Context, reconciler *Reconciler) <-chan stepOutcome {
	done := make(chan stepOutcome, 1)
	go func() {
		result, err := reconciler.Step(ctx)
		done <- stepOutcome{result: result, err: err}
	}()
	return done
}

func healthyResources(availableGiB uint64) model.ResourceSnapshot {
	return model.ResourceSnapshot{TotalMemoryBytes: 64 << 30, AvailableMemoryBytes: availableGiB << 30, CPUUtilizationPercent: 10}
}

func saveReadyPool(t *testing.T, h *harness, assigned, capacity int) {
	t.Helper()
	if err := h.store.SaveObserved(context.Background(), model.ObservedState{
		SchemaVersion: 1, Phase: model.PhaseReady, HeartbeatAt: h.now,
		Pools: []model.PoolObservation{{
			ID: "org", ScaleSetID: 1, ListenerID: "listener-org",
			TotalAssignedJobs: assigned, MaxCapacity: capacity, CapacityAcknowledged: true,
		}},
	}); err != nil {
		t.Fatal(err)
	}
}

func saveAssignedOffer(t *testing.T, h *harness, maxCapacity int) {
	t.Helper()
	if err := h.store.SaveObserved(t.Context(), model.ObservedState{SchemaVersion: 1, Pools: []model.PoolObservation{{
		ID: "org", ScaleSetID: 1, ListenerID: "listener-org", TotalAssignedJobs: 2,
		MaxCapacity: maxCapacity, DrainServiceCapacity: 3, CapacityAcknowledged: true,
	}}}); err != nil {
		t.Fatal(err)
	}
}

func busyPair() []model.Worker {
	return []model.Worker{{ID: "a", PoolID: "org", State: model.WorkerBusy}, {ID: "b", PoolID: "org", State: model.WorkerBusy}}
}

func offeredCapacities(calls []scaleset.Call, scaleSetID int64) []int {
	var offered []int
	for _, call := range calls {
		if call.Operation == "statistics" && call.ScaleSetID == scaleSetID {
			offered = append(offered, call.MaxCapacity)
		}
	}
	return offered
}
