package controller

import (
	"context"
	"errors"
	"fmt"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	"github.com/melodic-software/ci-runner/internal/model"
	"github.com/melodic-software/ci-runner/internal/scaleset"
)

type bookkeepingRuntime struct {
	*testRuntime
	bookkeepingMu sync.Mutex
	failure       error
}

func (r *bookkeepingRuntime) setFailure(err error) {
	r.bookkeepingMu.Lock()
	defer r.bookkeepingMu.Unlock()
	r.failure = err
}

func (r *bookkeepingRuntime) List(ctx context.Context) ([]model.Worker, error) {
	workers, err := r.testRuntime.List(ctx)
	r.bookkeepingMu.Lock()
	defer r.bookkeepingMu.Unlock()
	return workers, errors.Join(err, r.failure)
}

func (r *bookkeepingRuntime) ListSnapshot(ctx context.Context) ([]model.Worker, error) {
	return r.testRuntime.List(ctx)
}

func newBookkeepingHarness(t *testing.T, mode model.Mode, failure error) (*harness, *bookkeepingRuntime) {
	t.Helper()
	harness := newHarness(t, mode)
	runtime := &bookkeepingRuntime{testRuntime: harness.runtime, failure: failure}
	harness.controller.deps.Workers = runtime
	return harness, runtime
}

func registeredIdleWorkers(count int) []model.Worker {
	workers := make([]model.Worker, 0, count)
	for index := range count {
		workers = append(workers, model.Worker{
			ID: fmt.Sprintf("idle-%d", index), Name: fmt.Sprintf("runner-%d", index), PoolID: "org",
			RunnerID: int64(41 + index), State: model.WorkerIdle,
		})
	}
	return workers
}

func deregistrations(harness *harness) int {
	count := 0
	for _, call := range harness.scaleSets.SnapshotCalls() {
		if call.Operation == "remove-runner" {
			count++
		}
	}
	return count
}

func countProblems(problems []model.Problem, code string) int {
	count := 0
	for _, problem := range problems {
		if problem.Code == code {
			count++
		}
	}
	return count
}

func TestBookkeepingWriteFailureKeepsCapacityAndAcceptsNewJobs(t *testing.T) {
	t.Parallel()
	failure := &WorkerBookkeepingError{Err: errors.New("jobs.json is open in another process")}
	harness, _ := newBookkeepingHarness(t, model.ModeEnabled, failure)
	harness.scaleSets.Stats["statistics:1"] = scaleset.Statistics{TotalAssignedJobs: 2}

	for range 3 {
		result, err := harness.controller.Step(t.Context())
		if !errors.Is(err, failure) {
			t.Fatalf("step error = %v, want the write failure reported", err)
		}
		assertProblemCode(t, result.Observed.Problems, "worker-bookkeeping-error")
		if result.NewWorkBlocked {
			t.Fatal("a bookkeeping write failure blocked new work")
		}
		if result.Observed.Resources != healthyReading || result.Observed.ResourceGate != (model.ResourceGateState{}) {
			t.Fatalf("resources=%#v gate=%#v, want the real reading and an open gate", result.Observed.Resources, result.Observed.ResourceGate)
		}
		if len(result.Observed.Workers) != 3 {
			t.Fatalf("observed workers = %d, want two for the assigned jobs and one warm", len(result.Observed.Workers))
		}
	}
	if offered := offeredCapacities(harness); fmt.Sprint(offered) != "[3 3 3]" {
		t.Fatalf("offered capacities = %v, want [3 3 3]", offered)
	}
}

func TestBookkeepingWriteFailureDefersRetirementWithoutClosingThePool(t *testing.T) {
	t.Parallel()
	failure := &WorkerBookkeepingError{Err: errors.New("jobs.json is open in another process")}
	harness, runtime := newBookkeepingHarness(t, model.ModeEnabled, failure)
	harness.runtime.workers = registeredIdleWorkers(3)

	for range 3 {
		result, err := harness.controller.Step(t.Context())
		if err == nil {
			t.Fatal("the write failure was not reported")
		}
		if result.Observed.QuiesceReason != "" {
			t.Fatalf("quiesce reason = %q, want none while the pool accepts jobs", result.Observed.QuiesceReason)
		}
	}
	if offered := offeredCapacities(harness); fmt.Sprint(offered) != "[3 3 3]" {
		t.Fatalf("offered capacities = %v, want [3 3 3] while surplus idle workers wait", offered)
	}
	if removed := deregistrations(harness); removed != 0 || len(harness.runtime.snapshot()) != 3 {
		t.Fatalf("deregistrations=%d workers=%d, want no retirement", removed, len(harness.runtime.snapshot()))
	}

	runtime.setFailure(nil)
	for range 2 {
		if _, err := harness.controller.Step(t.Context()); err != nil {
			t.Fatal(err)
		}
	}
	if removed := deregistrations(harness); removed != 2 || len(harness.runtime.snapshot()) != 1 {
		t.Fatalf("after recovery: deregistrations=%d workers=%d, want two retired", removed, len(harness.runtime.snapshot()))
	}
}

func TestBookkeepingWriteFailureDefersOnlyIdleAndUnregisteredRemoval(t *testing.T) {
	t.Parallel()
	failure := &WorkerBookkeepingError{Err: errors.New("jobs.json is open in another process")}
	harness, runtime := newBookkeepingHarness(t, model.ModeDisabled, failure)
	harness.runtime.workers = append(registeredIdleWorkers(2), model.Worker{ID: "exited", Name: "exited", PoolID: "org", RunnerID: 50, State: model.WorkerExited})
	harness.scaleSets.MissingRunners = map[int64]bool{41: true}

	for range 3 {
		if _, err := harness.controller.Step(t.Context()); err == nil {
			t.Fatal("the write failure was not reported")
		}
	}
	if !harness.runtime.hasWorker("idle-0") || !harness.runtime.hasWorker("idle-1") || harness.runtime.hasWorker("exited") {
		t.Fatalf("workers = %#v, want only the exited one removed", harness.runtime.snapshot())
	}
	if removed := deregistrations(harness); removed != 0 {
		t.Fatalf("deregistrations = %d, want none", removed)
	}

	runtime.setFailure(nil)
	if _, err := harness.controller.Step(t.Context()); err != nil {
		t.Fatal(err)
	}
	if workers := harness.runtime.snapshot(); len(workers) != 0 {
		t.Fatalf("workers after recovery = %#v, want both retired", workers)
	}
}

func TestBookkeepingWriteFailureLeavesTheOpenPollAlone(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		failure := &WorkerBookkeepingError{Err: errors.New("jobs.json is open in another process")}
		harness, _ := newBookkeepingHarness(t, model.ModeEnabled, failure)
		harness.runtime.workers = registeredIdleWorkers(3)
		harness.controller.deps.ScaleSets = delayedStatisticsScaleSets{
			ScaleSetClient: harness.scaleSets,
			delay:          3*harness.controller.config.Controller.ReconcileInterval.Duration + time.Second,
		}

		if _, err := harness.controller.Step(t.Context()); !errors.Is(err, failure) {
			t.Fatalf("step error = %v, want only the write failure", err)
		}
		if offered := offeredCapacities(harness); fmt.Sprint(offered) != "[3]" {
			t.Fatalf("offered capacities = %v, want one uninterrupted poll [3]", offered)
		}
	})
}

func TestUnreadableJobIndexFromListingBlocksNewWork(t *testing.T) {
	t.Parallel()
	for _, count := range []int{0, 1} {
		t.Run(fmt.Sprintf("%d workers", count), func(t *testing.T) {
			t.Parallel()
			failure := &WorkerBookkeepingError{Err: errors.New("jobs.json is corrupt"), JobIndexUnreadable: true}
			harness, _ := newBookkeepingHarness(t, model.ModeEnabled, failure)
			harness.runtime.workers = registeredIdleWorkers(count)
			harness.jobs.err = failure.Err

			for range 3 {
				result, err := harness.controller.Step(t.Context())
				if !errors.Is(err, failure) {
					t.Fatalf("step error = %v, want the read failure on every step so it can escalate", err)
				}
				assertBlockedWithRealReading(t, result, "job-index-error")
				if reported := countProblems(result.Observed.Problems, "job-index-error"); reported != 1 {
					t.Errorf("job-index-error reported %d times, want once", reported)
				}
				if len(result.Observed.Workers) != count {
					t.Errorf("observed workers = %d, want the complete list of %d", len(result.Observed.Workers), count)
				}
			}
			if offered := offeredCapacities(harness); fmt.Sprint(offered) != "[0 0 0]" {
				t.Errorf("offered capacities = %v, want [0 0 0]", offered)
			}
			if starts, removed := harness.runtime.startCount(), deregistrations(harness); starts != 0 || removed != 0 {
				t.Errorf("starts=%d deregistrations=%d, want neither", starts, removed)
			}
		})
	}
}
