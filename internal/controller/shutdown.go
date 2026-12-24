package controller

import (
	"context"
	"errors"

	"github.com/melodic-software/ci-runner/internal/clock"
	"github.com/melodic-software/ci-runner/internal/config"
	"github.com/melodic-software/ci-runner/internal/model"
)

func (r *Reconciler) BeginShutdown() {
	r.stateMu.Lock()
	r.shuttingDown = true
	cancel := r.currentStepCancel
	r.stateMu.Unlock()
	if cancel != nil {
		cancel(errShutdownRequested)
	}
}

func (r *Reconciler) ShuttingDown() bool {
	r.stateMu.Lock()
	defer r.stateMu.Unlock()
	return r.shuttingDown
}

const shutdownDegradedStepBudget = 3

var ErrShutdownDegraded = errors.New("shutdown drain degraded: consecutive reconcile steps failed before the drain was verified")

func (r *Reconciler) Shutdown(ctx context.Context) error {
	r.BeginShutdown()
	degradedSteps := 0
	degraded := false
	for {
		if err := ctx.Err(); err != nil {
			return err
		}
		result, err := r.Step(ctx)
		if err == nil {
			degradedSteps = 0
			if shutdownDrained(result.Observed, r.config.GitHub.Targets) {
				break
			}
		} else {
			degradedSteps++
			if degradedSteps >= shutdownDegradedStepBudget {
				degraded = true
				break
			}
		}
		if err := clock.Sleep(ctx, r.config.Controller.ShutdownPollInterval.Duration); err != nil {
			return err
		}
	}

	var closeErrors []error
	if degraded {
		closeErrors = append(closeErrors, ErrShutdownDegraded)
	}
	if closer, ok := r.deps.ScaleSets.(interface{ Close(context.Context) error }); ok {
		closeErrors = append(closeErrors, closer.Close(ctx))
	}
	if closer, ok := r.deps.Workers.(interface{ Close() error }); ok {
		closeErrors = append(closeErrors, closer.Close())
	}
	return errors.Join(closeErrors...)
}

func shutdownDrained(observed model.ObservedState, targets []config.Target) bool {
	if len(observed.Pools) != len(targets) {
		return false
	}
	expected := make(map[string]struct{}, len(targets))
	for _, target := range targets {
		expected[target.ID] = struct{}{}
	}
	seen := make(map[string]struct{}, len(observed.Pools))
	for _, pool := range observed.Pools {
		if _, configured := expected[pool.ID]; !configured {
			return false
		}
		if _, duplicate := seen[pool.ID]; duplicate {
			return false
		}
		seen[pool.ID] = struct{}{}
		if !pool.CapacityAcknowledged || pool.MaxCapacity != 0 || pool.TotalAssignedJobs != 0 || pool.DrainServiceCapacity != 0 || pool.ZeroCapacityConfirmations < 2 {
			return false
		}
	}
	return !hasActiveWorkers(observed.Workers)
}
