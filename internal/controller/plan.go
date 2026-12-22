// Package controller contains the platform-neutral reconciliation policy.
package controller

import (
	"fmt"
	"math"
	"sort"
	"time"

	"github.com/melodic-software/ci-runner/internal/config"
	"github.com/melodic-software/ci-runner/internal/model"
	"github.com/melodic-software/ci-runner/internal/scaleset"
)

type PoolSnapshot struct {
	TargetID               string
	Identity               scaleset.Identity
	TotalAssignedJobs      int
	AssignmentsUnconfirmed bool
	DrainServiceCapacity   int
	AwaitingCapacity       bool
	Ready                  bool
}

type PlanInput struct {
	Config   config.Config
	Desired  model.DesiredState
	Previous model.ObservedState
	// CapacityHysteresis overrides the last acknowledged capacity only for
	// memory Schmitt-trigger state. During a long poll, this is the capacity
	// currently in flight; it must hold inside the dead band without being
	// misrepresented as acknowledged in the durable observation.
	CapacityHysteresis map[string]int
	Pools              []PoolSnapshot
	Workers            []model.Worker
	Resources          model.ResourceSnapshot
	Power              model.PowerSnapshot
	// PowerUnreadable means Power holds no reading, so the previous power gate
	// is kept. The caller also sets NewWorkBlocked.
	PowerUnreadable bool
	Desktop         model.DesktopStatus
	// EngineMemoryTotalBytes is the probed total memory of the VM backing the
	// Docker engine (WSL2 on Windows), or zero when unknown. It only
	// cross-checks a configured WorkerMemoryBudget: a budget larger than the
	// VM promises memory the workers' kernel does not have, so the effective
	// budget clamps to the probe.
	EngineMemoryTotalBytes uint64
	// InputIdle is the age of the last keyboard or mouse input on the
	// controller's session, or nil when the host cannot report it.
	InputIdle *time.Duration
	// NewWorkBlocked admits no new work because an input this plan depends on
	// could not be read. Jobs already assigned are still served.
	NewWorkBlocked bool
	// RetirementBlocked means idle and unregistered workers cannot be removed in
	// this step. Surplus idle ones stay in service instead of holding their pool
	// at zero, and unregistered ones keep their host slot and memory.
	RetirementBlocked bool
	Now               time.Time
}

func (input PlanInput) occupiesHost(worker model.Worker) bool {
	return worker.Active() || (input.RetirementBlocked && worker.State == model.WorkerUnregistered)
}

type StartDecision struct {
	PoolID string
	Count  int
}

type Plan struct {
	Phase model.Phase
	// QuiesceReason is empty unless this plan holds capacity at zero to drain.
	// It is both the record surfaced to operators and the condition phase
	// selection reads, so the reported reason can never disagree with the
	// decision that produced it.
	QuiesceReason      model.QuiesceReason
	AdvertisedCapacity map[string]int
	DesiredWorkers     map[string]int
	Start              []StartDecision
	Remove             []model.Worker
	StartDesktop       bool
	StopDesktop        bool
	ShutdownWSL        bool
	ResourceGate       model.ResourceGateState
	PowerGate          model.PowerGateState
	Problems           []model.Problem
	deferredShrink     map[string]int
	// MemoryHeadroom is the memory left unspent by this plan under whichever
	// basis was active (static worker-memory budget, or legacy host physical
	// headroom). MemoryAffordable is the additional worker count that
	// remainder funds per pool at its effective worker profile. MemoryClamped
	// marks pools whose starts or advertised capacity the memory term (or the
	// host-floor backstop) bound below what host and pool limits allowed --
	// the previously silent clamp condition.
	MemoryHeadroom   uint64
	MemoryAffordable map[string]int
	MemoryClamped    map[string]bool
	// GamingDeferredAssignments marks pools holding an assigned job no existing worker covers,
	// which gaming mode leaves queued on GitHub because it starts no worker. It is logged, not a
	// problem: a correctly gamed host is healthy.
	GamingDeferredAssignments map[string]bool
	Presence                  model.Presence
}

// EffectiveMaximumConcurrentWorkers resolves the host-wide worker cap
// BuildPlan enforces for a reconcile: the desired state's
// TemporaryCapacityOverride when an operator has set one, otherwise the
// static configured Resources.MaximumConcurrentWorkers. Exported so callers
// outside this package (internal/app's reconcile-step watchdog) can size a
// budget against the same effective limit BuildPlan actually applies to
// worker starts, instead of just the static cap -- a legitimate temporary
// scale-up (override greater than the static cap) must not trip the watchdog
// on a policy-compliant burst reconcile it correctly authorized.
func EffectiveMaximumConcurrentWorkers(resources config.Resources, desired model.DesiredState) int {
	if desired.TemporaryCapacityOverride != nil {
		return *desired.TemporaryCapacityOverride
	}
	return resources.MaximumConcurrentWorkers
}

func hostWorkerLimit(input PlanInput) int {
	if interactiveCapActive(input) {
		return input.Config.Resources.InteractiveMaximumConcurrentWorkers
	}
	return EffectiveMaximumConcurrentWorkers(input.Config.Resources, input.Desired)
}

func interactiveCapActive(input PlanInput) bool {
	resources := input.Config.Resources
	return resources.InteractiveMaximumConcurrentWorkers > 0 && input.Desired.TemporaryCapacityOverride == nil &&
		input.InputIdle != nil && *input.InputIdle < resources.InteractiveIdleThreshold.Duration
}

func (p *Plan) quiesce(reason model.QuiesceReason) {
	if p.QuiesceReason == "" {
		p.QuiesceReason = reason
	}
}

// BuildPlan is pure: it computes a complete desired transition without
// invoking an adapter. Lower target priority values are allocated first.
func BuildPlan(input PlanInput) Plan {
	plan := Plan{
		Phase:              model.PhaseStarting,
		AdvertisedCapacity: make(map[string]int, len(input.Config.GitHub.Targets)),
		DesiredWorkers:     make(map[string]int, len(input.Config.GitHub.Targets)),
		MemoryAffordable:   make(map[string]int, len(input.Config.GitHub.Targets)),
		MemoryClamped:      make(map[string]bool, len(input.Config.GitHub.Targets)),
	}
	for _, target := range input.Config.GitHub.Targets {
		plan.AdvertisedCapacity[target.ID] = 0
		plan.DesiredWorkers[target.ID] = 0
		plan.MemoryAffordable[target.ID] = 0
		plan.MemoryClamped[target.ID] = false
	}
	if input.Now.IsZero() {
		input.Now = time.Now().UTC()
	}
	plan.Presence.InteractiveCapActive = interactiveCapActive(input)
	if input.InputIdle != nil {
		seconds := input.InputIdle.Seconds()
		plan.Presence.InputIdleSeconds = &seconds
	}

	var resourceHealthy bool
	var resourceProblem string
	plan.ResourceGate, resourceHealthy, resourceProblem = evaluateResourceGate(
		input.Previous.ResourceGate,
		input.Resources,
		input.Config.Resources,
		input.Now,
	)
	if resourceProblem != "" {
		plan.Problems = append(plan.Problems, problem(input.Now, "invalid-resource-observation", resourceProblem, "", true))
	}
	var powerAllowed bool
	plan.PowerGate, powerAllowed = evaluatePowerGate(
		input.Previous.PowerGate,
		input.Power,
		input.Config.Power,
		input.Now,
	)
	if input.PowerUnreadable {
		plan.PowerGate = input.Previous.PowerGate
	}

	workersByPool := make(map[string][]model.Worker, len(input.Config.GitHub.Targets))
	targetIDs := make(map[string]struct{}, len(input.Config.GitHub.Targets))
	busyWorkers := 0
	occupiedSlots := 0
	unserviceableSlots := 0
	for _, target := range input.Config.GitHub.Targets {
		targetIDs[target.ID] = struct{}{}
	}
	for _, worker := range input.Workers {
		workersByPool[worker.PoolID] = append(workersByPool[worker.PoolID], worker)
		if worker.State == model.WorkerBusy {
			busyWorkers++
		}
		if input.occupiesHost(worker) {
			occupiedSlots++
			if !worker.Active() {
				unserviceableSlots++
			}
		}
		if _, known := targetIDs[worker.PoolID]; !known {
			switch worker.State {
			case model.WorkerExited, model.WorkerUnregistered:
				plan.Remove = append(plan.Remove, worker)
			case model.WorkerBusy:
				plan.Problems = append(plan.Problems, problem(input.Now, "orphaned-busy-worker", "busy worker belongs to an unknown pool and will be preserved", worker.PoolID, false))
			default:
				plan.Problems = append(plan.Problems, problem(input.Now, "orphaned-worker-retirement-deferred", "active worker belongs to an unknown pool and cannot be quiesced safely; it will be preserved", worker.PoolID, false))
			}
		}
	}
	if !input.Desired.Mode.Valid() {
		plan.Phase = model.PhaseDegraded
		plan.Problems = append(plan.Problems, problem(input.Now, "invalid-desired-mode", fmt.Sprintf("unsupported desired mode %q", input.Desired.Mode), "", false))
		applyOutstandingAssignments(&plan, input, workersByPool, targetIDs, occupiedSlots)
		return plan
	}

	switch input.Desired.Mode {
	case model.ModeDisabled:
		outstanding := applyOutstandingAssignments(&plan, input, workersByPool, targetIDs, occupiedSlots)
		if hasActiveWorkers(input.Workers) || outstanding || len(plan.Start) > 0 {
			plan.Phase = model.PhaseDraining
			plan.quiesce(model.QuiesceReasonOperatorDisabled)
		} else {
			plan.Phase = model.PhaseDisabled
		}
		return plan

	case model.ModeGaming:
		outstanding := applyOutstandingAssignments(&plan, input, workersByPool, targetIDs, occupiedSlots)
		if busyWorkers > 0 || (outstanding && hasRetainedWorker(input.Workers, plan.Remove)) {
			plan.Phase = model.PhaseDraining
			plan.quiesce(model.QuiesceReasonGamingActiveWork)
			return plan
		}
		plan.StopDesktop = input.Desktop.DesktopRunning || input.Desktop.EngineReachable
		plan.ShutdownWSL = input.Desktop.RunningWSLCount > 0
		if plan.StopDesktop || plan.ShutdownWSL || hasActiveWorkers(input.Workers) {
			plan.Phase = model.PhaseDraining
			plan.quiesce(model.QuiesceReasonGamingHostTeardown)
		} else {
			plan.Phase = model.PhaseGaming
		}
		return plan
	}

	if !powerAllowed {
		applyOutstandingAssignments(&plan, input, workersByPool, targetIDs, occupiedSlots)
		plan.Phase = model.PhasePowerSuspended
		if input.PowerUnreadable {
			plan.Phase = model.PhaseDegraded
		}
		return plan
	}
	if !input.Desktop.DesktopRunning || !input.Desktop.EngineReachable {
		plan.StartDesktop = true
		plan.Phase = model.PhaseStarting
		return plan
	}
	if input.NewWorkBlocked {
		applyOutstandingAssignments(&plan, input, workersByPool, targetIDs, occupiedSlots)
		plan.Phase = model.PhaseDegraded
		return plan
	}
	if !resourceHealthy {
		applyOutstandingAssignments(&plan, input, workersByPool, targetIDs, occupiedSlots)
		plan.Phase = model.PhaseResourceConstrained
		return plan
	}

	poolByID := make(map[string]PoolSnapshot, len(input.Pools))
	for _, pool := range input.Pools {
		poolByID[pool.TargetID] = pool
	}
	previousCapacityByPool := make(map[string]int, len(input.Previous.Pools))
	for _, pool := range input.Previous.Pools {
		previousCapacityByPool[pool.ID] = pool.MaxCapacity
	}
	for poolID, capacity := range input.CapacityHysteresis {
		previousCapacityByPool[poolID] = capacity
	}
	targets := sortedTargetsByPriority(input.Config.GitHub.Targets)

	hostLimit := hostWorkerLimit(input)
	if hostLimit < 0 {
		plan.Phase = model.PhaseDegraded
		plan.Problems = append(plan.Problems, problem(input.Now, "invalid-capacity-override", "temporary capacity override must not be negative", "", false))
		appendSafeRemovals(&plan, workersByPool, targetIDs, nil)
		return plan
	}

	remaining := max(hostLimit-busyWorkers-unserviceableSlots, 0)
	gate := evaluateMemoryBasis(input)
	if gate.budgetClamped {
		plan.Problems = append(plan.Problems, problem(input.Now, "worker-memory-budget-exceeds-engine-memory", "configured workerMemoryBudget exceeds the probed engine VM memory; the effective budget is clamped to the probe", "", false))
	}
	memoryRemaining := gate.remaining
	if busyWorkers > hostLimit {
		plan.Problems = append(plan.Problems, problem(input.Now, "capacity-below-busy-count", "configured host capacity is below the current busy-worker count; active work is preserved and no new work is admitted", "", false))
	}
	busyByPool := make(map[string]int, len(targets))
	nonbusyByPool := make(map[string]int, len(targets))
	countedNonbusy := make(map[string]int, len(targets))
	for _, target := range targets {
		for _, worker := range workersByPool[target.ID] {
			switch worker.State {
			case model.WorkerBusy:
				plan.DesiredWorkers[target.ID]++
				busyByPool[target.ID]++
			case model.WorkerStarting, model.WorkerIdle:
				nonbusyByPool[target.ID]++
			}
		}
	}

	ready := make(map[string]bool, len(targets))
	assignmentReservations := make(map[string]int, len(targets))
	assignmentOverCap := make(map[string]bool, len(targets))
	for _, target := range targets {
		pool, exists := poolByID[target.ID]
		if !exists || !pool.Ready {
			plan.Problems = append(plan.Problems, problem(input.Now, "pool-unavailable", "scale-set listener is unavailable; capacity is held at zero", target.ID, true))
			continue
		}
		assigned := pool.TotalAssignedJobs
		if assigned < 0 {
			assigned = 0
			plan.Problems = append(plan.Problems, problem(input.Now, "invalid-assigned-job-count", "GitHub reported a negative TotalAssignedJobs value", target.ID, true))
		}
		ready[target.ID] = true
		assignmentReservations[target.ID] = min(assigned, target.MaxCapacity)
		if assigned > target.MaxCapacity {
			assignmentOverCap[target.ID] = true
			plan.Problems = append(plan.Problems, problem(input.Now, "assigned-job-count-exceeds-pool-cap", "GitHub reported more assigned jobs than the configured pool maximum; excess assignments are not reserved and listener capacity is held at zero", target.ID, true))
		}
	}

	projectedWorkers := occupiedSlots
	startNow := make(map[string]int, len(targets))
	allocate := func(target config.Target, requested int) {
		current := plan.DesiredWorkers[target.ID]
		if requested <= current {
			return
		}
		need := requested - current
		availableExisting := nonbusyByPool[target.ID] - countedNonbusy[target.ID]
		existing := min(need, availableExisting, remaining)
		plan.DesiredWorkers[target.ID] += existing
		countedNonbusy[target.ID] += existing
		remaining -= existing

		prospective := min(need-existing, remaining)
		workerMemory := target.EffectiveWorker(input.Config.Resources.Worker).Memory
		affordable := affordableWorkerCount(memoryRemaining, workerMemory)
		if gate.floorBlocked {
			affordable = 0
		}
		starts := min(prospective, affordable)
		if starts < prospective {
			plan.MemoryClamped[target.ID] = true
		}
		plan.DesiredWorkers[target.ID] += starts
		startNow[target.ID] += min(starts, max(hostLimit-projectedWorkers, 0))
		projectedWorkers += starts
		remaining -= starts
		memoryRemaining -= uint64(starts) * uint64(workerMemory)
	}

	waitingForWorkers := false
	reclaimSlots := 0
	for _, target := range targets {
		if !ready[target.ID] {
			continue
		}
		assigned := max(assignmentReservations[target.ID], busyByPool[target.ID])
		allocate(target, assigned)
		serviceable := busyByPool[target.ID] + nonbusyByPool[target.ID] + startNow[target.ID]
		if plan.DesiredWorkers[target.ID] < assigned || serviceable < assigned {
			memory := target.EffectiveWorker(input.Config.Resources.Worker).Memory
			if gate.budget == 0 || uint64(memory) <= gate.budget {
				waitingForWorkers = true
				if gate.budget > 0 && !gate.floorBlocked {
					reclaimSlots += max(assigned-plan.DesiredWorkers[target.ID], 0)
				}
			}
			plan.Problems = append(plan.Problems, problem(input.Now, "assigned-job-capacity-unavailable", "GitHub has assigned work that exceeds currently serviceable host capacity", target.ID, true))
		}
	}

	if reclaimSlots > 0 {
		reserved := hostLimit - remaining
		remaining = max(min(occupiedSlots, hostLimit)-reserved-reclaimSlots, 0)
	}
	var reservedHeadroom uint64
	for _, target := range targets {
		active := busyByPool[target.ID] + nonbusyByPool[target.ID]
		memory := target.EffectiveWorker(input.Config.Resources.Worker).Memory
		if !ready[target.ID] {
			if reservedHeadroom == 0 && min(poolByID[target.ID].TotalAssignedJobs, target.MaxCapacity) > active &&
				uint64(memory) <= memoryRemaining {
				reservedHeadroom = uint64(memory)
			}
			continue
		}
		assigned := assignmentReservations[target.ID]
		requested := min(target.MaxCapacity, assigned+target.WarmIdle)
		requested = max(requested, assigned, busyByPool[target.ID])
		if reservedHeadroom == 0 && requested == 0 && active == 0 && target.MaxCapacity > 0 {
			cost := uint64(memory)
			if previousCapacityByPool[target.ID] <= 0 {
				cost = saturatingAddUint64(cost, capacityGrowthMargin(memory, input.Config.Resources.MemoryCapacityIncreaseMarginPct))
			}
			if cost <= memoryRemaining {
				reservedHeadroom = cost
			}
		}
		if reservedHeadroom > 0 && reservedHeadroom <= memoryRemaining && projectedWorkers < hostLimit {
			spare := min(hostLimit-projectedWorkers-1, affordableWorkerCount(memoryRemaining-reservedHeadroom, memory))
			covered := max(active, plan.DesiredWorkers[target.ID])
			if covered+spare > 0 {
				requested = min(requested, covered+spare)
			}
		}
		allocate(target, requested)
	}

	capacityDebt := busyWorkers > hostLimit
	serviceableSlots := max(hostLimit-unserviceableSlots, 0)
	advertisedBudget := serviceableSlots
	blockedStarts := projectedWorkers > max(occupiedSlots, hostLimit)
	fundedLimit := min(serviceableSlots, gate.advertisementLimit(input.Config.Resources.Worker.Memory, occupiedSlots-unserviceableSlots))
	canDeferShrink := !waitingForWorkers && projectedWorkers <= fundedLimit && !gate.floorBlocked && !gate.overBudget
	keepSurplus := input.RetirementBlocked && !capacityDebt && fundedLimit > 0 && !gate.floorBlocked && !gate.overBudget
	advertisable := make(map[string]bool, len(targets))
	deferShrink := func(poolID string, desired, surplus int) {
		if plan.deferredShrink == nil {
			plan.deferredShrink = make(map[string]int)
		}
		plan.deferredShrink[poolID] = surplus
		plan.AdvertisedCapacity[poolID] = desired
		advertisable[poolID] = true
	}
	type burstCandidate struct {
		poolID      string
		maxCapacity int
		removable   []model.Worker
	}
	burstCandidates := make([]burstCandidate, 0, len(targets))
	for _, target := range targets {
		desired := plan.DesiredWorkers[target.ID]
		active := 0
		removable := make([]model.Worker, 0)
		for _, worker := range workersByPool[target.ID] {
			switch worker.State {
			case model.WorkerBusy:
				active++
			case model.WorkerStarting, model.WorkerIdle:
				active++
				removable = append(removable, worker)
			case model.WorkerExited, model.WorkerUnregistered:
				plan.Remove = append(plan.Remove, worker)
			}
		}
		count := startNow[target.ID]
		if pool := poolByID[target.ID]; pool.AwaitingCapacity {
			count = min(count, pool.DrainServiceCapacity-active)
		}
		if count > 0 {
			plan.Start = append(plan.Start, StartDecision{PoolID: target.ID, Count: count})
		}
		if blocked := desired - active - startNow[target.ID]; blocked > 0 {
			advertisedBudget -= blocked
			desired -= blocked
		}
		if active > desired {
			excess := active - desired
			pool := poolByID[target.ID]
			hasWork := (pool.TotalAssignedJobs > 0 && !pool.AssignmentsUnconfirmed) || busyByPool[target.ID] > 0
			if excess > 1 && canDeferShrink && hasWork && pool.Ready && pool.TotalAssignedJobs >= 0 &&
				!assignmentOverCap[target.ID] && active <= target.MaxCapacity {
				deferShrink(target.ID, desired, excess)
				continue
			}
			canKeepBurst := !waitingForWorkers && ((desired == 0 && !keepSurplus) || !blockedStarts)
			if excess == 1 && canKeepBurst && hostLimit > 0 && target.MaxCapacity > 0 && !capacityDebt && ready[target.ID] && !assignmentOverCap[target.ID] {
				plan.AdvertisedCapacity[target.ID] = desired
				advertisable[target.ID] = true
				burstCandidates = append(burstCandidates, burstCandidate{
					poolID: target.ID, maxCapacity: target.MaxCapacity, removable: removable,
				})
			} else if keepSurplus && ready[target.ID] && !assignmentOverCap[target.ID] && desired <= target.MaxCapacity {
				deferShrink(target.ID, desired, min(excess, target.MaxCapacity-desired))
			} else {
				plan.quiesce(model.QuiesceReasonExcessWorkers)
				for _, worker := range removable {
					if excess == 0 {
						break
					}
					plan.Remove = append(plan.Remove, worker)
					excess--
				}
			}
		} else if !capacityDebt && ready[target.ID] && !assignmentOverCap[target.ID] {
			plan.AdvertisedCapacity[target.ID] = desired
			advertisable[target.ID] = true
		}
	}

	if len(plan.deferredShrink) > 0 {
		advertisedBudget = fundedLimit
	}
	for _, capacity := range plan.AdvertisedCapacity {
		advertisedBudget -= capacity
	}
	advertisedBudget = max(advertisedBudget, 0)
	sort.SliceStable(burstCandidates, func(i, j int) bool {
		leftZero := plan.AdvertisedCapacity[burstCandidates[i].poolID] == 0
		rightZero := plan.AdvertisedCapacity[burstCandidates[j].poolID] == 0
		return leftZero && !rightZero
	})
	for _, candidate := range burstCandidates {
		capacity := plan.AdvertisedCapacity[candidate.poolID]
		if capacity < candidate.maxCapacity && advertisedBudget > 0 {
			plan.AdvertisedCapacity[candidate.poolID]++
			advertisedBudget--
			capacity++
		}
		if capacity != 0 {
			continue
		}
		plan.quiesce(model.QuiesceReasonAdvertisementBudgetExhausted)
		advertisable[candidate.poolID] = false
		if len(candidate.removable) > 0 {
			plan.Remove = append(plan.Remove, candidate.removable[0])
		}
	}

	if !capacityDebt {
		serviceSlots := max(hostLimit-projectedWorkers, 0)
		for _, target := range targets {
			if !advertisable[target.ID] || serviceSlots == 0 {
				continue
			}
			currentCapacity := plan.AdvertisedCapacity[target.ID] + plan.deferredShrink[target.ID]
			additionalLimit := min(target.MaxCapacity-currentCapacity, serviceSlots)
			additionalLimit = min(additionalLimit, advertisedBudget)
			workerMemory := target.EffectiveWorker(input.Config.Resources.Worker).Memory
			rawAffordable := affordableWorkerCount(memoryRemaining, workerMemory)
			held := min(additionalLimit, max(previousCapacityByPool[target.ID]-currentCapacity, 0))
			held = min(held, rawAffordable)
			memoryAfterHeld := memoryRemaining - uint64(held)*uint64(workerMemory)
			growth := min(
				additionalLimit-held,
				affordableWorkerCountWithMargin(
					memoryAfterHeld,
					workerMemory,
					input.Config.Resources.MemoryCapacityIncreaseMarginPct,
				),
			)
			if gate.floorBlocked {
				growth = 0
			}
			additional := held + growth
			if additional < additionalLimit {
				plan.MemoryClamped[target.ID] = true
			}
			if additional <= 0 {
				continue
			}
			plan.AdvertisedCapacity[target.ID] += additional
			serviceSlots -= additional
			advertisedBudget -= additional
			memoryRemaining -= uint64(additional) * uint64(workerMemory)
		}
	}
	plan.MemoryHeadroom = memoryRemaining
	for _, target := range targets {
		retained := min(plan.deferredShrink[target.ID], advertisedBudget)
		plan.AdvertisedCapacity[target.ID] += retained
		advertisedBudget -= retained
		plan.MemoryAffordable[target.ID] = affordableWorkerCount(memoryRemaining, target.EffectiveWorker(input.Config.Resources.Worker).Memory)
	}
	if len(plan.Problems) > 0 {
		plan.Phase = model.PhaseDegraded
	} else if plan.QuiesceReason != "" {
		plan.Phase = model.PhaseDraining
	} else {
		plan.Phase = model.PhaseReady
	}
	return plan
}

func applyOutstandingAssignments(plan *Plan, input PlanInput, workersByPool map[string][]model.Worker, known map[string]struct{}, occupiedSlots int) bool {
	poolByID := make(map[string]PoolSnapshot, len(input.Pools))
	reservations := make(map[string]int, len(input.Pools))
	outstanding := false
	for _, pool := range input.Pools {
		poolByID[pool.TargetID] = pool
		if _, ok := known[pool.TargetID]; !ok || !pool.Ready || pool.TotalAssignedJobs <= 0 {
			continue
		}
		busy := 0
		for _, worker := range workersByPool[pool.TargetID] {
			if worker.State == model.WorkerBusy {
				busy++
			}
		}
		if uncovered := pool.TotalAssignedJobs - busy; uncovered > 0 {
			reservations[pool.TargetID] = uncovered
			outstanding = true
		}
	}
	appendSafeRemovals(plan, workersByPool, known, reservations)

	remaining := max(hostWorkerLimit(input)-occupiedSlots, 0)
	gate := evaluateMemoryBasis(input)
	memoryRemaining := gate.remaining
	memoryObservationValid := gate.budget > 0 ||
		(input.Resources.TotalMemoryBytes > 0 &&
			input.Resources.AvailableMemoryBytes <= input.Resources.TotalMemoryBytes)
	targets := sortedTargetsByPriority(input.Config.GitHub.Targets)
	for _, target := range targets {
		pool := poolByID[target.ID]
		uncovered := reservations[target.ID]
		busy, nonbusy := 0, 0
		for _, worker := range workersByPool[target.ID] {
			switch worker.State {
			case model.WorkerBusy:
				busy++
			case model.WorkerStarting, model.WorkerIdle:
				nonbusy++
			}
		}
		serviceLimit := min(pool.DrainServiceCapacity, target.MaxCapacity)
		serviceable := min(uncovered, max(0, serviceLimit-busy))
		workerMemory := target.EffectiveWorker(input.Config.Resources.Worker).Memory
		start := min(max(0, serviceable-nonbusy), remaining)
		if input.Desired.Mode == model.ModeGaming {
			start = 0
		}
		if memoryObservationValid {
			start = min(start, affordableWorkerCount(memoryRemaining, workerMemory))
		}
		if gate.floorBlocked {
			start = 0
		}
		if start > 0 {
			plan.Start = append(plan.Start, StartDecision{PoolID: target.ID, Count: start})
			remaining -= start
			if memoryObservationValid {
				memoryRemaining -= uint64(start) * uint64(workerMemory)
			}
			if !pool.AssignmentsUnconfirmed && (!input.Desktop.DesktopRunning || !input.Desktop.EngineReachable) {
				plan.StartDesktop = true
			}
		}
		plan.DesiredWorkers[target.ID] = busy + min(uncovered, nonbusy+start)
		if uncovered > nonbusy+start && input.Desired.Mode == model.ModeGaming {
			if plan.GamingDeferredAssignments == nil {
				plan.GamingDeferredAssignments = make(map[string]bool)
			}
			plan.GamingDeferredAssignments[target.ID] = true
		} else if uncovered > nonbusy+start {
			plan.Problems = append(plan.Problems, problem(input.Now, "assigned-job-capacity-unavailable", "GitHub has assigned work that exceeds the last acknowledged service capacity; capacity remains zero and existing workers are preserved", target.ID, true))
		}
	}
	return outstanding
}

func appendSafeRemovals(plan *Plan, workersByPool map[string][]model.Worker, known map[string]struct{}, desired map[string]int) {
	for poolID, workers := range workersByPool {
		if _, ok := known[poolID]; !ok {
			continue
		}
		keep := 0
		if desired != nil {
			keep = desired[poolID]
		}
		activeNonBusy := 0
		for _, worker := range workers {
			if worker.State == model.WorkerStarting || worker.State == model.WorkerIdle {
				activeNonBusy++
			}
		}
		removeCount := activeNonBusy - keep
		for _, worker := range workers {
			if worker.State == model.WorkerExited || worker.State == model.WorkerUnregistered {
				plan.Remove = append(plan.Remove, worker)
				continue
			}
			if removeCount > 0 && (worker.State == model.WorkerStarting || worker.State == model.WorkerIdle) {
				plan.Remove = append(plan.Remove, worker)
				removeCount--
			}
		}
	}
}

func sortedTargetsByPriority(targets []config.Target) []config.Target {
	sorted := append([]config.Target(nil), targets...)
	sort.SliceStable(sorted, func(i, j int) bool {
		if sorted[i].Priority == sorted[j].Priority {
			return sorted[i].ID < sorted[j].ID
		}
		return sorted[i].Priority < sorted[j].Priority
	})
	return sorted
}

func hasRetainedWorker(workers, removals []model.Worker) bool {
	removed := make(map[string]struct{}, len(removals))
	for _, worker := range removals {
		removed[worker.ID] = struct{}{}
	}
	for _, worker := range workers {
		if _, ok := removed[worker.ID]; !ok && worker.Active() {
			return true
		}
	}
	return false
}

func hasActiveWorkers(workers []model.Worker) bool {
	for _, worker := range workers {
		if worker.Active() {
			return true
		}
	}
	return false
}

func evaluateResourceGate(previous model.ResourceGateState, snapshot model.ResourceSnapshot, policy config.Resources, now time.Time) (model.ResourceGateState, bool, string) {
	state := previous
	if snapshot.TotalMemoryBytes == 0 || snapshot.AvailableMemoryBytes > snapshot.TotalMemoryBytes || math.IsNaN(snapshot.CPUUtilizationPercent) || math.IsInf(snapshot.CPUUtilizationPercent, 0) || snapshot.CPUUtilizationPercent < 0 || snapshot.CPUUtilizationPercent > 100 {
		if state.Blocked && state.Reason == model.ResourceGateReasonCPU {
			state.CPUClosurePending = true
		}
		state.Blocked = true
		state.Reason = model.ResourceGateReasonInvalidObservation
		state.HighCPUSince = nil
		state.HealthySince = nil
		return state, false, "resource monitor returned an out-of-range CPU or physical-memory observation"
	}
	if state.Blocked && state.Reason == model.ResourceGateReasonInvalidObservation {
		if state.CPUClosurePending {
			state = model.ResourceGateState{Blocked: true, Reason: model.ResourceGateReasonCPU}
		} else {
			state = model.ResourceGateState{}
		}
	}
	if state.Blocked && state.Reason == "" {
		state.HighCPUSince = nil
		state.HealthySince = nil
		if snapshot.CPUUtilizationPercent <= policy.CPUResumePercent {
			return model.ResourceGateState{}, true, ""
		}
		state.Reason = model.ResourceGateReasonCPU
		return state, false, ""
	}
	if !state.Blocked {
		state.Reason = ""
		state.HealthySince = nil
		if snapshot.CPUUtilizationPercent >= policy.CPUBlockPercent {
			if state.HighCPUSince == nil || now.Before(*state.HighCPUSince) {
				value := now
				state.HighCPUSince = &value
			}
			if now.Sub(*state.HighCPUSince) >= policy.CPUObservationWindow.Duration {
				state.Blocked = true
				state.Reason = model.ResourceGateReasonCPU
				state.HealthySince = nil
				return state, false, ""
			}
		} else {
			state.HighCPUSince = nil
		}
		return state, true, ""
	}

	state.HighCPUSince = nil
	if snapshot.CPUUtilizationPercent <= policy.CPUResumePercent {
		if state.HealthySince == nil || now.Before(*state.HealthySince) {
			value := now
			state.HealthySince = &value
		}
		if now.Sub(*state.HealthySince) >= policy.CPUHysteresisWindow.Duration {
			return model.ResourceGateState{}, true, ""
		}
	} else {
		state.HealthySince = nil
	}
	return state, false, ""
}

type memoryBasis struct {
	budget        uint64
	budgetClamped bool
	overBudget    bool
	floorBlocked  bool
	remaining     uint64
}

func evaluateMemoryBasis(input PlanInput) memoryBasis {
	budget := uint64(input.Config.Resources.WorkerMemoryBudget)
	if budget == 0 {
		return memoryBasis{remaining: availableMemoryHeadroom(input.Resources, input.Config.Resources)}
	}
	var basis memoryBasis
	if input.EngineMemoryTotalBytes > 0 && budget > input.EngineMemoryTotalBytes {
		budget = input.EngineMemoryTotalBytes
		basis.budgetClamped = true
	}
	reservations := workerReservations(input)
	basis.budget = budget
	basis.overBudget = reservations > budget
	if reservations < budget {
		basis.remaining = budget - reservations
	}
	basis.floorBlocked = hostMemoryAtFloor(input.Resources, input.Config.Resources)
	return basis
}

func workerReservations(input PlanInput) uint64 {
	cfg := input.Config
	memoryByPool := make(map[string]config.ByteSize, len(cfg.GitHub.Targets))
	for _, target := range cfg.GitHub.Targets {
		memoryByPool[target.ID] = target.EffectiveWorker(cfg.Resources.Worker).Memory
	}
	var total uint64
	for _, worker := range input.Workers {
		if !input.occupiesHost(worker) {
			continue
		}
		if worker.MemoryLimitBytes > 0 {
			total = saturatingAddUint64(total, uint64(worker.MemoryLimitBytes))
			continue
		}
		memory, known := memoryByPool[worker.PoolID]
		if !known {
			memory = cfg.Resources.Worker.Memory
		}
		total = saturatingAddUint64(total, uint64(memory))
	}
	return total
}

func hostMemoryAtFloor(snapshot model.ResourceSnapshot, policy config.Resources) bool {
	if snapshot.TotalMemoryBytes == 0 || snapshot.AvailableMemoryBytes > snapshot.TotalMemoryBytes {
		return false
	}
	reserved := uint64(math.Ceil(float64(snapshot.TotalMemoryBytes) * policy.MinimumAvailableMemoryPct / 100))
	return snapshot.AvailableMemoryBytes <= reserved
}

func availableMemoryHeadroom(snapshot model.ResourceSnapshot, policy config.Resources) uint64 {
	if snapshot.TotalMemoryBytes == 0 || snapshot.AvailableMemoryBytes > snapshot.TotalMemoryBytes {
		return 0
	}
	reserved := uint64(math.Ceil(float64(snapshot.TotalMemoryBytes) * policy.MinimumAvailableMemoryPct / 100))
	if snapshot.AvailableMemoryBytes <= reserved {
		return 0
	}
	return snapshot.AvailableMemoryBytes - reserved
}

func affordableWorkerCount(memoryAvailable uint64, workerMemory config.ByteSize) int {
	memoryBytes := uint64(workerMemory)
	if memoryBytes == 0 {
		return 0
	}
	slots := memoryAvailable / memoryBytes
	if slots > uint64(math.MaxInt) {
		return math.MaxInt
	}
	return int(slots)
}

func capacityGrowthMargin(memory config.ByteSize, percent float64) uint64 {
	return uint64(math.Ceil(float64(memory) * percent / 100))
}

func affordableWorkerCountWithMargin(memoryAvailable uint64, workerMemory config.ByteSize, marginPercent float64) int {
	memoryBytes := uint64(workerMemory)
	if memoryBytes == 0 {
		return 0
	}
	margin := capacityGrowthMargin(workerMemory, marginPercent)
	if memoryAvailable <= margin {
		return 0
	}
	return affordableWorkerCount(memoryAvailable-margin, workerMemory)
}

func evaluatePowerGate(previous model.PowerGateState, snapshot model.PowerSnapshot, policy config.Power, now time.Time) (model.PowerGateState, bool) {
	if policy.Policy == config.PowerAlways {
		return model.PowerGateState{}, true
	}
	state := previous
	if !snapshot.ACConnected {
		state.ACSince = nil
		return state, false
	}
	if state.ACSince == nil || now.Before(*state.ACSince) {
		value := now
		state.ACSince = &value
		return state, false
	}
	return state, now.Sub(*state.ACSince) >= policy.StableACWindow.Duration
}

func problem(now time.Time, code, message, poolID string, retryable bool) model.Problem {
	return model.Problem{Code: code, Message: message, PoolID: poolID, Retryable: retryable, At: now}
}
