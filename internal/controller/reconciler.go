package controller

import (
	"context"
	"errors"
	"fmt"
	"math"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/melodic-software/ci-runner/internal/buildinfo"
	"github.com/melodic-software/ci-runner/internal/config"
	"github.com/melodic-software/ci-runner/internal/jobindex"
	"github.com/melodic-software/ci-runner/internal/model"
	"github.com/melodic-software/ci-runner/internal/scaleset"
	statepkg "github.com/melodic-software/ci-runner/internal/state"
	"github.com/melodic-software/ci-runner/internal/telemetry"
)

var ErrUnsafeObservedState = errors.New("observed state could not be loaded; refusing to reconcile persistent scale-set identities")

const maxImmediateReruns = 3

var (
	errReconcileInputsChanged = errors.New("reconciliation safety inputs changed")
	errShutdownRequested      = errors.New("controller shutdown requested")
	errPeerPoolDemand         = errors.New("peer pool reported actionable demand")
)

type Dependencies struct {
	ScaleSets ScaleSetClient
	Workers   WorkerRuntime
	Desktop   DesktopManager
	Power     PowerMonitor
	Resources ResourceMonitor
	State     StateStore
	Jobs      ActiveJobLookup
	Logs      LogSink
	Telemetry telemetry.Recorder
	// EngineMemory cross-checks a configured worker memory budget against the
	// engine VM's real total memory. Optional: absent, the budget is trusted
	// as configured.
	EngineMemory EngineMemoryProbe
	// Presence feeds resources.interactiveMaximumConcurrentWorkers. Optional:
	// absent or failing, the host counts as unattended and keeps its full cap.
	Presence PresenceMonitor
	// ACL hardens goroutine dumps to the private runtime ACL that doctor
	// verifies on every diagnostics entry. Optional: absent, dumps keep the
	// directory's inherited ACL.
	ACL Hardener
}

type drainLimit struct {
	scaleSetID int64
	listenerID string
	maximum    int
	capacity   int
	assigned   int
	confirmed  bool
	unsettled  bool
	emptyZero  bool
}

type Reconciler struct {
	config  config.Config
	version string
	deps    Dependencies

	stepMu     sync.Mutex
	stateMu    sync.Mutex
	capacityMu sync.Mutex

	backoff           BackoffPolicy
	watchInterval     time.Duration
	currentStepCancel context.CancelCauseFunc
	drainCapacity     map[string]drainLimit
	sequence          uint64
	shuttingDown      bool
	pendingCapacity   map[string]int

	engineMemoryTotal           uint64
	inputIdle                   *time.Duration
	finalAdmissionAttempt       bool
	lastResourceGate            model.ResourceGateState
	lastPowerGate               model.PowerGateState
	observedStateSeen           bool
	savedGatesUnread            bool
	unregisteredAwaitingRemoval map[string]struct{}

	registrationCheckCursor uint64

	retirementCursor uint64

	staleHandshakeCycles int
	reregisterListeners  bool

	heartbeat     atomic.Int64
	lastTickNanos atomic.Int64
	capLogged     atomic.Int32
	gateLogged    atomic.Int32
}

const (
	jobIndexUnreadableMessage = "durable job lifecycle state could not be read; new work and automatic retirement are blocked"

	handshakeStaleCycleLimit = 3
	peerPollPreemptGrace     = 5 * time.Millisecond
)

type ReconcileResult struct {
	Observed           model.ObservedState
	Plan               Plan
	CheckpointAge      time.Duration
	CheckpointAgeValid bool
	// NewWorkBlocked reports that this step failed in a way that blocks all
	// new work: a failed resource, worker-inventory, desktop, power, or
	// job-index observation, or an unreadable desired state (which forces
	// every listener to zero) — as opposed to a per-target error that leaves
	// the remaining pools reconciling. The persistent-failure escalation in
	// the controller loop keys off this so a single misconfigured target can
	// never consume the scheduled task's bounded restart budget.
	NewWorkBlocked bool
}

func NewReconciler(cfg config.Config, version string, deps Dependencies) (*Reconciler, error) {
	if err := cfg.Validate(); err != nil {
		return nil, err
	}
	if deps.ScaleSets == nil || deps.Workers == nil || deps.Desktop == nil || deps.Power == nil || deps.Resources == nil || deps.State == nil || deps.Jobs == nil {
		return nil, errors.New("controller dependencies must not be nil")
	}
	if deps.Logs == nil {
		deps.Logs = DiscardLogSink{}
	}
	if deps.Telemetry == nil {
		deps.Telemetry = telemetry.Noop()
	}
	if deps.EngineMemory == nil {
		deps.EngineMemory = unknownEngineMemory{}
	}
	if version == "" {
		version = buildinfo.Version
	}
	watchInterval := cfg.Controller.ReconcileInterval.Duration
	if watchInterval <= 0 || watchInterval > time.Second {
		watchInterval = time.Second
	}
	return &Reconciler{
		config: cfg, version: version, deps: deps,
		backoff: BackoffPolicy{
			Initial: cfg.GitHub.Retry.Initial.Duration, Maximum: cfg.GitHub.Retry.Maximum.Duration,
			Multiplier: cfg.GitHub.Retry.Multiplier, JitterRatio: cfg.GitHub.Retry.JitterRatio,
			MaxAttempts: cfg.GitHub.Retry.MaxAttempts, Jitter: cryptoJitter,
		},
		watchInterval:               watchInterval,
		drainCapacity:               make(map[string]drainLimit),
		pendingCapacity:             make(map[string]int),
		unregisteredAwaitingRemoval: make(map[string]struct{}),
	}, nil
}

func (r *Reconciler) SetBackoffForTest(policy BackoffPolicy) error {
	if err := policy.validate(); err != nil {
		return err
	}
	r.stateMu.Lock()
	defer r.stateMu.Unlock()
	r.backoff = policy
	return nil
}

func (r *Reconciler) setWatchIntervalForTest(interval time.Duration) error {
	if interval <= 0 {
		return errors.New("safety watch interval must be positive")
	}
	r.stateMu.Lock()
	defer r.stateMu.Unlock()
	r.watchInterval = interval
	return nil
}

// EffectiveMaximumConcurrentWorkers reports the host-wide worker cap the next
// Step's BuildPlan will apply, honoring any active
// Desired.TemporaryCapacityOverride. internal/app's per-step watchdog budget
// calls this before starting each Step so a legitimate temporary scale-up
// widens the JIT-start portion of the budget instead of tripping the watchdog
// on a policy-compliant burst reconcile. A desired-state read failure fails
// safe to the static configured cap -- the same value step() itself falls
// back to when it cannot load desired state -- rather than assuming an
// override might be in effect that cannot be verified. The interactive cap
// only lowers this, so the budget stays an upper bound without it.
func (r *Reconciler) EffectiveMaximumConcurrentWorkers(ctx context.Context) int {
	desired, err := r.deps.State.LoadDesired(ctx)
	if err != nil {
		return r.config.Resources.MaximumConcurrentWorkers
	}
	return EffectiveMaximumConcurrentWorkers(r.config.Resources, desired)
}

func (r *Reconciler) readInputIdle() *time.Duration {
	if r.deps.Presence == nil {
		return nil
	}
	idle, err := r.deps.Presence.InputIdle()
	if err != nil {
		return nil
	}
	return &idle
}

// Step performs one serialized reconciliation. Polling scale-set statistics
// (and therefore advertising capacity) happens before any idle worker removal.
func (r *Reconciler) Step(ctx context.Context) (result ReconcileResult, resultErr error) {
	r.stepMu.Lock()
	defer r.stepMu.Unlock()
	ctx, finishTelemetry := r.deps.Telemetry.BeginReconcile(ctx)
	started := time.Now()
	defer func() {
		r.lastTickNanos.Store(int64(time.Since(started)))
		finishTelemetry(telemetrySnapshot(result), resultErr)
	}()

	memoryRetry := make(map[string]withdrawnOffer)
	for reruns := 0; ; reruns++ {
		if err := ctx.Err(); err != nil {
			return ReconcileResult{}, err
		}
		stepCtx, cancel := context.WithCancelCause(ctx)
		r.stateMu.Lock()
		r.currentStepCancel = cancel
		r.stateMu.Unlock()
		r.finalAdmissionAttempt = reruns >= maxImmediateReruns

		result, err := r.step(stepCtx, cancel, memoryRetry)
		cause := context.Cause(stepCtx)
		r.stateMu.Lock()
		r.currentStepCancel = nil
		r.stateMu.Unlock()
		cancel(nil)

		if errors.Is(cause, errReconcileInputsChanged) && ctx.Err() == nil {
			continue
		}
		if ctxErr := ctx.Err(); ctxErr != nil {
			return result, ctxErr
		}
		if cause != nil && err == nil {
			err = cause
		}
		return result, err
	}
}

func telemetrySnapshot(result ReconcileResult) telemetry.ReconcileSnapshot {
	observed := result.Observed
	snapshot := telemetry.ReconcileSnapshot{
		Valid: observed.SchemaVersion > 0, Phase: string(observed.Phase),
		CPUPercent:           observed.Resources.CPUUtilizationPercent,
		AvailableMemoryBytes: observed.Resources.AvailableMemoryBytes,
		MemoryHeadroomBytes:  result.Plan.MemoryHeadroom,
		ResourceGateBlocked:  observed.ResourceGate.Blocked,
		PowerGateBlocked:     result.Plan.Phase == model.PhasePowerSuspended,
		CheckpointAge:        result.CheckpointAge,
		CheckpointAgeValid:   result.CheckpointAgeValid,
		Pools:                make([]telemetry.ReconcilePool, 0, len(observed.Pools)),
		Workers:              make([]telemetry.ReconcileWorker, 0, len(observed.Workers)),
	}
	for _, pool := range observed.Pools {
		acknowledgementAgeValid := !pool.UpdatedAt.IsZero() && !observed.HeartbeatAt.Before(pool.UpdatedAt)
		snapshot.Pools = append(snapshot.Pools, telemetry.ReconcilePool{
			ID: pool.ID, Advertised: pool.MaxCapacity,
			Assigned: pool.TotalAssignedJobs, Desired: pool.DesiredWorkers,
			AffordableWorkers:              result.Plan.MemoryAffordable[pool.ID],
			CapacityAcknowledged:           pool.CapacityAcknowledged,
			AcknowledgementPendingAge:      observed.HeartbeatAt.Sub(pool.UpdatedAt),
			AcknowledgementPendingAgeValid: acknowledgementAgeValid,
		})
	}
	for _, worker := range observed.Workers {
		snapshot.Workers = append(snapshot.Workers, telemetry.ReconcileWorker{PoolID: worker.PoolID, State: string(worker.State)})
	}
	return snapshot
}

func (r *Reconciler) step(ctx context.Context, cancel context.CancelCauseFunc, memoryRetry map[string]withdrawnOffer) (ReconcileResult, error) {
	if err := ctx.Err(); err != nil {
		return ReconcileResult{}, err
	}

	now := time.Now().UTC()
	desired, err := r.deps.State.LoadDesired(ctx)
	var desiredLoadErr error
	if errors.Is(err, statepkg.ErrNotFound) {
		desired = model.DesiredState{SchemaVersion: 1, Mode: model.ModeDisabled, UpdatedAt: now}
		if err := r.deps.State.SaveDesired(ctx, desired); err != nil {
			return ReconcileResult{NewWorkBlocked: true}, fmt.Errorf("initialize desired state: %w", err)
		}
	} else if err != nil {
		desiredLoadErr = fmt.Errorf("load desired state: %w", err)
		desired = model.DesiredState{SchemaVersion: 1, Mode: model.ModeDisabled, UpdatedAt: now}
	}
	if r.ShuttingDown() {
		desired.Mode = model.ModeDisabled
		desired.TemporaryCapacityOverride = nil
	}

	previous, err := r.deps.State.LoadObserved(ctx)
	checkpointAge := time.Duration(0)
	checkpointAgeValid := err == nil && !previous.HeartbeatAt.IsZero() && !previous.HeartbeatAt.After(now)
	if checkpointAgeValid {
		checkpointAge = now.Sub(previous.HeartbeatAt)
	}
	recoveryOnly := false
	var observedLoadErr error
	observedTransientLoadErr := false
	if err != nil && !errors.Is(err, statepkg.ErrNotFound) {
		if errors.Is(err, statepkg.ErrCorruptObserved) {
			quarantiner, ok := r.deps.State.(interface{ QuarantineObserved(context.Context) error })
			if !ok {
				return ReconcileResult{NewWorkBlocked: true}, errors.Join(ErrUnsafeObservedState, err)
			}
			if quarantineErr := quarantiner.QuarantineObserved(ctx); quarantineErr != nil {
				return ReconcileResult{NewWorkBlocked: true}, errors.Join(ErrUnsafeObservedState, err, quarantineErr)
			}
			observedLoadErr = err
			previous = model.ObservedState{}
			recoveryOnly = true
			desired.Mode = model.ModeDisabled
			desired.TemporaryCapacityOverride = nil
		} else {
			observedLoadErr = fmt.Errorf("load observed state: %w", err)
			observedTransientLoadErr = true
			previous = model.ObservedState{ResourceGate: r.lastResourceGate, PowerGate: r.lastPowerGate}
		}
	}
	r.lastResourceGate, r.lastPowerGate = previous.ResourceGate, previous.PowerGate
	r.observedStateSeen = r.observedStateSeen || !observedTransientLoadErr
	r.savedGatesUnread = !r.observedStateSeen

	var operationErrors []error
	var operationProblems []model.Problem
	record := func(code, message, poolID string, retryable bool, err error) {
		operationProblems = append(operationProblems, problem(now, code, message, poolID, retryable))
		event := LogEvent{At: now, Code: code, Message: message, PoolID: poolID}
		if err != nil {
			operationErrors = append(operationErrors, err)
			event.Cause = err.Error()
		}
		r.writeLog(ctx, event)
	}
	note := func(code, message, poolID string) {
		r.writeLog(ctx, LogEvent{At: now, Code: code, Message: message, PoolID: poolID})
	}
	if desiredLoadErr != nil {
		record("desired-state-error", "desired state could not be read; capacity is held at zero", "", true, desiredLoadErr)
	}
	if observedLoadErr != nil {
		if observedTransientLoadErr {
			record("observed-state-error", "observed state could not be read; new work is blocked", "", true, observedLoadErr)
		} else {
			record("observed-state-recovered", "corrupt observed state was quarantined; exact configured listeners are held at zero and lifecycle mutations are suspended", "", false, observedLoadErr)
		}
	}

	observationFailed := observedTransientLoadErr
	r.inputIdle = r.readInputIdle()
	r.capLogged.CompareAndSwap(capStateUnknown, capStateOf(previous.Presence.InteractiveCapActive))
	r.gateLogged.CompareAndSwap(gateStateUnknown, gateStateOf(previous.ResourceGate))
	r.noteInteractiveCap(ctx, PlanInput{Config: r.config, Desired: desired, InputIdle: r.inputIdle}, now)
	power, powerErr := r.deps.Power.Snapshot(ctx)
	if powerErr != nil {
		observationFailed = true
		power = model.PowerSnapshot{}
		record("power-monitor-error", "power observation failed; new work is blocked", "", true, powerErr)
	}
	watchContext, stopWatch := context.WithCancel(ctx)
	watchDone := make(chan struct{})
	go func(watchedDesired model.DesiredState, watchedPower model.PowerSnapshot, forcedZero bool) {
		defer close(watchDone)
		r.watchSafetyInputs(watchContext, watchedDesired, watchedPower, cancel, forcedZero)
	}(desired, power, recoveryOnly || desiredLoadErr != nil || powerErr != nil || r.ShuttingDown())
	defer func() {
		stopWatch()
		<-watchDone
	}()
	desktop, desktopErr := r.deps.Desktop.Status(ctx)
	desktopStatusKnown := desktopErr == nil
	if desktopErr != nil {
		observationFailed = true
		record("desktop-status-error", "Docker Desktop status failed; new work is blocked", "", true, desktopErr)
	}

	if desired.Mode == model.ModeEnabled && desktopStatusKnown && powerErr == nil {
		_, powerAllowed := evaluatePowerGate(previous.PowerGate, power, r.config.Power, now)
		if powerAllowed && (!desktop.DesktopRunning || !desktop.EngineReachable) {
			startErr := r.deps.Desktop.Start(ctx, r.config.DockerDesktop.StartTimeout.Duration)
			if startErr == nil {
				note("desktop-started", "controller started Docker Desktop", "")
			}
			if startErr != nil {
				observationFailed = true
				record("desktop-start-error", "Docker Desktop did not start within the configured policy", "", true, startErr)
			} else if refreshed, statusErr := r.deps.Desktop.Status(ctx); statusErr != nil {
				desktopStatusKnown = false
				observationFailed = true
				record("desktop-start-status-error", "Docker Desktop status could not be verified after startup", "", true, statusErr)
			} else {
				desktop = refreshed
				if !desktop.DesktopRunning || !desktop.EngineReachable {
					observationFailed = true
					verificationErr := errors.New("desktop remained stopped or its Docker engine remained unreachable after startup")
					record("desktop-start-verification-error", "Docker Desktop did not reach a usable state after startup", "", true, verificationErr)
				}
			}
		}
	}

	r.probeEngineMemory(ctx, desktopStatusKnown, desktop, note)

	resources, resourceErr := r.deps.Resources.Snapshot(ctx)
	if resourceErr != nil {
		observationFailed = true
		resources = model.ResourceSnapshot{}
		record("resource-monitor-error", "resource observation failed; new work is blocked", "", true, resourceErr)
	}
	jobStateKnown := true
	bookkeepingFailed := false
	workers := []model.Worker(nil)
	if mayHaveManagedWorkers(desktop, desktopStatusKnown) {
		latest, listErr := r.deps.Workers.List(ctx)
		bookkeepingErr, inventoryKnown := errors.AsType[*WorkerBookkeepingError](listErr)
		switch {
		case listErr == nil:
			workers = latest
		case !inventoryKnown:
			observationFailed = true
			record("worker-inventory-error", "managed-worker inventory failed; new work is blocked", "", true, listErr)
		case bookkeepingErr.JobIndexUnreadable:
			workers = latest
			jobStateKnown = false
			record("job-index-error", jobIndexUnreadableMessage, "", true, listErr)
		default:
			workers = latest
			bookkeepingFailed = true
			record("worker-bookkeeping-error", "worker artifact bookkeeping failed; capacity is kept, and artifact cleanup and automatic retirement wait", "", true, listErr)
		}
	}
	if !bookkeepingFailed {
		clear(r.unregisteredAwaitingRemoval)
	}
	if enriched, lookupErr := r.enrichWorkerJobs(ctx, workers); lookupErr == nil {
		workers = enriched
	} else if jobStateKnown {
		jobStateKnown = false
		record("job-index-error", jobIndexUnreadableMessage, "", true, lookupErr)
	}
	observationFailed = observationFailed || !jobStateKnown

	previousPools := make(map[string]model.PoolObservation, len(previous.Pools))
	for _, pool := range previous.Pools {
		previousPools[pool.ID] = pool
	}
	identities := make(map[string]scaleset.Identity, len(r.config.GitHub.Targets))
	pools := make([]PoolSnapshot, 0, len(r.config.GitHub.Targets))
	reregister := r.reregisterListeners
	if reregister {
		r.writeLog(ctx, LogEvent{
			At: now, Code: "listener-handshake-reregister",
			Message: "repeated stale capacity handshake; opening a new listener session",
		})
	}
	reregisterFailed := false
	beforePoll := previous
	beforePoll.Pools = make([]model.PoolObservation, 0, len(r.config.GitHub.Targets))
	ceilings := model.ObservedState{Pools: make([]model.PoolObservation, 0, len(r.config.GitHub.Targets))}
	for _, target := range r.config.GitHub.Targets {
		saved := previousPools[target.ID]
		limit := r.drainServiceLimit(target.ID, saved)
		baseline := saved
		baseline.ID, baseline.ScaleSetID, baseline.ListenerID = target.ID, limit.scaleSetID, limit.listenerID
		baseline.MaxCapacity, baseline.CapacityAcknowledged = limit.maximum, limit.confirmed
		baseline.TotalAssignedJobs = limit.assigned
		previousPools[target.ID] = baseline
		beforePoll.Pools = append(beforePoll.Pools, baseline)
		baseline.CapacityAcknowledged = !limit.unsettled
		ceilings.Pools = append(ceilings.Pools, baseline)
		var prior *scaleset.Identity
		if limit.scaleSetID > 0 && limit.listenerID != "" {
			value := scaleset.Identity{ScaleSetID: limit.scaleSetID, ListenerID: limit.listenerID}
			prior = &value
		}
		if reregister {
			prior = nil
		}
		identity, ensureErr := r.ensure(ctx, target, prior)
		if ensureErr != nil {
			if reregister {
				reregisterFailed = true
			}
			record("scale-set-ensure-error", safeScaleSetMessage("ensure", ensureErr), target.ID, scaleset.Retryable(ensureErr), ensureErr)
			pool := PoolSnapshot{
				TargetID: target.ID, TotalAssignedJobs: limit.assigned, AssignmentsUnconfirmed: true,
				Identity:             scaleset.Identity{ScaleSetID: limit.scaleSetID},
				DrainServiceCapacity: limit.capacity,
			}
			limit.confirmed, limit.emptyZero = false, false
			r.rememberDrainLimit(target.ID, limit)
			pools = append(pools, pool)
			continue
		}
		identities[target.ID] = identity
		if identity.ScaleSetID != limit.scaleSetID {
			limit.capacity = 0
			limit.confirmed = false
		}
		coldOffer := limit.confirmed && limit.maximum > 0 && limit.capacity == 0
		waiting := limit.assigned > limit.capacity && !coldOffer
		pools = append(pools, PoolSnapshot{
			TargetID: target.ID, Identity: identity, TotalAssignedJobs: limit.assigned,
			AssignmentsUnconfirmed: !limit.confirmed || prior == nil || *prior != identity,
			DrainServiceCapacity:   limit.capacity, Ready: true,
			AwaitingCapacity: waiting || (limit.scaleSetID > 0 && !limit.confirmed),
		})
	}
	if reregister && !reregisterFailed {
		r.clearStaleHandshake()
	}

	pending := r.pendingCapacitySnapshot()
	provisional := BuildPlan(PlanInput{
		Config: r.config, Desired: desired, Previous: beforePoll, CapacityHysteresis: pending, Pools: pools,
		Workers: workers, Resources: resources, Power: power, Desktop: desktop,
		EngineMemoryTotalBytes: r.engineMemoryTotal, InputIdle: r.inputIdle, PowerUnreadable: powerErr != nil, NewWorkBlocked: observationFailed, RetirementBlocked: bookkeepingFailed, Now: now,
	})
	r.noteResourceGate(ctx, provisional.ResourceGate, resources, now)
	pollPlan := provisional
	pollPlan.AdvertisedCapacity = sequenceCapacityTransfer(ceilings, provisional.AdvertisedCapacity)
	for i := range pools {
		id := pools[i].TargetID
		if limit, ok := pending[id]; ok {
			pollPlan.AdvertisedCapacity[id] = min(pollPlan.AdvertisedCapacity[id], limit)
		}
		if pollPlan.AdvertisedCapacity[id] < provisional.AdvertisedCapacity[id] {
			pools[i].AwaitingCapacity = true
		}
	}
	var reservedMemory uint64
	prePollRefreshFailed := false
	if !recoveryOnly {
		starts := r.startsBeforePoll(provisional, previousPools, pools, workers)
		if provisional.StartDesktop && (provisional.Phase == model.PhaseStarting || len(starts) > 0) {
			if startErr := r.deps.Desktop.Start(ctx, r.config.DockerDesktop.StartTimeout.Duration); startErr != nil {
				record("desktop-start-error", "Docker Desktop did not start within the configured policy", "", true, startErr)
			} else {
				note("desktop-started", "controller started Docker Desktop", "")
			}
		}
		if len(starts) > 0 {
			if err := r.executePlannedStarts(ctx, plannedStartsExecution{
				cancel:     cancel,
				starts:     starts,
				identities: identities,
				baseline: startAdmissionBaseline{
					pools:             pools,
					previous:          previous,
					desired:           desired,
					power:             power,
					resources:         resources,
					desktop:           desktop,
					newWorkBlocked:    observationFailed,
					retirementBlocked: bookkeepingFailed,
				},
				latestResources: &resources,
				now:             now,
				record:          record,
				reservedMemory:  &reservedMemory,
				operationErrors: &operationErrors,
			}); err != nil {
				return ReconcileResult{}, err
			}
			if mayHaveManagedWorkers(desktop, desktopStatusKnown) {
				if latest, listErr := r.listWorkerSnapshot(ctx); listErr != nil {
					jobStateKnown = false
					observationFailed = true
					prePollRefreshFailed = true
					record("worker-pre-poll-refresh-error", "managed-worker refresh failed before the listener poll; new work is blocked", "", true, listErr)
				} else if enriched, lookupErr := r.enrichWorkerJobs(ctx, latest); lookupErr != nil {
					jobStateKnown = false
					observationFailed = true
					prePollRefreshFailed = true
					record("job-index-pre-poll-refresh-error", "durable job lifecycle state could not be refreshed before the listener poll; new work is blocked", "", true, lookupErr)
				} else {
					workers = enriched
				}
			}
		}
	}
	if prePollRefreshFailed {
		for poolID := range pollPlan.AdvertisedCapacity {
			pollPlan.AdvertisedCapacity[poolID] = 0
		}
	}
	if superseded(ctx) {
		return ReconcileResult{}, context.Cause(ctx)
	}
	checkpoint := r.pollCheckpoint(pollCheckpointInput{
		previous:          beforePoll,
		pools:             pools,
		workers:           workers,
		resources:         resources,
		power:             power,
		desktop:           desktop,
		plan:              pollPlan,
		now:               time.Now().UTC(),
		operationProblems: operationProblems,
	})
	boundPendingDrain(&checkpoint, pollPlan.AdvertisedCapacity)
	var (
		stopPollWatch context.CancelFunc
		pollWatchDone chan pollCadenceResult
	)
	if containsReadyPool(pools) {
		checkpointErr := r.persistPollCheckpoint(ctx, checkpoint)
		pollWatchContext, stop := context.WithCancel(ctx)
		stopPollWatch = stop
		pollWatchDone = make(chan pollCadenceResult, 1)
		cadenceState := pollCadenceState{
			desired: desired, beforePoll: ceilings, observed: checkpoint, pools: pools, workers: workers, desktop: desktop,
			advertised: pollPlan.AdvertisedCapacity, operationProblems: operationProblems,
			engineMemoryTotal: r.engineMemoryTotal,
			forcedZero:        recoveryOnly || desiredLoadErr != nil || observationFailed || r.ShuttingDown() || desired.Mode != model.ModeEnabled,
			retirementBlocked: bookkeepingFailed,
			checkpointErr:     checkpointErr,
		}
		go func() {
			pollWatchDone <- r.watchPollCadence(pollWatchContext, cancel, cadenceState)
		}()
	}
	hostInput := PlanInput{
		Config: r.config, Desired: desired, Workers: workers, Resources: resources,
		EngineMemoryTotalBytes: r.engineMemoryTotal, InputIdle: r.inputIdle, RetirementBlocked: bookkeepingFailed,
	}
	activeByPool := make(map[string]int, len(pools))
	occupiedSlots := 0
	for _, worker := range workers {
		if worker.Active() {
			activeByPool[worker.PoolID]++
		}
		if hostInput.occupiesHost(worker) {
			occupiedSlots++
		}
	}
	canPreemptPool := make(map[string]bool, len(pools))
	if !recoveryOnly && desired.Mode == model.ModeEnabled && !r.ShuttingDown() {
		if occupiedSlots < hostWorkerLimit(hostInput) {
			memoryGate := evaluateMemoryBasis(hostInput)
			if !memoryGate.floorBlocked {
				for _, target := range r.config.GitHub.Targets {
					workerMemory := target.EffectiveWorker(r.config.Resources.Worker).Memory
					if affordableWorkerCount(memoryGate.remaining, workerMemory) > 0 {
						canPreemptPool[target.ID] = true
					}
				}
			}
		}
	}
	pollCtxs := make([]context.Context, len(pools))
	cancelPool := make([]context.CancelCauseFunc, len(pools))
	preemptible := make([]bool, len(pools))
	for index, pool := range pools {
		if !pool.Ready {
			continue
		}
		pollCtxs[index], cancelPool[index] = context.WithCancelCause(ctx)
		preemptible[index] = pollPlan.AdvertisedCapacity[pool.TargetID] >= ceilings.Pools[index].MaxCapacity
	}
	defer func() {
		for _, cancelFn := range cancelPool {
			if cancelFn != nil {
				cancelFn(nil)
			}
		}
	}()
	cancelPreemptibleSiblings := func() {
		for idx, cancelFn := range cancelPool {
			if cancelFn != nil && preemptible[idx] {
				cancelFn(errPeerPoolDemand)
			}
		}
	}
	pollResults := make(chan pollResult, len(pools))
	acknowledgedCapacity := make(map[string]int, len(pools))
	capacityAcknowledged := make(map[string]bool, len(pools))
	zeroAcknowledged := make(map[string]bool, len(pools))
	zeroConfirmations := make(map[string]int, len(pools))
	preemptedPools := make(map[string]bool, len(pools))
	var polls sync.WaitGroup
	readyCount := 0
	for index, pool := range pools {
		if !pool.Ready {
			continue
		}
		readyCount++
		polls.Add(1)
		go func(index int, pool PoolSnapshot) {
			defer polls.Done()
			target := r.target(pool.TargetID)
			advertised := pollPlan.AdvertisedCapacity[pool.TargetID]
			result := r.statistics(pollCtxs[index], target, pool.Identity, advertised)
			result.index = index
			pollResults <- result
		}(index, pool)
	}
	collected := make([]pollResult, 0, readyCount)
	var preemptTimer *time.Timer
	var preemptC <-chan time.Time
	preempted := false
	for len(collected) < readyCount {
		select {
		case result := <-pollResults:
			collected = append(collected, result)
			if !preempted && len(collected) < readyCount {
				pool := pools[result.index]
				target := r.target(pool.TargetID)
				canService := result.advertised > activeByPool[pool.TargetID] || pool.DrainServiceCapacity > activeByPool[pool.TargetID]
				if canPreemptPool[pool.TargetID] && canService && result.err == nil && min(result.stats.TotalAssignedJobs, target.MaxCapacity) > activeByPool[pool.TargetID] {
					if preemptTimer == nil {
						preemptTimer = time.NewTimer(peerPollPreemptGrace)
						preemptC = preemptTimer.C
					}
				}
			}
		case <-preemptC:
			preempted = true
			preemptC = nil
			cancelPreemptibleSiblings()
		}
	}
	if preemptTimer != nil {
		preemptTimer.Stop()
	}
	polls.Wait()
	cadenceResult := pollCadenceResult{observed: checkpoint}
	if stopPollWatch != nil {
		stopPollWatch()
		cadenceResult = <-pollWatchDone
	}
	staleThisStep := cadenceResult.superseded
	resources = cadenceResult.observed.Resources
	power = cadenceResult.observed.Power
	previous.ResourceGate = cadenceResult.observed.ResourceGate
	previous.PowerGate = cadenceResult.observed.PowerGate
	cadencePools := make(map[string]model.PoolObservation, len(cadenceResult.observed.Pools))
	for _, pool := range cadenceResult.observed.Pools {
		cadencePools[pool.ID] = pool
	}
	now = time.Now().UTC()
	for _, result := range collected {
		pool := &pools[result.index]
		if !pollSuperseded(result.err) || result.interrupted {
			delete(cadenceResult.memoryLimits, pool.TargetID)
		}
		if result.identity.ScaleSetID != pool.Identity.ScaleSetID {
			pool.DrainServiceCapacity = 0
		}
		if !result.rejected && (result.err != nil || result.interrupted) {
			pool.DrainServiceCapacity = min(pool.DrainServiceCapacity, result.advertised)
		}
		pool.Identity = result.identity
		identities[pool.TargetID] = result.identity
		if result.err != nil {
			prior := ceilings.Pools[result.index]
			unsettled := !prior.CapacityAcknowledged || (!result.rejected && result.advertised > prior.MaxCapacity)
			if ctx.Err() == nil && errors.Is(context.Cause(pollCtxs[result.index]), errPeerPoolDemand) && pollSuperseded(result.err) {
				preemptedPools[pool.TargetID] = true
				confirmed := prior.CapacityAcknowledged &&
					result.advertised == prior.MaxCapacity &&
					pool.Identity.ScaleSetID == prior.ScaleSetID &&
					pool.Identity.ListenerID == prior.ListenerID
				pool.Ready = true
				pool.AssignmentsUnconfirmed = true
				pool.AwaitingCapacity = !confirmed
				if confirmed {
					acknowledgedCapacity[pool.TargetID] = prior.MaxCapacity
					capacityAcknowledged[pool.TargetID] = true
				}
				r.rememberDrainLimit(pool.TargetID, drainLimit{
					scaleSetID: pool.Identity.ScaleSetID, listenerID: pool.Identity.ListenerID, maximum: prior.MaxCapacity,
					capacity: pool.DrainServiceCapacity, assigned: pool.TotalAssignedJobs, confirmed: confirmed, unsettled: unsettled,
				})
				continue
			}
			pool.AwaitingCapacity = true
			pool.Ready = false
			pool.AssignmentsUnconfirmed = true
			r.rememberDrainLimit(pool.TargetID, drainLimit{
				scaleSetID: pool.Identity.ScaleSetID, listenerID: pool.Identity.ListenerID, maximum: prior.MaxCapacity,
				capacity: pool.DrainServiceCapacity, assigned: pool.TotalAssignedJobs, unsettled: unsettled,
			})
			if pollSuperseded(result.err) {
				continue
			}
			record("scale-set-statistics-error", safeScaleSetMessage("poll", result.err), pool.TargetID, scaleset.Retryable(result.err), result.err)
			continue
		}
		pool.TotalAssignedJobs = result.stats.TotalAssignedJobs
		pool.AssignmentsUnconfirmed = false
		if result.advertised > 0 {
			pool.DrainServiceCapacity = result.advertised
		} else if result.stats.TotalAssignedJobs == 0 {
			pool.DrainServiceCapacity = 0
		}
		retry := memoryRetry[pool.TargetID]
		if result.advertised > 0 && !result.interrupted && retry.identity == pool.Identity && retry.limit == result.advertised {
			pool.AwaitingCapacity = false
		}
		if result.advertised == 0 && pool.TotalAssignedJobs > pool.DrainServiceCapacity {
			pool.AwaitingCapacity = true
		}
		acknowledgedCapacity[pool.TargetID] = result.advertised
		capacityAcknowledged[pool.TargetID] = true
		zeroAcknowledged[pool.TargetID] = result.advertised == 0
		emptyZero := result.advertised == 0 && result.stats.TotalAssignedJobs == 0
		if emptyZero {
			zeroConfirmations[pool.TargetID] = 1
			prior := r.drainServiceLimit(pool.TargetID, previousPools[pool.TargetID])
			if !result.interrupted && prior.scaleSetID == pool.Identity.ScaleSetID && prior.listenerID == pool.Identity.ListenerID && prior.emptyZero {
				zeroConfirmations[pool.TargetID] = 2
			}
		}
		r.rememberDrainLimit(pool.TargetID, drainLimit{
			scaleSetID: pool.Identity.ScaleSetID, listenerID: pool.Identity.ListenerID, maximum: result.advertised,
			capacity: pool.DrainServiceCapacity, assigned: pool.TotalAssignedJobs, confirmed: true, emptyZero: emptyZero,
		})
	}
	clear(memoryRetry)
	for id, limit := range cadenceResult.memoryLimits {
		if pool := findPool(pools, id); limit > 0 && limit < pollPlan.AdvertisedCapacity[id] && !pool.Ready {
			memoryRetry[id] = withdrawnOffer{identity: pool.Identity, limit: limit}
		}
	}
	if cause := context.Cause(ctx); cause != nil {
		if staleThisStep {
			r.noteStaleHandshake()
		}
		if errors.Is(cause, errReconcileInputsChanged) {
			return ReconcileResult{}, cause
		}
		if len(operationProblems) == 0 {
			operationProblems = append(operationProblems, problem(time.Now().UTC(), "reconcile-canceled", "reconciliation was canceled before a serving checkpoint; new work is blocked", "", true))
		}
		canceledObserved := r.pollCheckpoint(pollCheckpointInput{
			previous:          beforePoll,
			pools:             pools,
			workers:           workers,
			resources:         resources,
			power:             power,
			desktop:           desktop,
			plan:              pollPlan,
			now:               time.Now().UTC(),
			operationProblems: operationProblems,
		})
		if saveErr := r.persistObserved(ctx, canceledObserved); saveErr != nil {
			operationErrors = append(operationErrors, fmt.Errorf("save observed state: %w", saveErr))
		}
		return ReconcileResult{
			Observed:       canceledObserved,
			NewWorkBlocked: observationFailed || desiredLoadErr != nil,
		}, errors.Join(cause, errors.Join(operationErrors...))
	}
	if cadenceResult.checkpointErr != nil {
		record("reconcile-checkpoint-error", "controller heartbeat checkpoint failed during the listener poll", "", true, cadenceResult.checkpointErr)
	}

	if mayHaveManagedWorkers(desktop, desktopStatusKnown) {
		if latest, listErr := r.listWorkerSnapshot(ctx); listErr != nil {
			jobStateKnown = false
			observationFailed = true
			record("worker-refresh-error", "managed-worker refresh failed after capacity update; new work is blocked", "", true, listErr)
		} else if enriched, lookupErr := r.enrichWorkerJobs(ctx, latest); lookupErr != nil {
			jobStateKnown = false
			observationFailed = true
			record("job-index-refresh-error", "durable job lifecycle state could not be refreshed after the capacity update; automatic retirement is blocked", "", true, lookupErr)
		} else {
			workers = enriched
		}
	}

	if jobStateKnown {
		var candidates []int
		for index := range workers {
			worker := &workers[index]
			if worker.State != model.WorkerIdle || worker.JobID != "" || worker.RunnerID <= 0 {
				continue
			}
			if pool := findPool(pools, worker.PoolID); !pool.Ready {
				continue
			}
			candidates = append(candidates, index)
		}
		registrationCheckCap := max(r.config.Resources.MaximumConcurrentWorkers, 1)
		if n := len(candidates); n > 0 {
			start := int(r.registrationCheckCursor % uint64(n))
			checked := 0
			for i := range n {
				worker := &workers[candidates[(start+i)%n]]
				if checked >= registrationCheckCap {
					note("worker-registration-check-deferred-step-budget", "registration verification was deferred to a later reconcile step because this step already reached its per-step registration-check budget", worker.PoolID)
					continue
				}
				checked++
				registered, registrationErr := r.runnerRegistered(ctx, worker.PoolID, worker.RunnerID, worker.Name)
				if registrationErr != nil {
					record("runner-registration-check-error", safeScaleSetMessage("verify runner registration", registrationErr), worker.PoolID, scaleset.Retryable(registrationErr), registrationErr)
					continue
				}
				if !registered {
					worker.State = model.WorkerUnregistered
					if bookkeepingFailed {
						r.unregisteredAwaitingRemoval[worker.ID] = struct{}{}
					}
					r.writeLog(ctx, LogEvent{At: now, Code: "runner-registration-missing", Message: "idle worker registration no longer exists and will be retired", PoolID: worker.PoolID, WorkerID: worker.ID})
				}
			}
			r.registrationCheckCursor += uint64(checked)
		}
	}

	plan := BuildPlan(PlanInput{
		Config: r.config, Desired: desired, Previous: previous, CapacityHysteresis: acknowledgedCapacity, Pools: pools,
		Workers: workers, Resources: resources, Power: power, Desktop: desktop,
		EngineMemoryTotalBytes: r.engineMemoryTotal, InputIdle: r.inputIdle, PowerUnreadable: powerErr != nil, NewWorkBlocked: observationFailed, RetirementBlocked: bookkeepingFailed, Now: now,
	})
	alignAdvertisedCapacity(plan.AdvertisedCapacity, acknowledgedCapacity, capacityAcknowledged)
	if recoveryOnly {
		plan.Start = nil
		plan.Remove = nil
		plan.StartDesktop = false
		plan.StopDesktop = false
		plan.ShutdownWSL = false
	}

	if plan.StartDesktop {
		if startErr := r.deps.Desktop.Start(ctx, r.config.DockerDesktop.StartTimeout.Duration); startErr != nil {
			record("desktop-start-error", "Docker Desktop did not start within the configured policy", "", true, startErr)
		} else {
			note("desktop-started", "controller started Docker Desktop", "")
		}
	}

	retirementDeregistrationCap := max(r.config.Resources.MaximumConcurrentWorkers, 1)
	retirementDeregistrations := 0

	removalOrder := make([]int, len(plan.Remove))
	if n := len(removalOrder); n > 0 {
		start := int(r.retirementCursor % uint64(n))
		for i := range removalOrder {
			removalOrder[i] = (start + i) % n
		}
	}

	seenRemoval := map[string]struct{}{}
	for _, removeIndex := range removalOrder {
		worker := plan.Remove[removeIndex]
		if _, duplicate := seenRemoval[worker.ID]; duplicate {
			continue
		}
		seenRemoval[worker.ID] = struct{}{}
		if worker.State == model.WorkerBusy {
			record("busy-worker-removal-refused", "controller policy refused to remove a busy worker", worker.PoolID, false, nil)
			continue
		}
		if bookkeepingFailed && worker.State != model.WorkerExited {
			note("worker-retirement-bookkeeping-unavailable", "worker removal was deferred until artifact bookkeeping succeeds", worker.PoolID)
			continue
		}
		if worker.State == model.WorkerUnregistered {
			removed, removeErr := r.deps.Workers.RemoveIfIdle(ctx, worker.ID)
			if removeErr != nil {
				record("unregistered-worker-remove-error", "unregistered idle worker removal failed", worker.PoolID, true, removeErr)
				continue
			}
			if !removed {
				record("unregistered-worker-became-busy", "worker acquired work during final removal verification and was preserved", worker.PoolID, false, nil)
				continue
			}
			r.writeLog(ctx, LogEvent{At: now, Code: "unregistered-worker-removed", Message: "removed idle container after GitHub deleted its one-job registration", PoolID: worker.PoolID, WorkerID: worker.ID})
			continue
		}
		requiredCapacity, configuredPool := plan.AdvertisedCapacity[worker.PoolID]
		if worker.State != model.WorkerExited && !configuredPool {
			record("worker-retirement-pool-unknown", "automatic retirement was refused because the worker pool is not configured and cannot be quiesced", worker.PoolID, false, nil)
			continue
		}
		if worker.State != model.WorkerExited && preemptedPools[worker.PoolID] {
			continue
		}
		if worker.State != model.WorkerExited && !jobStateKnown {
			record("worker-retirement-job-state-unknown", "automatic retirement was refused because durable job state is unavailable", worker.PoolID, true, nil)
			continue
		}
		if configuredPool && !capacityAcknowledged[worker.PoolID] {
			record("worker-removal-capacity-unconfirmed", "idle worker removal was deferred because the listener did not acknowledge the capacity update", worker.PoolID, true, nil)
			continue
		}
		if configuredPool && acknowledgedCapacity[worker.PoolID] != requiredCapacity {
			record("worker-removal-capacity-stale", "idle worker removal was deferred until the listener acknowledges the current planned capacity", worker.PoolID, true, nil)
			staleThisStep = true
			continue
		}
		pool := findPool(pools, worker.PoolID)
		if worker.State != model.WorkerExited && configuredPool && requiredCapacity != 0 {
			if pool.TotalAssignedJobs == 0 && (provisional.deferredShrink[worker.PoolID] > 0 || previousPools[worker.PoolID].TotalAssignedJobs > 0) {
				note("worker-removal-zero-unconfirmed", "the last assignment cleared during a positive capacity poll; waiting for zero capacity", worker.PoolID)
			} else {
				record("worker-retirement-quiescence-required", "automatic retirement was deferred because the pool still advertises assignment headroom", worker.PoolID, false, nil)
			}
			continue
		}
		if configuredPool && requiredCapacity == 0 && !zeroAcknowledged[worker.PoolID] {
			note("worker-removal-zero-unconfirmed", "idle worker removal was deferred until the listener acknowledges zero capacity", worker.PoolID)
			continue
		}
		if worker.State != model.WorkerExited && (pool.TotalAssignedJobs != 0 || zeroConfirmations[worker.PoolID] < 2) {
			note("worker-retirement-zero-stability-unconfirmed", "automatic retirement was deferred until two capacity-zero polls report no assigned jobs", worker.PoolID)
			continue
		}
		if worker.State != model.WorkerExited {
			if worker.RunnerID <= 0 {
				record("worker-retirement-runner-id-missing", "automatic retirement was refused because the managed worker has no persisted GitHub runner ID", worker.PoolID, false, nil)
				continue
			}
			if retirementDeregistrations >= retirementDeregistrationCap {
				note("worker-retirement-deferred-step-budget", "idle worker retirement was deferred to a later reconcile step to stay within this step's deregistration retry budget", worker.PoolID)
				continue
			}
			retirementDeregistrations++
			if removeRunnerErr := r.deregisterRunner(ctx, worker.PoolID, worker.RunnerID); removeRunnerErr != nil {
				record("runner-deregistration-error", safeScaleSetMessage("deregister quiesced runner", removeRunnerErr), worker.PoolID, scaleset.Retryable(removeRunnerErr), removeRunnerErr)
				continue
			}
		}
		removed, removeErr := r.deps.Workers.RemoveIfIdle(ctx, worker.ID)
		if removeErr != nil {
			record("worker-remove-error", "idle worker removal failed", worker.PoolID, true, removeErr)
			continue
		}
		if !removed {
			record("worker-became-busy", "worker acquired work during drain and was preserved", worker.PoolID, false, nil)
		}
	}
	r.retirementCursor += uint64(retirementDeregistrations)

	if err := r.executePlannedStarts(ctx, plannedStartsExecution{
		cancel:     cancel,
		starts:     plan.Start,
		identities: identities,
		baseline: startAdmissionBaseline{
			pools:             pools,
			previous:          previous,
			desired:           desired,
			power:             power,
			resources:         resources,
			desktop:           desktop,
			newWorkBlocked:    observationFailed,
			retirementBlocked: bookkeepingFailed,
		},
		now:             now,
		record:          record,
		reservedMemory:  &reservedMemory,
		operationErrors: &operationErrors,
	}); err != nil {
		return ReconcileResult{}, err
	}

	if plan.StopDesktop || plan.ShutdownWSL {
		if !gamingTeardownConfirmed(r.config.GitHub.Targets, pools, zeroAcknowledged, zeroConfirmations) {
			note("gaming-zero-capacity-unconfirmed", "Docker and WSL shutdown was deferred until every listener has acknowledged zero capacity, twice for a pool with no assigned job", "")
			plan.StopDesktop = false
			plan.ShutdownWSL = false
		}
	}
	if plan.StopDesktop || plan.ShutdownWSL {
		var currentWorkers []model.Worker
		var inventoryErr error
		if mayHaveManagedWorkers(desktop, desktopStatusKnown) {
			currentWorkers, inventoryErr = r.listWorkerSnapshot(ctx)
		}
		if inventoryErr != nil {
			record("gaming-preflight-error", "gaming shutdown was deferred because worker status could not be verified", "", true, inventoryErr)
		} else if enriched, lookupErr := r.enrichWorkerJobs(ctx, currentWorkers); lookupErr != nil {
			record("gaming-job-index-error", "gaming shutdown was deferred because durable job lifecycle state could not be verified", "", true, lookupErr)
		} else if containsActiveWorker(enriched) {
			record("gaming-active-race", "gaming shutdown was deferred because a managed worker is still active", "", false, nil)
		} else {
			if plan.StopDesktop {
				if stopErr := r.deps.Desktop.Stop(ctx, r.config.DockerDesktop.StopTimeout.Duration); stopErr != nil {
					record("desktop-stop-error", "Docker Desktop did not stop within the configured policy", "", true, stopErr)
				} else {
					note("desktop-stopped", "controller stopped Docker Desktop", "")
				}
			}
			if plan.ShutdownWSL {
				if shutdownErr := r.deps.Desktop.ShutdownAllWSL(ctx); shutdownErr != nil {
					record("wsl-shutdown-error", "one or more WSL distributions remain running", "", true, shutdownErr)
				} else {
					note("wsl-shutdown", "controller shut down every WSL distribution", "")
				}
			}
		}
	}

	if latest, statusErr := r.deps.Desktop.Status(ctx); statusErr == nil {
		desktop = latest
		desktopStatusKnown = true
	} else {
		desktopStatusKnown = false
		record("desktop-final-status-error", "final Docker Desktop status failed", "", true, statusErr)
	}
	if mayHaveManagedWorkers(desktop, desktopStatusKnown) {
		if latest, listErr := r.listWorkerSnapshot(ctx); listErr == nil {
			if enriched, lookupErr := r.enrichWorkerJobs(ctx, latest); lookupErr != nil {
				record("job-index-final-error", "final durable job lifecycle state could not be read", "", true, lookupErr)
			} else {
				workers = enriched
			}
		} else {
			record("worker-final-inventory-error", "final managed-worker inventory failed", "", true, listErr)
		}
	} else {
		workers = nil
	}

	postPlan := BuildPlan(PlanInput{
		Config: r.config, Desired: desired, Previous: previous, CapacityHysteresis: acknowledgedCapacity, Pools: pools,
		Workers: workers, Resources: resources, Power: power, Desktop: desktop,
		EngineMemoryTotalBytes: r.engineMemoryTotal, InputIdle: r.inputIdle, PowerUnreadable: powerErr != nil, NewWorkBlocked: observationFailed, RetirementBlocked: bookkeepingFailed, Now: now,
	})
	alignAdvertisedCapacity(postPlan.AdvertisedCapacity, acknowledgedCapacity, capacityAcknowledged)
	if superseded(ctx) {
		if staleThisStep {
			r.noteStaleHandshake()
		}
		return ReconcileResult{}, context.Cause(ctx)
	}
	observedPools := make([]model.PoolObservation, 0, len(r.config.GitHub.Targets))
	for _, target := range r.config.GitHub.Targets {
		pool := findPool(pools, target.ID)
		priorPool := cadencePools[target.ID]
		actualCapacity := priorPool.MaxCapacity
		if capacityAcknowledged[target.ID] {
			actualCapacity = acknowledgedCapacity[target.ID]
		}
		updatedAt := r.poolAcknowledgementTransitionAt(poolAcknowledgementState{
			targetID:        target.ID,
			prior:           priorPool,
			scaleSetID:      pool.Identity.ScaleSetID,
			listenerID:      pool.Identity.ListenerID,
			capacity:        actualCapacity,
			pendingCapacity: pollPlan.AdvertisedCapacity[target.ID],
			acknowledged:    capacityAcknowledged[target.ID],
			now:             now,
		})
		observedPools = append(observedPools, model.PoolObservation{
			ID: target.ID, ScaleSetID: pool.Identity.ScaleSetID, ListenerID: pool.Identity.ListenerID,
			TotalAssignedJobs: pool.TotalAssignedJobs, MaxCapacity: actualCapacity, CapacityAcknowledged: capacityAcknowledged[target.ID],
			ZeroCapacityConfirmations: zeroConfirmations[target.ID],
			DrainServiceCapacity:      pool.DrainServiceCapacity,
			DesiredWorkers:            postPlan.DesiredWorkers[target.ID], UpdatedAt: updatedAt,
		})
	}
	for _, target := range r.config.GitHub.Targets {
		if postPlan.MemoryClamped[target.ID] {
			note("memory-clamped-capacity", "the memory term or host-floor backstop clamped worker starts or advertised capacity below host and pool limits", target.ID)
		}
		if postPlan.GamingDeferredAssignments[target.ID] {
			note("gaming-assigned-job-deferred", "gaming mode starts no worker; GitHub keeps the assigned job no existing worker covers queued until the host leaves gaming mode", target.ID)
		}
	}
	problems := append([]model.Problem(nil), postPlan.Problems...)
	problems = append(problems, operationProblems...)
	var drainStartedAt *time.Time
	if postPlan.Phase == model.PhaseDraining {
		drainStartedAt = previous.DrainStartedAt
		if drainStartedAt == nil || now.Before(*drainStartedAt) {
			value := now
			drainStartedAt = &value
		}
		if now.Sub(*drainStartedAt) >= r.config.Drain.WarningAfter.Duration {
			problems = append(problems, problem(now, "drain-warning", "drain is taking longer than the configured warning threshold; active work will continue", "", false))
		}
	}
	phase := postPlan.Phase
	if len(operationProblems) > 0 {
		phase = model.PhaseDegraded
	}
	observed := model.ObservedState{
		SchemaVersion: 1, Phase: phase, HeartbeatAt: time.Now().UTC(), DrainStartedAt: drainStartedAt,
		QuiesceReason: postPlan.QuiesceReason, Version: r.version,
		Pools: observedPools, Workers: append([]model.Worker(nil), workers...), Resources: resources,
		Power: power, Desktop: desktop, ResourceGate: postPlan.ResourceGate, PowerGate: postPlan.PowerGate,
		Problems: problems, Controller: r.controllerCost(), Presence: postPlan.Presence,
	}
	r.noteResourceGate(ctx, observed.ResourceGate, observed.Resources, observed.HeartbeatAt)
	if saveErr := r.persistObserved(ctx, observed); saveErr != nil {
		operationErrors = append(operationErrors, fmt.Errorf("save observed state: %w", saveErr))
	}
	if staleThisStep {
		r.noteStaleHandshake()
	} else if containsReadyPool(pools) {
		r.clearStaleHandshake()
	}
	return ReconcileResult{
		Observed: observed, Plan: postPlan,
		CheckpointAge: checkpointAge, CheckpointAgeValid: checkpointAgeValid,
		NewWorkBlocked: observationFailed || desiredLoadErr != nil,
	}, errors.Join(operationErrors...)
}

func (r *Reconciler) noteStaleHandshake() {
	r.staleHandshakeCycles++
	if r.staleHandshakeCycles >= handshakeStaleCycleLimit {
		r.reregisterListeners = true
	}
}

func (r *Reconciler) clearStaleHandshake() {
	r.staleHandshakeCycles = 0
	r.reregisterListeners = false
}

func alignAdvertisedCapacity(planned map[string]int, acknowledged map[string]int, acked map[string]bool) {
	for poolID, capacity := range acknowledged {
		if acked[poolID] {
			planned[poolID] = capacity
		}
	}
}

func (r *Reconciler) probeEngineMemory(ctx context.Context, desktopStatusKnown bool, desktop model.DesktopStatus, note func(code, message, poolID string)) {
	if r.config.Resources.WorkerMemoryBudget == 0 {
		return
	}
	if !desktopStatusKnown {
		return
	}
	if !desktop.DesktopRunning || !desktop.EngineReachable {
		r.engineMemoryTotal = 0
		return
	}
	if r.engineMemoryTotal != 0 {
		return
	}
	total, err := r.deps.EngineMemory.EngineMemoryTotal(ctx)
	if err != nil || total == 0 {
		note("engine-memory-probe-error", "engine VM memory could not be probed; the configured workerMemoryBudget is used unverified", "")
		return
	}
	r.engineMemoryTotal = total
}

func (r *Reconciler) resourceTier(poolID string) string {
	for _, target := range r.config.GitHub.Targets {
		if target.ID == poolID {
			if target.Resources.Worker != nil {
				return "target_override"
			}
			return "default"
		}
	}
	return "unknown"
}

func (r *Reconciler) ensure(ctx context.Context, target config.Target, previous *scaleset.Identity) (scaleset.Identity, error) {
	definition := scaleset.Definition{
		TargetID: target.ID, URL: target.URL, Scope: string(target.Scope), ClientID: target.ClientID, InstallationID: target.InstallationID, SecretID: target.SecretID,
		RunnerGroup: target.RunnerGroup, ScaleSetName: target.ScaleSetName, Labels: append([]string(nil), target.Labels...),
	}
	return RetryValue(ctx, r.backoffPolicy(), scaleset.Retryable, func(callCtx context.Context) (scaleset.Identity, error) {
		return r.deps.ScaleSets.Ensure(callCtx, definition, previous)
	})
}

type pollResult struct {
	index       int
	identity    scaleset.Identity
	advertised  int
	stats       scaleset.Statistics
	err         error
	rejected    bool
	interrupted bool
}

func (r *Reconciler) statistics(ctx context.Context, target config.Target, identity scaleset.Identity, maxCapacity int) pollResult {
	result := pollResult{identity: identity, advertised: maxCapacity}
	attempts := 0
	poll := func(callCtx context.Context) (scaleset.Statistics, error) {
		attempts++
		return r.deps.ScaleSets.Statistics(callCtx, result.identity, maxCapacity)
	}
	result.stats, result.err = RetryValue(ctx, r.backoffPolicy(), scaleset.Retryable, poll)
	result.interrupted = attempts > 1
	stale := errors.Is(result.err, scaleset.ErrStatisticsStale)
	if !scaleset.IsKind(result.err, scaleset.ErrorNotFound) && !stale {
		result.rejected = attempts == 1 && rejectedPoll(result.err)
		return result
	}
	recreated, ensureErr := r.ensure(ctx, target, nil)
	if ensureErr != nil {
		result.err = errors.Join(result.err, ensureErr)
		return result
	}
	if stale && recreated == identity {
		return result
	}
	result.interrupted = true
	result.identity = recreated
	result.stats, result.err = RetryValue(ctx, r.backoffPolicy(), scaleset.Retryable, poll)
	return result
}

func rejectedPoll(err error) bool {
	for ; err != nil; err = errors.Unwrap(err) {
		if fault, ok := err.(*scaleset.Error); ok {
			return fault.Operation == "poll" && fault.Kind == scaleset.ErrorForbidden && fault.StatusCode == 403
		}
	}
	return false
}

func (r *Reconciler) deregisterRunner(ctx context.Context, poolID string, runnerID int64) error {
	if poolID == "" || runnerID <= 0 {
		return errors.New("positive GitHub runner ID and pool ID are required for deregistration")
	}
	_, err := RetryValue(ctx, r.backoffPolicy(), scaleset.Retryable, func(callContext context.Context) (struct{}, error) {
		err := r.deps.ScaleSets.RemoveRunner(callContext, poolID, runnerID)
		if scaleset.IsKind(err, scaleset.ErrorNotFound) {
			err = nil
		}
		return struct{}{}, err
	})
	return err
}

func (r *Reconciler) runnerRegistered(ctx context.Context, poolID string, runnerID int64, runnerName string) (bool, error) {
	return RetryValue(ctx, r.backoffPolicy(), scaleset.Retryable, func(callContext context.Context) (bool, error) {
		return r.deps.ScaleSets.RunnerRegistered(callContext, poolID, runnerID, runnerName)
	})
}

func (r *Reconciler) target(id string) config.Target {
	for _, target := range r.config.GitHub.Targets {
		if target.ID == id {
			return target
		}
	}
	return config.Target{ID: id}
}

func (r *Reconciler) nextRunnerName(_ string, now time.Time) string {
	r.stateMu.Lock()
	r.sequence++
	sequence := r.sequence
	r.stateMu.Unlock()
	suffix := "-" + strconv.FormatInt(now.UnixNano(), 36) + "-" + strconv.FormatUint(sequence, 36)
	base := r.config.Host.RunnerNamePrefix
	const maximum = 64
	if len(base)+len(suffix) > maximum {
		base = strings.TrimRight(base[:maximum-len(suffix)], "-._")
	}
	return base + suffix
}

func (r *Reconciler) backoffPolicy() BackoffPolicy {
	r.stateMu.Lock()
	defer r.stateMu.Unlock()
	return r.backoff
}

func (r *Reconciler) safetyWatchInterval() time.Duration {
	r.stateMu.Lock()
	defer r.stateMu.Unlock()
	return r.watchInterval
}

func (r *Reconciler) drainServiceLimit(poolID string, saved model.PoolObservation) drainLimit {
	r.stateMu.Lock()
	defer r.stateMu.Unlock()
	if limit, ok := r.drainCapacity[poolID]; ok {
		return limit
	}
	return drainLimit{
		scaleSetID: saved.ScaleSetID, listenerID: saved.ListenerID, maximum: saved.MaxCapacity,
		assigned: saved.TotalAssignedJobs, confirmed: saved.CapacityAcknowledged,
		unsettled: saved.ScaleSetID > 0 && !saved.CapacityAcknowledged,
	}
}

func (r *Reconciler) rememberDrainLimit(id string, limit drainLimit) {
	r.stateMu.Lock()
	defer r.stateMu.Unlock()
	r.drainCapacity[id] = limit
}

func (r *Reconciler) seedPendingCapacity(capacity map[string]int) {
	r.capacityMu.Lock()
	defer r.capacityMu.Unlock()
	if len(capacity) == 0 {
		return
	}
	if r.pendingCapacity == nil {
		r.pendingCapacity = make(map[string]int, len(capacity))
	}
	for poolID, value := range capacity {
		r.pendingCapacity[poolID] = max(value, 0)
	}
}

func (r *Reconciler) watchSafetyInputs(ctx context.Context, desired model.DesiredState, power model.PowerSnapshot, cancel context.CancelCauseFunc, forcedZero bool) {
	ticker := time.NewTicker(r.safetyWatchInterval())
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			if !forcedZero {
				latestDesired, err := r.deps.State.LoadDesired(ctx)
				if ctx.Err() != nil {
					return
				}
				if errors.Is(err, statepkg.ErrNotFound) {
					latestDesired = model.DesiredState{SchemaVersion: 1, Mode: model.ModeDisabled}
					err = nil
				}
				if err != nil || !sameAdmissionIntent(desired, latestDesired) {
					cancel(errReconcileInputsChanged)
					return
				}
			}
			if !forcedZero && r.config.Power.Policy == config.PowerACOnly {
				latestPower, err := r.deps.Power.Snapshot(ctx)
				if ctx.Err() != nil {
					return
				}
				if err != nil || latestPower.ACConnected != power.ACConnected {
					cancel(errReconcileInputsChanged)
					return
				}
			}
		}
	}
}

func (r *Reconciler) confirmedDemand(pool PoolSnapshot) bool {
	r.stateMu.Lock()
	defer r.stateMu.Unlock()
	last, ok := r.drainCapacity[pool.TargetID]
	return ok && last.confirmed && last.scaleSetID == pool.Identity.ScaleSetID && last.assigned == pool.TotalAssignedJobs
}

func (r *Reconciler) startsBeforePoll(p Plan, previous map[string]model.PoolObservation, pools []PoolSnapshot, workers []model.Worker) []StartDecision {
	if len(p.Start) == 0 {
		return p.Start
	}
	active := make(map[string]int, len(p.AdvertisedCapacity))
	for _, w := range workers {
		if w.Active() {
			active[w.PoolID]++
		}
	}
	withdrawing := make(map[string]bool)
	for id, capacity := range p.AdvertisedCapacity {
		if previous[id].MaxCapacity > max(capacity, active[id]) {
			withdrawing[id] = true
		}
	}
	var starts []StartDecision
	for _, start := range p.Start {
		pool := findPool(pools, start.PoolID)
		assigned := pool.TotalAssignedJobs
		if pool.AwaitingCapacity {
			start.Count = min(start.Count, pool.DrainServiceCapacity-active[start.PoolID])
		}
		if assigned > active[start.PoolID] && (pool.AssignmentsUnconfirmed || !r.confirmedDemand(pool)) {
			if p.Phase != model.PhaseReady {
				continue
			}
			assigned = 0
			start.Count = min(start.Count, r.target(start.PoolID).WarmIdle-active[start.PoolID])
		}
		if len(withdrawing) > 1 || (len(withdrawing) == 1 && !withdrawing[start.PoolID]) {
			start.Count = min(start.Count, assigned-active[start.PoolID])
		}
		if start.Count > 0 {
			starts = append(starts, start)
		}
	}
	return starts
}

type startAdmissionBaseline struct {
	pools             []PoolSnapshot
	previous          model.ObservedState
	desired           model.DesiredState
	power             model.PowerSnapshot
	resources         model.ResourceSnapshot
	desktop           model.DesktopStatus
	newWorkBlocked    bool
	retirementBlocked bool
}

type plannedStartsExecution struct {
	cancel          context.CancelCauseFunc
	starts          []StartDecision
	identities      map[string]scaleset.Identity
	baseline        startAdmissionBaseline
	latestResources *model.ResourceSnapshot
	now             time.Time
	record          func(code, message, poolID string, retryable bool, err error)
	reservedMemory  *uint64
	operationErrors *[]error
}

type startBatchSnapshot struct {
	desktop model.DesktopStatus
	workers []model.Worker
}

type startAdmissionCheck struct {
	poolID          string
	baseline        startAdmissionBaseline
	batch           startBatchSnapshot
	reservedMemory  uint64
	latestResources *model.ResourceSnapshot
}

func (r *Reconciler) probeStartBatch(ctx context.Context, newWorkBlocked bool) (startBatchSnapshot, error) {
	desktop, err := r.deps.Desktop.Status(ctx)
	if err != nil {
		return startBatchSnapshot{}, err
	}
	workers, err := r.listWorkerSnapshot(ctx)
	if err != nil {
		return startBatchSnapshot{}, err
	}
	enriched, err := r.enrichWorkerJobs(ctx, workers)
	if err != nil {
		if !newWorkBlocked {
			return startBatchSnapshot{}, err
		}
		enriched = workers
	}
	return startBatchSnapshot{desktop: desktop, workers: enriched}, nil
}

func startAdmissionFailed(exec plannedStartsExecution, err error) error {
	if err != nil && exec.baseline.newWorkBlocked {
		exec.record("assigned-worker-start-deferred", "a worker for an assigned job was not started because the host state could not be read", "", true, err)
		return nil
	}
	exec.cancel(errReconcileInputsChanged)
	return errReconcileInputsChanged
}

func (r *Reconciler) executePlannedStarts(ctx context.Context, exec plannedStartsExecution) error {
	if len(exec.starts) == 0 {
		return nil
	}
	batch, batchErr := r.probeStartBatch(ctx, exec.baseline.newWorkBlocked)
	if batchErr != nil {
		return startAdmissionFailed(exec, batchErr)
	}
	for _, decision := range exec.starts {
		identity, ok := exec.identities[decision.PoolID]
		if !ok {
			continue
		}
		limits, configured := r.config.WorkerForTarget(decision.PoolID)
		if !configured {
			exec.record("worker-profile-missing", "planned worker target has no configured resource profile", decision.PoolID, false, nil)
			continue
		}
		for range decision.Count {
			if err := ctx.Err(); err != nil {
				*exec.operationErrors = append(*exec.operationErrors, err)
				break
			}
			allowed, safetyChanged, admissionErr := r.freshStartAllowed(ctx, startAdmissionCheck{
				poolID:          decision.PoolID,
				baseline:        exec.baseline,
				batch:           batch,
				reservedMemory:  *exec.reservedMemory,
				latestResources: exec.latestResources,
			})
			if admissionErr != nil || safetyChanged {
				return startAdmissionFailed(exec, admissionErr)
			}
			if !allowed {
				break
			}
			name := r.nextRunnerName(decision.PoolID, exec.now)
			resourceTier := r.resourceTier(decision.PoolID)
			registrationStartedAt := time.Now()
			jit, jitErr := RetryValue(ctx, r.backoffPolicy(), scaleset.Retryable, func(callCtx context.Context) (scaleset.JITConfig, error) {
				return r.deps.ScaleSets.CreateJITConfig(callCtx, identity, name)
			})
			r.deps.Telemetry.WorkerRegistered(ctx, decision.PoolID, resourceTier, time.Since(registrationStartedAt), telemetry.ClassifyWorkerStart(jitErr, false))
			if jitErr != nil {
				exec.record("jit-config-error", safeScaleSetMessage("create JIT configuration", jitErr), decision.PoolID, scaleset.Retryable(jitErr), jitErr)
				break
			}
			allowed, safetyChanged, admissionErr = r.freshStartAllowed(ctx, startAdmissionCheck{
				poolID:          decision.PoolID,
				baseline:        exec.baseline,
				batch:           batch,
				reservedMemory:  *exec.reservedMemory,
				latestResources: exec.latestResources,
			})
			if admissionErr != nil || safetyChanged || !allowed {
				cleanupContext, cleanupCancel := context.WithTimeout(context.WithoutCancel(ctx), r.config.GitHub.RequestTimeout.Duration)
				cleanupErr := r.deregisterRunner(cleanupContext, decision.PoolID, jit.RunnerID())
				cleanupCancel()
				if cleanupErr != nil {
					r.writeLog(ctx, LogEvent{At: time.Now().UTC(), Code: "unused-jit-runner-cleanup-error", Message: safeScaleSetMessage("deregister unused JIT runner", cleanupErr), PoolID: decision.PoolID})
				}
				if admissionErr != nil || safetyChanged {
					return startAdmissionFailed(exec, admissionErr)
				}
				break
			}
			startedWorker, startErr := r.deps.Workers.Start(ctx, StartWorkerRequest{
				PoolID: decision.PoolID, Name: name, ResourceTier: resourceTier, JITConfig: jit, Limits: limits,
				SeccompProfile: r.config.SeccompProfileForTarget(decision.PoolID),
			})
			if startErr != nil {
				exec.record("worker-start-error", "one-job worker start failed; inventory will reconcile before retry", decision.PoolID, true, startErr)
				if !RunnerStartMayBeActive(startErr) {
					cleanupContext, cleanupCancel := context.WithTimeout(context.WithoutCancel(ctx), r.config.GitHub.RequestTimeout.Duration)
					cleanupErr := r.deregisterRunner(cleanupContext, decision.PoolID, jit.RunnerID())
					cleanupCancel()
					if cleanupErr != nil {
						exec.record("failed-start-runner-cleanup-error", safeScaleSetMessage("deregister runner after pre-start failure", cleanupErr), decision.PoolID, scaleset.Retryable(cleanupErr), cleanupErr)
					}
				}
				break
			}
			batch.workers = append(batch.workers, startedWorker)
			*exec.reservedMemory = saturatingAddUint64(*exec.reservedMemory, uint64(limits.Memory))
		}
	}
	return nil
}

func (r *Reconciler) loadFreshSafetyInputs(ctx context.Context, baseline startAdmissionBaseline) (model.DesiredState, model.PowerSnapshot, bool, error) {
	desired, err := r.deps.State.LoadDesired(ctx)
	if errors.Is(err, statepkg.ErrNotFound) {
		desired = model.DesiredState{SchemaVersion: 1, Mode: model.ModeDisabled}
		err = nil
	}
	if err != nil {
		return model.DesiredState{}, model.PowerSnapshot{}, true, err
	}
	if r.ShuttingDown() {
		desired.Mode = model.ModeDisabled
		desired.TemporaryCapacityOverride = nil
	}
	if !sameAdmissionIntent(baseline.desired, desired) {
		return model.DesiredState{}, model.PowerSnapshot{}, true, nil
	}
	power, err := r.deps.Power.Snapshot(ctx)
	if err != nil {
		if !baseline.newWorkBlocked {
			return model.DesiredState{}, model.PowerSnapshot{}, true, err
		}
		power = model.PowerSnapshot{}
	}
	if r.config.Power.Policy == config.PowerACOnly && power.ACConnected != baseline.power.ACConnected {
		return model.DesiredState{}, model.PowerSnapshot{}, true, nil
	}
	return desired, power, false, nil
}

func (r *Reconciler) freshStartAllowed(
	ctx context.Context,
	check startAdmissionCheck,
) (allowed bool, safetyChanged bool, err error) {
	desired, power, changed, err := r.loadFreshSafetyInputs(ctx, check.baseline)
	if err != nil || changed {
		return false, true, err
	}
	resources, err := r.deps.Resources.Snapshot(ctx)
	if err != nil {
		return false, true, err
	}
	if check.latestResources != nil {
		*check.latestResources = resources
	}
	if r.config.Resources.WorkerMemoryBudget == 0 {
		resources.AvailableMemoryBytes = availableAfterMemoryReservation(resources.AvailableMemoryBytes, check.reservedMemory)
	}

	now := time.Now().UTC()
	input := PlanInput{
		Config: r.config, Desired: desired, Previous: check.baseline.previous, Pools: check.baseline.pools,
		Workers: check.batch.workers, Resources: resources, Power: power, Desktop: check.batch.desktop,
		EngineMemoryTotalBytes: r.engineMemoryTotal, InputIdle: r.inputIdle, NewWorkBlocked: check.baseline.newWorkBlocked, RetirementBlocked: check.baseline.retirementBlocked, Now: now,
	}
	if plansStart(BuildPlan(input), check.poolID) {
		return true, false, nil
	}
	if check.reservedMemory > 0 || r.finalAdmissionAttempt || (resources == check.baseline.resources && check.batch.desktop == check.baseline.desktop) {
		return false, false, nil
	}
	input.Resources, input.Desktop = check.baseline.resources, check.baseline.desktop
	return false, plansStart(BuildPlan(input), check.poolID), nil
}

func plansStart(plan Plan, poolID string) bool {
	for _, decision := range plan.Start {
		if decision.PoolID == poolID && decision.Count > 0 {
			return true
		}
	}
	return false
}

func saturatingAddUint64(left, right uint64) uint64 {
	if ^uint64(0)-left < right {
		return ^uint64(0)
	}
	return left + right
}

func availableAfterMemoryReservation(available, reserved uint64) uint64 {
	if reserved >= available {
		return 0
	}
	return available - reserved
}

// ObservedPersistTimeout bounds a single detached observed-state write. It is
// deliberately longer than diagnosticLogWriteTimeout: this write must first
// acquire the very state lock whose contention is the failure being recorded,
// where a log write contends with nothing.
const ObservedPersistTimeout = 5 * time.Second

// StepDetachedPersistDrain bounds the total time one cancelled Step can spend
// finishing detached observed-state writes while it still holds stepMu.
// internal/app's reconcileStepDrainGrace budgets it, because these writes
// ignore cycle cancellation by design and so keep running after the watchdog
// cancels; a grace that did not cover them would declare the Step abandoned
// for completing writes that were going to return at their own deadlines.
//
// Three such writes can run in series on one Step's unwind, and each takes the
// state lock, so a wedged lock costs every one of them its full bound:
//
//   - step's pre-poll checkpoint, written when any pool is ready;
//   - one cadence checkpoint -- watchPollCadence returns at its next ctx.Done()
//     select, so at most one write survives cancellation, and step joins that
//     goroutine on pollWatchDone before it continues, making the write serial
//     with the two around it rather than concurrent;
//   - step's closing observed-state write.
//
// A new detached persist call site therefore has to raise this count.
const StepDetachedPersistDrain = 3 * ObservedPersistTimeout

func (r *Reconciler) persistObserved(ctx context.Context, observed model.ObservedState) error {
	return r.saveObservation(ctx, observed, true)
}

func (r *Reconciler) saveObservation(ctx context.Context, observed model.ObservedState, closing bool) error {
	r.lastResourceGate, r.lastPowerGate = observed.ResourceGate, observed.PowerGate
	if r.savedGatesUnread {
		r.heartbeat.Store(observed.HeartbeatAt.UnixNano())
		return nil
	}
	persistContext, cancel := context.WithTimeout(context.WithoutCancel(ctx), ObservedPersistTimeout)
	defer cancel()
	err := r.deps.State.SaveObserved(persistContext, observed)
	if err != nil {
		if !closing || persistContext.Err() != nil {
			return err
		}
		if retryErr := r.deps.State.SaveObserved(persistContext, observed); retryErr != nil {
			return errors.Join(err, retryErr)
		}
		r.writeLog(persistContext, LogEvent{
			At: time.Now().UTC(), Code: "observed-save-recovered", Message: "closing observation saved on retry",
		})
	}
	r.heartbeat.Store(observed.HeartbeatAt.UnixNano())
	return nil
}

func (r *Reconciler) persistPollCheckpoint(ctx context.Context, observed model.ObservedState) error {
	if err := r.saveObservation(ctx, observed, false); err != nil {
		return err
	}
	pools := make([]telemetry.CapacityCheckpointPool, 0, len(observed.Pools))
	for _, pool := range observed.Pools {
		acknowledgementAgeValid := !pool.UpdatedAt.IsZero() && !observed.HeartbeatAt.Before(pool.UpdatedAt)
		pools = append(pools, telemetry.CapacityCheckpointPool{
			ID: pool.ID, CapacityAcknowledged: pool.CapacityAcknowledged,
			AcknowledgementPendingAge: observed.HeartbeatAt.Sub(pool.UpdatedAt), AcknowledgementPendingAgeValid: acknowledgementAgeValid,
		})
	}
	r.deps.Telemetry.RecordCapacityCheckpoint(ctx, observed.HeartbeatAt, pools)
	return nil
}

const diagnosticLogWriteTimeout = 2 * time.Second

const (
	capStateUnknown int32 = iota
	capStateReleased
	capStateEngaged
)

func capStateOf(active bool) int32 {
	if active {
		return capStateEngaged
	}
	return capStateReleased
}

func (r *Reconciler) noteInteractiveCap(ctx context.Context, input PlanInput, now time.Time) {
	active := interactiveCapActive(input)
	if r.capLogged.Swap(capStateOf(active)) == capStateOf(active) {
		return
	}
	code, state := "interactive-cap-deactivated", "released"
	if active {
		code, state = "interactive-cap-activated", "engaged"
	}
	idle := "unknown"
	if input.InputIdle != nil {
		idle = fmt.Sprintf("%.0fs", input.InputIdle.Seconds())
	}
	r.writeLog(ctx, LogEvent{At: now, Code: code, Message: fmt.Sprintf("interactive worker cap %s; input idle %s", state, idle)})
}

const (
	gateStateUnknown int32 = iota
	gateStateClear
	gateStateCPU
	gateStateInvalidObservation
	gateStateBlockedUnspecified
)

func gateStateOf(gate model.ResourceGateState) int32 {
	switch {
	case !gate.Blocked:
		return gateStateClear
	case gate.Reason == model.ResourceGateReasonCPU:
		return gateStateCPU
	case gate.Reason == model.ResourceGateReasonInvalidObservation:
		return gateStateInvalidObservation
	default:
		return gateStateBlockedUnspecified
	}
}

func (r *Reconciler) noteResourceGate(ctx context.Context, gate model.ResourceGateState, resources model.ResourceSnapshot, now time.Time) {
	state := gateStateOf(gate)
	if r.gateLogged.Swap(state) == state {
		return
	}
	code, message := "resource-gate-cleared", "resource gate cleared; listener capacity is planned normally again"
	if gate.Blocked {
		code, message = "resource-gate-blocked", "resource gate blocked new listener capacity; jobs already assigned are still started"
	}
	policy := r.config.Resources
	fields := &ResourceGateLogFields{
		Reason: string(gate.Reason), HighCPUSince: gate.HighCPUSince,
		AvailableMemoryBytes: resources.AvailableMemoryBytes, TotalMemoryBytes: resources.TotalMemoryBytes,
		CPUBlockPercent: policy.CPUBlockPercent, CPUResumePercent: policy.CPUResumePercent,
		CPUObservationWindowSeconds:   policy.CPUObservationWindow.Seconds(),
		CPUHysteresisWindowSeconds:    policy.CPUHysteresisWindow.Seconds(),
		MinimumAvailableMemoryPercent: policy.MinimumAvailableMemoryPct,
	}
	if cpu := resources.CPUUtilizationPercent; !math.IsNaN(cpu) && !math.IsInf(cpu, 0) {
		fields.CPUPercent = &cpu
	}
	if resources.TotalMemoryBytes > 0 {
		percent := float64(resources.AvailableMemoryBytes) / float64(resources.TotalMemoryBytes) * 100
		fields.AvailableMemoryPercent = &percent
	}
	r.writeLog(ctx, LogEvent{At: now, Code: code, Message: message, ResourceGate: fields})
}

func (r *Reconciler) writeLog(ctx context.Context, event LogEvent) {
	writeContext, cancel := context.WithTimeout(context.WithoutCancel(ctx), diagnosticLogWriteTimeout)
	defer cancel()
	_ = r.deps.Logs.Write(writeContext, event)
}

func sameAdmissionIntent(left, right model.DesiredState) bool {
	if left.SchemaVersion != right.SchemaVersion || left.Mode != right.Mode {
		return false
	}
	if left.TemporaryCapacityOverride == nil || right.TemporaryCapacityOverride == nil {
		return left.TemporaryCapacityOverride == nil && right.TemporaryCapacityOverride == nil
	}
	return *left.TemporaryCapacityOverride == *right.TemporaryCapacityOverride
}

func superseded(ctx context.Context) bool {
	return errors.Is(context.Cause(ctx), errReconcileInputsChanged)
}

func pollSuperseded(err error) bool {
	return errors.Is(err, context.Canceled)
}

func safeScaleSetMessage(operation string, err error) string {
	if typed, ok := errors.AsType[*scaleset.Error](err); ok {
		if typed.StatusCode > 0 {
			return fmt.Sprintf("scale-set %s failed (%s, HTTP %d)", operation, typed.Kind, typed.StatusCode)
		}
		return fmt.Sprintf("scale-set %s failed (%s)", operation, typed.Kind)
	}
	return fmt.Sprintf("scale-set %s failed", operation)
}

func findPool(pools []PoolSnapshot, id string) PoolSnapshot {
	for _, pool := range pools {
		if pool.TargetID == id {
			return pool
		}
	}
	return PoolSnapshot{TargetID: id}
}

func containsActiveWorker(workers []model.Worker) bool {
	for _, worker := range workers {
		if worker.Active() {
			return true
		}
	}
	return false
}

func gamingTeardownConfirmed(targets []config.Target, pools []PoolSnapshot, acknowledged map[string]bool, confirmations map[string]int) bool {
	for _, target := range targets {
		if !acknowledged[target.ID] || (confirmations[target.ID] < 2 && findPool(pools, target.ID).TotalAssignedJobs == 0) {
			return false
		}
	}
	return true
}

func mayHaveManagedWorkers(desktop model.DesktopStatus, statusKnown bool) bool {
	return !statusKnown || desktop.DesktopRunning || desktop.EngineReachable
}

func (r *Reconciler) listWorkerSnapshot(ctx context.Context) ([]model.Worker, error) {
	if lister, ok := r.deps.Workers.(WorkerInventoryLister); ok {
		return lister.ListSnapshot(ctx)
	}
	return r.deps.Workers.List(ctx)
}

func (r *Reconciler) enrichWorkerJobs(ctx context.Context, workers []model.Worker) ([]model.Worker, error) {
	result := append([]model.Worker(nil), workers...)
	if len(result) == 0 {
		return result, nil
	}
	catalog, err := r.deps.Jobs.Load(ctx)
	if err != nil && !errors.Is(err, jobindex.ErrNotFound) {
		return nil, err
	}
	for index := range result {
		if jobID, found := catalog.ActiveJob(result[index].PoolID, result[index].Name); found {
			result[index].JobID = jobID
			result[index].State = model.WorkerBusy
		}
		if _, unregistered := r.unregisteredAwaitingRemoval[result[index].ID]; unregistered && result[index].State == model.WorkerIdle {
			result[index].State = model.WorkerUnregistered
		}
	}
	return result, nil
}
