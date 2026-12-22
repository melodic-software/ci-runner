package controller

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	"github.com/melodic-software/ci-runner/internal/config"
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

func TestBookkeepingWriteFailureReplacesUnregisteredWorkerForAssignedJob(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name       string
		dead       int
		assigned   int
		wantStarts int
	}{
		{name: "one dead worker", dead: 1, assigned: 1, wantStarts: 1},
		{name: "dead workers keep their host slots", dead: 2, assigned: 2, wantStarts: 1},
		{name: "every slot held", dead: 3, assigned: 1, wantStarts: 0},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			t.Parallel()
			failure := &WorkerBookkeepingError{Err: errors.New("jobs.json is open in another process")}
			harness, runtime := newBookkeepingHarness(t, model.ModeEnabled, failure)
			harness.controller.config.GitHub.Targets[0].WarmIdle = 0
			harness.runtime.workers = registeredIdleWorkers(test.dead)
			harness.scaleSets.MissingRunners = map[int64]bool{}
			for _, worker := range harness.runtime.workers {
				harness.scaleSets.MissingRunners[worker.RunnerID] = true
			}
			harness.scaleSets.Stats["statistics:1"] = scaleset.Statistics{TotalAssignedJobs: test.assigned}

			for step := range 6 {
				result, err := harness.controller.Step(t.Context())
				if !errors.Is(err, failure) {
					t.Fatalf("step error = %v, want the write failure", err)
				}
				if starts := harness.runtime.startCount(); starts != test.wantStarts {
					t.Fatalf("worker starts after step %d = %d, want %d", step, starts, test.wantStarts)
				}
				if short := hasProblem(result.Observed.Problems, "assigned-job-capacity-unavailable", "org"); short != (test.wantStarts < test.assigned) {
					t.Fatalf("problems = %#v, want an uncovered job named only when one waits", result.Observed.Problems)
				}
			}
			if workers := harness.runtime.snapshot(); len(workers) != test.dead+test.wantStarts {
				t.Fatalf("workers = %d, want the dead ones kept until bookkeeping recovers", len(workers))
			}

			runtime.setFailure(nil)
			for range 2 {
				if _, err := harness.controller.Step(t.Context()); err != nil {
					t.Fatal(err)
				}
			}
			workers := harness.runtime.snapshot()
			if len(workers) != test.assigned {
				t.Fatalf("workers after recovery = %#v, want one for each of %d assigned jobs", workers, test.assigned)
			}
			for _, worker := range workers {
				if harness.scaleSets.MissingRunners[worker.RunnerID] {
					t.Errorf("unregistered worker %s was not retired after recovery", worker.ID)
				}
			}
		})
	}
}

func TestBookkeepingWriteFailureKeepsCapacityBelowTheIdleCount(t *testing.T) {
	t.Parallel()
	limitTo := func(limit int) func(*testing.T, *harness) {
		return func(t *testing.T, h *harness) {
			t.Helper()
			desired := model.DesiredState{SchemaVersion: 1, Mode: model.ModeEnabled, TemporaryCapacityOverride: &limit, UpdatedAt: h.now}
			if err := h.store.SaveDesired(t.Context(), desired); err != nil {
				t.Fatal(err)
			}
		}
	}
	tests := []struct {
		name  string
		limit func(*testing.T, *harness)
		want  int
	}{
		{name: "override 2", limit: limitTo(2), want: 2},
		{name: "override 1", limit: limitTo(1), want: 1},
		{name: "override 0", limit: limitTo(0), want: 0},
		{name: "interactive cap 1", want: 1, limit: func(_ *testing.T, h *harness) {
			h.controller.config.Resources.InteractiveMaximumConcurrentWorkers = 1
			h.controller.config.Resources.InteractiveIdleThreshold = config.Duration{Duration: time.Minute}
			h.controller.deps.Presence = newPresence(0)
		}},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			t.Parallel()
			failure := &WorkerBookkeepingError{Err: errors.New("jobs.json is open in another process")}
			harness, runtime := newBookkeepingHarness(t, model.ModeEnabled, failure)
			harness.runtime.workers = registeredIdleWorkers(3)
			test.limit(t, harness)

			for range 4 {
				if _, err := harness.controller.Step(t.Context()); !errors.Is(err, failure) {
					t.Fatalf("step error = %v, want the write failure", err)
				}
			}
			want := []int{test.want, test.want, test.want, test.want}
			if offered := offeredCapacities(harness); !slices.Equal(offered, want) {
				t.Fatalf("offered capacities = %v, want %v", offered, want)
			}
			if starts, removed := harness.runtime.startCount(), deregistrations(harness); starts != 0 || removed != 0 {
				t.Fatalf("starts=%d deregistrations=%d, want neither", starts, removed)
			}

			runtime.setFailure(nil)
			for range 4 {
				if _, err := harness.controller.Step(t.Context()); err != nil {
					t.Fatal(err)
				}
			}
			if offered, workers := offeredCapacities(harness), harness.runtime.snapshot(); offered[len(offered)-1] != test.want || len(workers) > max(test.want, 1) {
				t.Fatalf("after recovery: offered capacities = %v workers = %d, want %d and the surplus retired", offered, len(workers), test.want)
			}
		})
	}
}

type timedSiblingPoll struct {
	*asymmetricPollScaleSet
	hold        time.Duration
	interrupted bool
}

func (s *timedSiblingPoll) Statistics(ctx context.Context, identity scaleset.Identity, maxCapacity int) (scaleset.Statistics, error) {
	s.mu.Lock()
	poolID := s.scaleSetPool[identity.ScaleSetID]
	s.mu.Unlock()
	if poolID == s.idlePool {
		select {
		case <-ctx.Done():
			s.interrupted = true
			return scaleset.Statistics{}, ctx.Err()
		case <-time.After(s.hold):
		}
	}
	return s.Client.Statistics(ctx, identity, maxCapacity)
}

func TestUnregisteredWorkerHoldingTheLastSlotDoesNotInterruptPeerPolls(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		harness := competingPools(t)
		failure := &WorkerBookkeepingError{Err: errors.New("jobs.json is open in another process")}
		harness.controller.deps.Workers = &bookkeepingRuntime{testRuntime: harness.runtime, failure: failure}
		harness.controller.config.Resources.MaximumConcurrentWorkers = 1
		for index := range harness.controller.config.GitHub.Targets {
			harness.controller.config.GitHub.Targets[index].WarmIdle = 0
		}
		harness.runtime.workers = registeredIdleWorkers(1)
		harness.scaleSets.MissingRunners = map[int64]bool{41: true}
		harness.scaleSets.Stats["statistics:1"] = scaleset.Statistics{TotalAssignedJobs: 1}
		polls := &timedSiblingPoll{asymmetricPollScaleSet: &asymmetricPollScaleSet{Client: harness.scaleSets, idlePool: "review"}, hold: time.Second}
		harness.controller.deps.ScaleSets = polls

		for range 2 {
			polls.interrupted = false
			if _, err := harness.controller.Step(t.Context()); !errors.Is(err, failure) {
				t.Fatalf("step error = %v, want the write failure", err)
			}
		}
		if polls.interrupted {
			t.Fatal("a peer poll was cut short for a job that no free host slot can serve")
		}
	})
}
