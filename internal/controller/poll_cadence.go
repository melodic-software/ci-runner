package controller

import (
	"context"
	"errors"
	"maps"
	"time"

	"github.com/melodic-software/ci-runner/internal/config"
	"github.com/melodic-software/ci-runner/internal/model"
	"github.com/melodic-software/ci-runner/internal/scaleset"
)

type pollCadenceState struct {
	desired           model.DesiredState
	beforePoll        model.ObservedState
	observed          model.ObservedState
	pools             []PoolSnapshot
	workers           []model.Worker
	desktop           model.DesktopStatus
	advertised        map[string]int
	operationProblems []model.Problem
	forcedZero        bool
	retirementBlocked bool
	checkpointErr     error
	engineMemoryTotal uint64
}

type withdrawnOffer struct {
	identity scaleset.Identity
	limit    int
}

type pollCadenceResult struct {
	memoryLimits  map[string]int
	observed      model.ObservedState
	checkpointErr error
	superseded    bool
}

func boundPendingDrain(checkpoint *model.ObservedState, offered map[string]int) {
	for i := range checkpoint.Pools {
		pool := &checkpoint.Pools[i]
		if limit, ok := offered[pool.ID]; ok && pool.ScaleSetID > 0 && pool.ListenerID != "" && limit < pool.DrainServiceCapacity {
			pool.DrainServiceCapacity = limit
			pool.CapacityAcknowledged = false
		}
	}
}

type pollCheckpointInput struct {
	previous          model.ObservedState
	pools             []PoolSnapshot
	workers           []model.Worker
	resources         model.ResourceSnapshot
	power             model.PowerSnapshot
	desktop           model.DesktopStatus
	plan              Plan
	now               time.Time
	operationProblems []model.Problem
}

func (r *Reconciler) pollCheckpoint(input pollCheckpointInput) model.ObservedState {
	previousPools := make(map[string]model.PoolObservation, len(input.previous.Pools))
	for _, pool := range input.previous.Pools {
		previousPools[pool.ID] = pool
	}
	observedPools := make([]model.PoolObservation, 0, len(r.config.GitHub.Targets))
	for _, target := range r.config.GitHub.Targets {
		pool := findPool(input.pools, target.ID)
		prior := previousPools[target.ID]
		acknowledged := prior.CapacityAcknowledged && !pool.AssignmentsUnconfirmed &&
			prior.MaxCapacity == input.plan.AdvertisedCapacity[target.ID] &&
			prior.ScaleSetID == pool.Identity.ScaleSetID &&
			prior.ListenerID == pool.Identity.ListenerID
		updatedAt := r.poolAcknowledgementTransitionAt(poolAcknowledgementState{
			targetID:        target.ID,
			prior:           prior,
			scaleSetID:      pool.Identity.ScaleSetID,
			listenerID:      pool.Identity.ListenerID,
			capacity:        prior.MaxCapacity,
			pendingCapacity: input.plan.AdvertisedCapacity[target.ID],
			acknowledged:    acknowledged,
			now:             input.now,
		})
		observedPools = append(observedPools, model.PoolObservation{
			ID: target.ID, ScaleSetID: pool.Identity.ScaleSetID, ListenerID: pool.Identity.ListenerID,
			TotalAssignedJobs: pool.TotalAssignedJobs, MaxCapacity: prior.MaxCapacity, CapacityAcknowledged: acknowledged,
			DrainServiceCapacity: pool.DrainServiceCapacity,
			DesiredWorkers:       input.plan.DesiredWorkers[target.ID], UpdatedAt: updatedAt,
		})
	}

	phase := input.plan.Phase
	if len(input.operationProblems) > 0 {
		phase = model.PhaseDegraded
	}
	var drainStartedAt *time.Time
	if input.plan.Phase == model.PhaseDraining {
		drainStartedAt = input.previous.DrainStartedAt
		if drainStartedAt == nil || input.now.Before(*drainStartedAt) {
			value := input.now
			drainStartedAt = &value
		}
	}
	problems := append([]model.Problem(nil), input.plan.Problems...)
	problems = append(problems, input.operationProblems...)
	return model.ObservedState{
		SchemaVersion: 1, Phase: phase, HeartbeatAt: input.now, DrainStartedAt: drainStartedAt,
		QuiesceReason: input.plan.QuiesceReason, Version: r.version,
		Pools: observedPools, Workers: append([]model.Worker(nil), input.workers...), Resources: input.resources,
		Power: input.power, Desktop: input.desktop, ResourceGate: input.plan.ResourceGate, PowerGate: input.plan.PowerGate,
		Problems: problems, Controller: r.controllerCost(), Presence: input.plan.Presence,
	}
}

func (r *Reconciler) controllerCost() model.ControllerCost {
	return model.ControllerCost{
		LastTickDurationSeconds: time.Duration(r.lastTickNanos.Load()).Seconds(),
		ProcessCPUSeconds:       processCPUSeconds(),
	}
}

func (r *Reconciler) pendingCapacitySnapshot() map[string]int {
	r.capacityMu.Lock()
	defer r.capacityMu.Unlock()
	if len(r.pendingCapacity) == 0 {
		return nil
	}
	return maps.Clone(r.pendingCapacity)
}

type poolAcknowledgementState struct {
	targetID        string
	prior           model.PoolObservation
	scaleSetID      int64
	listenerID      string
	capacity        int
	pendingCapacity int
	acknowledged    bool
	now             time.Time
}

func poolAcknowledgementTransitionAt(state poolAcknowledgementState) time.Time {
	if state.prior.UpdatedAt.IsZero() || state.prior.ScaleSetID != state.scaleSetID || state.prior.ListenerID != state.listenerID ||
		state.prior.MaxCapacity != state.capacity || state.prior.CapacityAcknowledged != state.acknowledged {
		return state.now
	}
	return state.prior.UpdatedAt
}

func (r *Reconciler) poolAcknowledgementTransitionAt(state poolAcknowledgementState) time.Time {
	transitionAt := poolAcknowledgementTransitionAt(state)
	r.capacityMu.Lock()
	defer r.capacityMu.Unlock()
	if r.pendingCapacity == nil {
		r.pendingCapacity = make(map[string]int)
	}
	if state.acknowledged {
		delete(r.pendingCapacity, state.targetID)
		return transitionAt
	}
	if previous, found := r.pendingCapacity[state.targetID]; found && previous != state.pendingCapacity {
		transitionAt = state.now
	}
	r.pendingCapacity[state.targetID] = state.pendingCapacity
	return transitionAt
}

func (r *Reconciler) watchPollCadence(ctx context.Context, cancel context.CancelCauseFunc, state pollCadenceState) pollCadenceResult {
	result := pollCadenceResult{observed: state.observed, checkpointErr: state.checkpointErr}
	ticker := time.NewTicker(r.config.Controller.ReconcileInterval.Duration)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return result
		case <-ticker.C:
		}

		now := time.Now().UTC()
		checkpoint := state.observed
		var observationErr error
		observationSources := make([]string, 0, 3)
		if !state.forcedZero {
			power, powerErr := r.deps.Power.Snapshot(ctx)
			if powerErr != nil {
				observationSources = append(observationSources, "power")
			}
			resources, resourceErr := r.deps.Resources.Snapshot(ctx)
			if resourceErr != nil {
				observationSources = append(observationSources, "resources")
			}
			workers, workerErr := r.listWorkerSnapshot(ctx)
			if workerErr != nil {
				observationSources = append(observationSources, "workers")
			} else {
				workers, workerErr = r.enrichWorkerJobs(ctx, workers)
				if workerErr != nil {
					observationSources = append(observationSources, "worker-jobs")
				}
			}
			if ctx.Err() != nil {
				return result
			}
			observationErr = errors.Join(powerErr, resourceErr, workerErr)
			if observationErr == nil {
				if !sameWorkerInventory(state.workers, workers) {
					cancel(errReconcileInputsChanged)
					return result
				}
				input := PlanInput{
					Config: r.config, Desired: state.desired, Previous: checkpoint, CapacityHysteresis: state.advertised, Pools: state.pools,
					Workers: workers, Resources: resources, Power: power, Desktop: state.desktop,
					EngineMemoryTotalBytes: state.engineMemoryTotal, InputIdle: r.readInputIdle(), RetirementBlocked: state.retirementBlocked, Now: now,
				}
				r.noteInteractiveCap(ctx, input, now)
				plan := BuildPlan(input)
				r.noteResourceGate(ctx, plan.ResourceGate, resources, now)
				plan.AdvertisedCapacity = sequenceCapacityTransfer(state.beforePoll, plan.AdvertisedCapacity)
				checkpoint = r.pollCheckpoint(pollCheckpointInput{
					previous:          checkpoint,
					pools:             state.pools,
					workers:           state.workers,
					resources:         resources,
					power:             power,
					desktop:           state.desktop,
					plan:              plan,
					now:               now,
					operationProblems: state.operationProblems,
				})
				boundPendingDrain(&checkpoint, state.advertised)
				state.observed = checkpoint
				result.observed = checkpoint

				checkpointErr := r.persistPollCheckpoint(ctx, checkpoint)
				if ctx.Err() == nil {
					result.checkpointErr = checkpointErr
				}
				withdrawn := capacityDecreased(state.advertised, plan.AdvertisedCapacity) ||
					advertisedCapacityExceedsMemoryFunding(state.advertised, resources, workers, r.config, state.engineMemoryTotal)
				restored := capacityRestoredFromZero(state.advertised, plan.AdvertisedCapacity)
				if withdrawn || (restored && checkpointErr == nil) {
					message := "open listener poll was restarted to advertise restored capacity"
					if withdrawn {
						message = "open listener poll was restarted to withdraw advertised capacity"
						result.memoryLimits = memoryAffordableAdvertisedCapacity(state.advertised, resources, workers, r.config, state.engineMemoryTotal)
						r.seedPendingCapacity(result.memoryLimits)
					}
					r.writeLog(ctx, LogEvent{At: now, Code: "listener-poll-superseded", Message: message})
					result.superseded = true
					cancel(errReconcileInputsChanged)
					return result
				}
				continue
			}
		}

		checkpoint.HeartbeatAt = now
		state.observed = checkpoint
		result.observed = checkpoint
		if checkpointErr := r.persistPollCheckpoint(ctx, checkpoint); ctx.Err() == nil {
			result.checkpointErr = checkpointErr
		}
		if observationErr != nil {
			for _, source := range observationSources {
				r.writeLog(ctx, LogEvent{
					At:      now,
					Code:    "listener-cadence-observation-error",
					Message: "host observation failed during an open listener poll; the poll will restart",
					Source:  source,
				})
			}
			cancel(errReconcileInputsChanged)
			return result
		}
	}
}

func containsReadyPool(pools []PoolSnapshot) bool {
	for _, pool := range pools {
		if pool.Ready {
			return true
		}
	}
	return false
}

func capacityDecreased(previous, current map[string]int) bool {
	for poolID, capacity := range previous {
		if current[poolID] < capacity {
			return true
		}
	}
	return false
}

func capacityRestoredFromZero(previous, current map[string]int) bool {
	for poolID, capacity := range current {
		if capacity > 0 && previous[poolID] == 0 {
			return true
		}
	}
	return false
}

func advertisedCapacityExceedsMemoryFunding(advertised map[string]int, resources model.ResourceSnapshot, workers []model.Worker, cfg config.Config, engineMemoryTotal uint64) bool {
	total := 0
	for _, capacity := range advertised {
		total += capacity
	}
	if total == 0 {
		return false
	}
	return memoryFundingSlots(resources, workers, cfg, engineMemoryTotal) < total
}

func memoryAffordableAdvertisedCapacity(advertised map[string]int, resources model.ResourceSnapshot, workers []model.Worker, cfg config.Config, engineMemoryTotal uint64) map[string]int {
	slots := memoryFundingSlots(resources, workers, cfg, engineMemoryTotal)
	result := make(map[string]int, len(advertised))
	remaining := slots
	for poolID, capacity := range advertised {
		if remaining <= 0 {
			result[poolID] = 0
			continue
		}
		if capacity > remaining {
			result[poolID] = remaining
			remaining = 0
			continue
		}
		result[poolID] = capacity
		remaining -= capacity
	}
	return result
}

func memoryFundingSlots(resources model.ResourceSnapshot, workers []model.Worker, cfg config.Config, engineMemoryTotal uint64) int {
	gate := evaluateMemoryBasis(PlanInput{
		Config: cfg, Workers: workers, Resources: resources, EngineMemoryTotalBytes: engineMemoryTotal,
	})
	active := 0
	for _, worker := range workers {
		if worker.Active() {
			active++
		}
	}
	return gate.advertisementLimit(cfg.Resources.Worker.Memory, active)
}

func (gate memoryBasis) advertisementLimit(workerMemory config.ByteSize, active int) int {
	hostHeadroom := affordableWorkerCount(gate.remaining, workerMemory)
	if gate.budget == 0 {
		return hostHeadroom
	}
	if gate.floorBlocked {
		return active
	}
	return active + hostHeadroom
}

func sameWorkerInventory(left, right []model.Worker) bool {
	if len(left) != len(right) {
		return false
	}
	workers := make(map[string]model.Worker, len(left))
	for _, worker := range left {
		if worker.ID == "" {
			return false
		}
		if _, duplicate := workers[worker.ID]; duplicate {
			return false
		}
		workers[worker.ID] = worker
	}
	for _, worker := range right {
		prior, found := workers[worker.ID]
		if !found || prior != worker {
			return false
		}
		delete(workers, worker.ID)
	}
	return len(workers) == 0
}
