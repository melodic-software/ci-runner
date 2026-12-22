package controller

import (
	"bytes"
	"encoding/json"
	"fmt"
	"maps"
	"testing"
	"time"

	"github.com/melodic-software/ci-runner/internal/config"
	"github.com/melodic-software/ci-runner/internal/model"
)

func TestDesiredFormulaAndStartCount(t *testing.T) {
	t.Parallel()
	input := healthyInput()
	input.Pools[0].TotalAssignedJobs = 2
	plan := BuildPlan(input)
	if got := plan.DesiredWorkers["org"]; got != 3 {
		t.Fatalf("desired workers = %d, want min(3, 2+1)=3", got)
	}
	if got := plan.AdvertisedCapacity["org"]; got != 3 {
		t.Fatalf("advertised capacity = %d, want 3", got)
	}
	if len(plan.Start) != 1 || plan.Start[0] != (StartDecision{PoolID: "org", Count: 3}) {
		t.Fatalf("start = %#v", plan.Start)
	}
}

func TestIdlePoolAdvertisesFullServiceCapacityWithoutPrestartingBacklogWorkers(t *testing.T) {
	t.Parallel()
	input := healthyInput()

	plan := BuildPlan(input)

	if plan.DesiredWorkers["org"] != 1 || totalStarts(plan.Start) != 1 {
		t.Fatalf("desired=%d starts=%#v, want only one warm worker", plan.DesiredWorkers["org"], plan.Start)
	}
	if plan.AdvertisedCapacity["org"] != 3 {
		t.Fatalf("advertised capacity=%d, want resource-bounded target maximum 3", plan.AdvertisedCapacity["org"])
	}
}

func TestScaleToZeroPoolAdvertisesServiceCapacityWithoutPrestartingWorkers(t *testing.T) {
	t.Parallel()
	input := healthyInput()
	input.Config.GitHub.Targets[0].WarmIdle = 0

	plan := BuildPlan(input)

	if plan.DesiredWorkers["org"] != 0 || len(plan.Start) != 0 {
		t.Fatalf("desired=%d starts=%#v, want scale-to-zero inventory", plan.DesiredWorkers["org"], plan.Start)
	}
	if plan.AdvertisedCapacity["org"] != 3 {
		t.Fatalf("advertised capacity=%d, want jobs admitted up to target maximum 3", plan.AdvertisedCapacity["org"])
	}
}

func TestAdvertisedServiceCapacityRemainsMemoryBounded(t *testing.T) {
	t.Parallel()
	input := healthyInput()
	input.Config.Resources.MaximumConcurrentWorkers = 6
	input.Config.GitHub.Targets[0].MaxCapacity = 6
	input.Resources.AvailableMemoryBytes = 40 << 30

	plan := BuildPlan(input)

	if plan.DesiredWorkers["org"] != 1 || totalStarts(plan.Start) != 1 {
		t.Fatalf("desired=%d starts=%#v, want only one warm worker", plan.DesiredWorkers["org"], plan.Start)
	}
	if plan.AdvertisedCapacity["org"] != 2 {
		t.Fatalf("advertised capacity=%d, want two slots before the upward memory margin", plan.AdvertisedCapacity["org"])
	}
}

func TestAdvertisedCapacityUsesMemorySchmittTriggerAtEverySlotBoundary(t *testing.T) {
	t.Parallel()
	const (
		gibibyte    = uint64(1 << 30)
		memoryFloor = 16 * gibibyte
	)
	tests := []struct {
		name             string
		previousCapacity int
		headroomBytes    uint64
		wantCapacity     int
	}{
		{name: "zero to one waits below upper boundary", headroomBytes: 10*gibibyte - 1, wantCapacity: 0},
		{name: "zero to one grows at upper boundary", headroomBytes: 10 * gibibyte, wantCapacity: 1},
		{name: "existing slot holds at lower boundary", previousCapacity: 1, headroomBytes: 8 * gibibyte, wantCapacity: 1},
		{name: "existing slot drops below lower boundary", previousCapacity: 1, headroomBytes: 8*gibibyte - 1, wantCapacity: 0},
		{name: "multi-slot decrease is immediate", previousCapacity: 3, headroomBytes: 16*gibibyte - 1, wantCapacity: 1},
		{name: "second slot waits for its upper boundary", previousCapacity: 1, headroomBytes: 18*gibibyte - 1, wantCapacity: 1},
		{name: "second slot grows at its upper boundary", previousCapacity: 1, headroomBytes: 18 * gibibyte, wantCapacity: 2},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			t.Parallel()
			input := healthyInput()
			input.Config.GitHub.Targets[0].WarmIdle = 0
			input.Resources.AvailableMemoryBytes = memoryFloor + test.headroomBytes
			input.Previous.Pools = []model.PoolObservation{{
				ID: "org", MaxCapacity: test.previousCapacity, CapacityAcknowledged: true,
			}}

			plan := BuildPlan(input)

			if got := plan.AdvertisedCapacity["org"]; got != test.wantCapacity {
				t.Fatalf("advertised capacity = %d, want %d", got, test.wantCapacity)
			}
		})
	}
}

func TestAdvertisedCapacityMarginUsesTargetEffectiveWorkerMemory(t *testing.T) {
	t.Parallel()
	const gibibyte = uint64(1 << 30)
	workerMemory := config.ByteSize(4 * gibibyte)
	input := healthyInput()
	input.Config.GitHub.Targets[0].WarmIdle = 0
	input.Config.GitHub.Targets[0].Resources.Worker = &config.WorkerOverrides{Memory: &workerMemory}
	input.Resources.AvailableMemoryBytes = 16*gibibyte + 5*gibibyte - 1

	below := BuildPlan(input)
	if got := below.AdvertisedCapacity["org"]; got != 0 {
		t.Fatalf("capacity below profile-specific upper boundary = %d, want 0", got)
	}

	input.Resources.AvailableMemoryBytes++
	atBoundary := BuildPlan(input)
	if got := atBoundary.AdvertisedCapacity["org"]; got != 1 {
		t.Fatalf("capacity at profile-specific upper boundary = %d, want 1", got)
	}
}

func TestAdvertisedCapacityPendingHysteresisPreservesImmediateMultiSlotDecrease(t *testing.T) {
	t.Parallel()
	const gibibyte = uint64(1 << 30)
	input := healthyInput()
	input.Config.GitHub.Targets[0].WarmIdle = 0
	input.Previous.Pools = []model.PoolObservation{{
		ID: "org", MaxCapacity: 0, CapacityAcknowledged: false,
	}}
	input.CapacityHysteresis = map[string]int{"org": 3}
	input.Resources.AvailableMemoryBytes = 16*gibibyte + 2*8*gibibyte - 1

	plan := BuildPlan(input)

	if got := plan.AdvertisedCapacity["org"]; got != 1 {
		t.Fatalf("capacity after pending multi-slot withdrawal = %d, want 1", got)
	}
}

func TestGlobalCapacityReservesAssignmentsAcrossPoolsBeforeWarmIdle(t *testing.T) {
	t.Parallel()
	input := healthyInput()
	input.Config.Resources.MaximumConcurrentWorkers = 2
	input.Config.GitHub.Targets = append(input.Config.GitHub.Targets,
		config.Target{ID: "personal", MaxCapacity: 2, WarmIdle: 1, Priority: 10},
	)
	input.Pools[0].TotalAssignedJobs = 1
	input.Pools = append(input.Pools, PoolSnapshot{TargetID: "personal", TotalAssignedJobs: 1, Ready: true})
	plan := BuildPlan(input)
	if got := plan.DesiredWorkers["org"]; got != 1 {
		t.Fatalf("org desired = %d, want its assigned worker without optional warm idle", got)
	}
	if got := plan.DesiredWorkers["personal"]; got != 1 {
		t.Fatalf("personal desired = %d, want its assignment reserved before priority", got)
	}
	if totalStarts(plan.Start) != 2 {
		t.Fatalf("starts = %#v", plan.Start)
	}
}

func TestAdvertisedMultiPoolCombinationRemainsGloballyServiceable(t *testing.T) {
	t.Parallel()
	input := healthyInput()
	input.Config.GitHub.Targets = append(input.Config.GitHub.Targets,
		config.Target{ID: "personal", MaxCapacity: 3, WarmIdle: 1, Priority: 10},
	)
	input.Pools = append(input.Pools, PoolSnapshot{TargetID: "personal", Ready: true})

	idle := BuildPlan(input)
	if idle.DesiredWorkers["org"] != 1 || idle.DesiredWorkers["personal"] != 1 ||
		idle.AdvertisedCapacity["org"] != 2 || idle.AdvertisedCapacity["personal"] != 1 {
		t.Fatalf("idle allocation = desired %#v capacity %#v, want warm 1/1 and advertised 2/1", idle.DesiredWorkers, idle.AdvertisedCapacity)
	}

	input.Pools[0].TotalAssignedJobs = 2
	input.Pools[1].TotalAssignedJobs = 1
	assigned := BuildPlan(input)
	if assigned.DesiredWorkers["org"] != 2 || assigned.DesiredWorkers["personal"] != 1 {
		t.Fatalf("assigned desired = %#v, want every advertised obligation serviceable", assigned.DesiredWorkers)
	}
	if assigned.AdvertisedCapacity["org"] != 2 || assigned.AdvertisedCapacity["personal"] != 1 || totalStarts(assigned.Start) != 3 {
		t.Fatalf("assigned plan = starts %#v capacity %#v", assigned.Start, assigned.AdvertisedCapacity)
	}

	input.Pools[0].TotalAssignedJobs = 1
	input.Pools[1].TotalAssignedJobs = 2
	reversed := BuildPlan(input)
	if reversed.DesiredWorkers["org"] != 1 || reversed.DesiredWorkers["personal"] != 2 || totalStarts(reversed.Start) != 3 {
		t.Fatalf("reversed assigned plan = desired %#v starts %#v", reversed.DesiredWorkers, reversed.Start)
	}
}

func TestMultiPoolAssignmentsRemainReservedWhileResourceGateAdvertisesZero(t *testing.T) {
	t.Parallel()
	input := healthyInput()
	input.Config.GitHub.Targets = append(input.Config.GitHub.Targets,
		config.Target{ID: "personal", MaxCapacity: 3, WarmIdle: 1, Priority: 10},
	)
	input.Pools[0].TotalAssignedJobs = 2
	input.Pools[0].DrainServiceCapacity = 2
	input.Pools = append(input.Pools, PoolSnapshot{TargetID: "personal", TotalAssignedJobs: 1, DrainServiceCapacity: 1, Ready: true})
	input.Resources = model.ResourceSnapshot{}

	plan := BuildPlan(input)
	if plan.AdvertisedCapacity["org"] != 0 || plan.AdvertisedCapacity["personal"] != 0 {
		t.Fatalf("resource gate reopened capacity: %#v", plan.AdvertisedCapacity)
	}
	if plan.DesiredWorkers["org"] != 2 || plan.DesiredWorkers["personal"] != 1 || totalStarts(plan.Start) != 3 {
		t.Fatalf("resource gate stranded assignments: desired %#v starts %#v", plan.DesiredWorkers, plan.Start)
	}
}

func TestResourceGatedAssignmentsHonorTemporaryCapacityOverride(t *testing.T) {
	t.Parallel()
	input := healthyInput()
	one := 1
	input.Desired.TemporaryCapacityOverride = &one
	input.Pools[0].TotalAssignedJobs = 3
	input.Pools[0].DrainServiceCapacity = 3
	input.Resources = model.ResourceSnapshot{}

	plan := BuildPlan(input)
	if plan.Phase != model.PhaseResourceConstrained {
		t.Fatalf("phase = %s, want resource constrained", plan.Phase)
	}
	if got := totalStarts(plan.Start); got != 1 {
		t.Fatalf("starts = %d, want the override 1 over static cap 3", got)
	}
}

func TestOutstandingAssignmentsCountBusyWorkersAgainstServiceLimits(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name                                 string
		maximum, drain, assigned, wantStarts int
	}{
		{"pool full", 1, 3, 2, 0},
		{"last acknowledged capacity full", 3, 1, 2, 0},
		{"one slot remains", 2, 2, 3, 1},
		{"all work fits", 2, 2, 2, 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			input := healthyInput()
			input.Desired.Mode = model.ModeDisabled
			input.Config.GitHub.Targets[0].MaxCapacity = tc.maximum
			input.Pools[0].DrainServiceCapacity = tc.drain
			input.Pools[0].TotalAssignedJobs = tc.assigned
			input.Workers = []model.Worker{{ID: "active", PoolID: "org", State: model.WorkerBusy}}

			plan := BuildPlan(input)
			assertNotRemoved(t, plan.Remove, "active")
			if totalStarts(plan.Start) != tc.wantStarts || plan.DesiredWorkers["org"] != 1+tc.wantStarts || plan.AdvertisedCapacity["org"] != 0 {
				t.Fatalf("starts=%v desired=%v advertised=%v", plan.Start, plan.DesiredWorkers, plan.AdvertisedCapacity)
			}
			if hasProblem(plan.Problems, "assigned-job-capacity-unavailable", "org") != (tc.assigned > 1+tc.wantStarts) {
				t.Fatalf("unexpected assignment diagnostics: %v", plan.Problems)
			}
		})
	}
}

func TestAssignmentReservationNeverExceedsPoolMaximum(t *testing.T) {
	t.Parallel()
	input := healthyInput()
	input.Pools[0].TotalAssignedJobs = 5

	plan := BuildPlan(input)

	if plan.DesiredWorkers["org"] != 3 || totalStarts(plan.Start) != 3 {
		t.Fatalf("over-cap assignment reservation = desired %d starts %#v, want pool maximum 3", plan.DesiredWorkers["org"], plan.Start)
	}
	if plan.AdvertisedCapacity["org"] != 0 {
		t.Fatalf("over-cap assignment reopened listener capacity: %#v", plan.AdvertisedCapacity)
	}
	if plan.Phase != model.PhaseDegraded || !hasProblem(plan.Problems, "assigned-job-count-exceeds-pool-cap", "org") {
		t.Fatalf("over-cap assignment was not explicit and degraded: phase=%s problems=%#v", plan.Phase, plan.Problems)
	}
}

func TestOverCapPoolCannotConsumeAnotherPoolsAssignmentReservation(t *testing.T) {
	t.Parallel()
	input := healthyInput()
	input.Config.GitHub.Targets[0].MaxCapacity = 2
	input.Config.GitHub.Targets = append(input.Config.GitHub.Targets,
		config.Target{ID: "personal", MaxCapacity: 2, WarmIdle: 1, Priority: 10},
	)
	input.Pools[0].TotalAssignedJobs = 5
	input.Pools = append(input.Pools, PoolSnapshot{TargetID: "personal", TotalAssignedJobs: 1, Ready: true})

	plan := BuildPlan(input)

	if plan.DesiredWorkers["org"] != 2 || plan.DesiredWorkers["personal"] != 1 || totalStarts(plan.Start) != 3 {
		t.Fatalf("cross-pool over-cap reservation = desired %#v starts %#v, want capped 2 plus assigned 1", plan.DesiredWorkers, plan.Start)
	}
	if plan.AdvertisedCapacity["org"] != 0 || plan.AdvertisedCapacity["personal"] != 1 {
		t.Fatalf("cross-pool over-cap capacities = %#v, want offending pool zero and healthy pool one", plan.AdvertisedCapacity)
	}
	if !hasProblem(plan.Problems, "assigned-job-count-exceeds-pool-cap", "org") {
		t.Fatalf("cross-pool excess assignment problem missing: %#v", plan.Problems)
	}
}

func TestBusyWorkersAbovePoolMaximumArePreservedWithoutAdditionalStarts(t *testing.T) {
	t.Parallel()
	input := healthyInput()
	input.Config.GitHub.Targets[0].MaxCapacity = 2
	input.Pools[0].TotalAssignedJobs = 4
	input.Workers = []model.Worker{
		{ID: "busy-1", PoolID: "org", State: model.WorkerBusy},
		{ID: "busy-2", PoolID: "org", State: model.WorkerBusy},
		{ID: "busy-3", PoolID: "org", State: model.WorkerBusy},
	}

	plan := BuildPlan(input)

	if plan.DesiredWorkers["org"] != 3 || len(plan.Start) != 0 || plan.AdvertisedCapacity["org"] != 0 {
		t.Fatalf("busy over-cap preservation = desired %d starts %#v capacity %d", plan.DesiredWorkers["org"], plan.Start, plan.AdvertisedCapacity["org"])
	}
	assertNotRemoved(t, plan.Remove, "busy-1", "busy-2", "busy-3")
}

func TestDisabledDrainNeverRemovesBusyWorker(t *testing.T) {
	t.Parallel()
	input := healthyInput()
	input.Desired.Mode = model.ModeDisabled
	input.Workers = []model.Worker{
		{ID: "busy", PoolID: "org", State: model.WorkerBusy, JobID: "job-1"},
		{ID: "idle", PoolID: "org", State: model.WorkerIdle},
		{ID: "starting", PoolID: "org", State: model.WorkerStarting},
		{ID: "unregistered", PoolID: "org", State: model.WorkerUnregistered},
	}
	plan := BuildPlan(input)
	if plan.Phase != model.PhaseDraining {
		t.Fatalf("phase = %s", plan.Phase)
	}
	assertRemoved(t, plan.Remove, "idle", "starting", "unregistered")
	assertNotRemoved(t, plan.Remove, "busy")
	if plan.AdvertisedCapacity["org"] != 0 {
		t.Fatal("drain did not advertise zero")
	}
}

func TestGamingPlansUnregisteredWorkerRemoval(t *testing.T) {
	t.Parallel()
	input := healthyInput()
	input.Desired.Mode = model.ModeGaming
	input.Desktop.RunningWSLCount = 1
	input.Workers = []model.Worker{{ID: "unregistered", PoolID: "org", State: model.WorkerUnregistered}}

	plan := BuildPlan(input)
	assertRemoved(t, plan.Remove, "unregistered")
	if !plan.StopDesktop || !plan.ShutdownWSL {
		t.Fatalf("gaming cleanup did not proceed after planning unusable worker removal: %#v", plan)
	}
}

func TestGamingWaitsForBusyWorkBeforeDesktopShutdown(t *testing.T) {
	t.Parallel()
	input := healthyInput()
	input.Desired.Mode = model.ModeGaming
	input.Desktop.RunningWSLCount = 2
	input.Workers = []model.Worker{{ID: "busy", PoolID: "org", State: model.WorkerBusy}}
	plan := BuildPlan(input)
	if plan.StopDesktop || plan.ShutdownWSL {
		t.Fatalf("gaming shutdown started while work is busy: %#v", plan)
	}
	if plan.Phase != model.PhaseDraining {
		t.Fatalf("phase = %s", plan.Phase)
	}

	input.Workers = nil
	plan = BuildPlan(input)
	if !plan.StopDesktop || !plan.ShutdownWSL {
		t.Fatalf("gaming actions = stop:%v wsl:%v", plan.StopDesktop, plan.ShutdownWSL)
	}
	input.Desktop = model.DesktopStatus{}
	plan = BuildPlan(input)
	if plan.Phase != model.PhaseGaming {
		t.Fatalf("verified gaming phase = %s", plan.Phase)
	}
}

func TestGamingNeverStartsDesktopOrWorkersForUncoveredAssignments(t *testing.T) {
	t.Parallel()
	input := healthyInput()
	input.Desired.Mode = model.ModeGaming
	input.Pools[0].TotalAssignedJobs = 2
	input.Pools[0].DrainServiceCapacity = 3

	input.Desktop = model.DesktopStatus{}
	plan := BuildPlan(input)
	if len(plan.Start) != 0 || plan.StartDesktop {
		t.Fatalf("gaming planned starts %#v, startDesktop %v", plan.Start, plan.StartDesktop)
	}
	if plan.Phase != model.PhaseGaming || plan.DesiredWorkers["org"] != 0 {
		t.Fatalf("stopped host phase = %s desired = %#v, want gaming with no workers", plan.Phase, plan.DesiredWorkers)
	}
	if !plan.GamingDeferredAssignments["org"] || len(plan.Problems) != 0 {
		t.Fatalf("deferred assignment = %#v problems = %#v, want flagged without a problem", plan.GamingDeferredAssignments, plan.Problems)
	}

	input.Desktop = model.DesktopStatus{DesktopRunning: true, EngineReachable: true, RunningWSLCount: 1}
	plan = BuildPlan(input)
	if len(plan.Start) != 0 || !plan.StopDesktop || !plan.ShutdownWSL || plan.QuiesceReason != model.QuiesceReasonGamingHostTeardown {
		t.Fatalf("running host plan = %#v, want teardown without starts", plan)
	}
}

func TestGamingHoldsTeardownWhileAnExistingWorkerCanTakeAnAssignment(t *testing.T) {
	t.Parallel()
	input := healthyInput()
	input.Desired.Mode = model.ModeGaming
	input.Pools[0].TotalAssignedJobs = 2
	input.Pools[0].DrainServiceCapacity = 3
	input.Workers = []model.Worker{{ID: "idle", PoolID: "org", State: model.WorkerIdle}}

	plan := BuildPlan(input)
	if len(plan.Start) != 0 || plan.StartDesktop || plan.StopDesktop || plan.ShutdownWSL {
		t.Fatalf("plan = %#v, want hold without starts or teardown", plan)
	}
	assertNotRemoved(t, plan.Remove, "idle")
	if plan.Phase != model.PhaseDraining || plan.QuiesceReason != model.QuiesceReasonGamingActiveWork || plan.DesiredWorkers["org"] != 1 {
		t.Fatalf("phase = %s reason = %s desired = %#v", plan.Phase, plan.QuiesceReason, plan.DesiredWorkers)
	}
}

func TestACOnlySuspendsImmediatelyAndResumesAfterStableWindow(t *testing.T) {
	t.Parallel()
	input := healthyInput()
	input.Config.Power.Policy = config.PowerACOnly
	input.Config.Power.StableACWindow = config.Duration{Duration: 30 * time.Second}
	input.Power.ACConnected = false
	input.Workers = []model.Worker{
		{ID: "busy", PoolID: "org", State: model.WorkerBusy},
		{ID: "idle", PoolID: "org", State: model.WorkerIdle},
	}
	plan := BuildPlan(input)
	if plan.Phase != model.PhasePowerSuspended {
		t.Fatalf("phase = %s", plan.Phase)
	}
	if plan.AdvertisedCapacity["org"] != 0 {
		t.Fatalf("power-suspended capacity = %d, want fail-closed zero", plan.AdvertisedCapacity["org"])
	}
	assertRemoved(t, plan.Remove, "idle")
	assertNotRemoved(t, plan.Remove, "busy")

	input.Power.ACConnected = true
	input.Workers = nil
	input.Previous.PowerGate = plan.PowerGate
	plan = BuildPlan(input)
	if plan.Phase != model.PhasePowerSuspended {
		t.Fatalf("first AC observation resumed immediately: %s", plan.Phase)
	}
	input.Previous.PowerGate = plan.PowerGate
	input.Now = input.Now.Add(29 * time.Second)
	plan = BuildPlan(input)
	if plan.Phase != model.PhasePowerSuspended {
		t.Fatal("resumed before stable AC window")
	}
	input.Previous.PowerGate = plan.PowerGate
	input.Now = input.Now.Add(time.Second)
	plan = BuildPlan(input)
	if plan.Phase != model.PhaseReady {
		t.Fatalf("phase after stable AC = %s", plan.Phase)
	}
}

func TestCPUBlockAndResumeHysteresis(t *testing.T) {
	t.Parallel()
	input := healthyInput()
	input.Resources.CPUUtilizationPercent = 80
	plan := BuildPlan(input)
	if plan.Phase != model.PhaseReady {
		t.Fatalf("CPU blocked without observation window: %s", plan.Phase)
	}
	input.Previous.ResourceGate = plan.ResourceGate
	input.Now = input.Now.Add(60 * time.Second)
	plan = BuildPlan(input)
	if plan.Phase != model.PhaseResourceConstrained || !plan.ResourceGate.Blocked || plan.ResourceGate.Reason != model.ResourceGateReasonCPU {
		t.Fatalf("CPU did not block after observation window: %#v", plan.ResourceGate)
	}
	if plan.AdvertisedCapacity["org"] != 0 {
		t.Fatalf("resource-constrained capacity = %d, want fail-closed zero", plan.AdvertisedCapacity["org"])
	}

	input.Resources.CPUUtilizationPercent = 60
	input.Previous.ResourceGate = plan.ResourceGate
	plan = BuildPlan(input)
	if plan.Phase != model.PhaseResourceConstrained {
		t.Fatal("blocked gate resumed without hysteresis")
	}
	input.Previous.ResourceGate = plan.ResourceGate
	input.Now = input.Now.Add(59 * time.Second)
	plan = BuildPlan(input)
	if plan.Phase != model.PhaseResourceConstrained {
		t.Fatal("blocked gate resumed before hysteresis window")
	}
	input.Previous.ResourceGate = plan.ResourceGate
	input.Now = input.Now.Add(time.Second)
	plan = BuildPlan(input)
	if plan.Phase != model.PhaseReady || plan.ResourceGate != (model.ResourceGateState{}) {
		t.Fatalf("gate did not resume: %#v", plan.ResourceGate)
	}
}

func TestLegacyMemoryBlockedGateClearsImmediatelyOnValidLowCPU(t *testing.T) {
	t.Parallel()
	input := healthyInput()
	input.Previous.ResourceGate = model.ResourceGateState{Blocked: true}
	input.Resources.AvailableMemoryBytes = 20 << 30
	input.Workers = []model.Worker{{ID: "idle", PoolID: "org", State: model.WorkerIdle}}

	plan := BuildPlan(input)
	if plan.Phase != model.PhaseReady || plan.ResourceGate != (model.ResourceGateState{}) {
		t.Fatalf("legacy low-CPU resource gate was not cleared immediately: %#v", plan.ResourceGate)
	}
	if len(plan.Remove) != 0 || plan.AdvertisedCapacity["org"] != 1 {
		t.Fatalf("legacy memory block disturbed live capacity: %#v", plan)
	}
}

func TestLegacyBlockedGateMigratesToCPUAndRequiresResumeHysteresis(t *testing.T) {
	t.Parallel()
	input := healthyInput()
	input.Previous.ResourceGate = model.ResourceGateState{Blocked: true}
	input.Resources.CPUUtilizationPercent = 61

	plan := BuildPlan(input)
	if plan.Phase != model.PhaseResourceConstrained || plan.ResourceGate.Reason != model.ResourceGateReasonCPU || plan.ResourceGate.HealthySince != nil {
		t.Fatalf("legacy high-CPU gate migration = %#v", plan.ResourceGate)
	}

	input.Previous.ResourceGate = plan.ResourceGate
	input.Resources.CPUUtilizationPercent = 60
	plan = BuildPlan(input)
	if plan.Phase != model.PhaseResourceConstrained || plan.ResourceGate.HealthySince == nil {
		t.Fatalf("migrated CPU gate skipped resume hysteresis: %#v", plan.ResourceGate)
	}
	input.Previous.ResourceGate = plan.ResourceGate
	input.Now = input.Now.Add(60 * time.Second)
	plan = BuildPlan(input)
	if plan.Phase != model.PhaseReady || plan.ResourceGate != (model.ResourceGateState{}) {
		t.Fatalf("migrated CPU gate did not recover: %#v", plan.ResourceGate)
	}
}

func TestInvalidObservationGateReopensOnFirstValidReading(t *testing.T) {
	t.Parallel()
	input := healthyInput()
	input.Resources.TotalMemoryBytes = 0

	plan := BuildPlan(input)
	if plan.Phase != model.PhaseResourceConstrained || plan.ResourceGate.Reason != model.ResourceGateReasonInvalidObservation || plan.AdvertisedCapacity["org"] != 0 {
		t.Fatalf("invalid observation gate = %#v capacity=%v", plan.ResourceGate, plan.AdvertisedCapacity)
	}

	input.Previous.ResourceGate = plan.ResourceGate
	input.Resources = healthyInput().Resources
	input.Now = input.Now.Add(time.Second)
	plan = BuildPlan(input)
	if plan.Phase != model.PhaseReady || plan.ResourceGate != (model.ResourceGateState{}) || plan.AdvertisedCapacity["org"] != 3 {
		t.Fatalf("first valid reading did not reopen the gate: %#v capacity=%v", plan.ResourceGate, plan.AdvertisedCapacity)
	}
}

func TestInvalidReadingsDoNotShortenCPUClosure(t *testing.T) {
	t.Parallel()
	for _, invalidReadings := range []int{1, 3} {
		t.Run(fmt.Sprintf("%d invalid", invalidReadings), func(t *testing.T) {
			t.Parallel()
			input := healthyInput()
			healthySince := input.Now.Add(-59 * time.Second)
			input.Previous.ResourceGate = model.ResourceGateState{
				Blocked: true, Reason: model.ResourceGateReasonCPU, HealthySince: &healthySince,
			}
			valid := input.Resources
			advance := func(resources model.ResourceSnapshot, elapsed time.Duration) Plan {
				input.Resources = resources
				input.Now = input.Now.Add(elapsed)
				plan := BuildPlan(input)
				input.Previous.ResourceGate = plan.ResourceGate
				return plan
			}

			for range invalidReadings {
				if plan := advance(model.ResourceSnapshot{}, time.Second); plan.ResourceGate.Reason != model.ResourceGateReasonInvalidObservation {
					t.Fatalf("reason during an invalid reading = %q, want invalid-observation", plan.ResourceGate.Reason)
				}
			}
			for _, elapsed := range []time.Duration{time.Second, 59 * time.Second} {
				plan := advance(valid, elapsed)
				if plan.Phase != model.PhaseResourceConstrained || plan.ResourceGate.Reason != model.ResourceGateReasonCPU || plan.AdvertisedCapacity["org"] != 0 {
					t.Fatalf("CPU closure ended before its full recovery window: phase=%s gate=%#v", plan.Phase, plan.ResourceGate)
				}
			}
			if plan := advance(valid, time.Second); plan.Phase != model.PhaseReady || plan.ResourceGate != (model.ResourceGateState{}) {
				t.Fatalf("CPU closure outlived its recovery window: phase=%s gate=%#v", plan.Phase, plan.ResourceGate)
			}
		})
	}
}

func TestHighCPUAfterInvalidReadingUsesObservationWindow(t *testing.T) {
	t.Parallel()
	input := healthyInput()
	input.Resources = model.ResourceSnapshot{}
	input.Previous.ResourceGate = BuildPlan(input).ResourceGate
	input.Resources = healthyInput().Resources
	input.Resources.CPUUtilizationPercent = 90

	plan := BuildPlan(input)
	if plan.Phase != model.PhaseReady || plan.ResourceGate.Blocked {
		t.Fatalf("one high CPU sample after an invalid reading closed the gate: %#v", plan.ResourceGate)
	}
	input.Previous.ResourceGate = plan.ResourceGate
	input.Now = input.Now.Add(60 * time.Second)
	plan = BuildPlan(input)
	if plan.Phase != model.PhaseResourceConstrained || plan.ResourceGate.Reason != model.ResourceGateReasonCPU {
		t.Fatalf("sustained high CPU did not close the gate: %#v", plan.ResourceGate)
	}
}

func TestNewWorkBlockedPlanServesOnlyAssignedJobs(t *testing.T) {
	t.Parallel()
	for assigned, wantStarts := range []int{0, 1, 2} {
		t.Run(fmt.Sprintf("%d assigned", assigned), func(t *testing.T) {
			t.Parallel()
			input := healthyInput()
			input.NewWorkBlocked = true
			input.Pools[0].TotalAssignedJobs = assigned
			input.Pools[0].DrainServiceCapacity = 3

			plan := BuildPlan(input)
			if plan.AdvertisedCapacity["org"] != 0 || totalStarts(plan.Start) != wantStarts {
				t.Fatalf("capacity=%v starts=%#v, want zero capacity and %d starts", plan.AdvertisedCapacity, plan.Start, wantStarts)
			}
			if plan.Phase != model.PhaseDegraded || plan.ResourceGate.Blocked {
				t.Fatalf("phase=%s gate=%#v, want degraded with an open resource gate", plan.Phase, plan.ResourceGate)
			}
		})
	}
}

func TestNewWorkBlockedPlanKeepsCPUHistoryAdvancing(t *testing.T) {
	t.Parallel()
	input := healthyInput()
	input.NewWorkBlocked = true
	input.Resources.CPUUtilizationPercent = 90
	input.Previous.ResourceGate = BuildPlan(input).ResourceGate
	input.Now = input.Now.Add(60 * time.Second)

	if gate := BuildPlan(input).ResourceGate; !gate.Blocked || gate.Reason != model.ResourceGateReasonCPU {
		t.Fatalf("sustained high CPU while new work was blocked = %#v, want a CPU closure", gate)
	}
}

func TestNewWorkBlockedPlanStillStartsAStoppedDesktop(t *testing.T) {
	t.Parallel()
	input := healthyInput()
	input.NewWorkBlocked = true
	input.Desktop = model.DesktopStatus{}

	if plan := BuildPlan(input); !plan.StartDesktop {
		t.Fatalf("plan = %#v, want Docker Desktop started", plan)
	}
}

func TestRetirementBlockedPlanKeepsSurplusIdleWorkersInService(t *testing.T) {
	t.Parallel()
	input := healthyInput()
	input.RetirementBlocked = true
	input.Workers = idleWorkers("org", 3)

	plan := BuildPlan(input)
	if plan.AdvertisedCapacity["org"] != 3 || plan.QuiesceReason != "" || len(plan.Remove) != 0 {
		t.Fatalf("capacity=%v quiesce=%q removals=%d, want all three workers offered", plan.AdvertisedCapacity, plan.QuiesceReason, len(plan.Remove))
	}
}

func TestRetirementBlockedPlanOffersIdleWorkersUpToTheHostLimit(t *testing.T) {
	t.Parallel()
	withPeer := func(in *PlanInput, peer PoolSnapshot, warmIdle int) {
		peer.TargetID, peer.Ready = "peer", true
		in.Config.GitHub.Targets = append(in.Config.GitHub.Targets, config.Target{ID: "peer", MaxCapacity: 3, WarmIdle: warmIdle, Priority: 1})
		in.Pools = append(in.Pools, peer)
	}
	busy := func(count int) []model.Worker {
		workers := idleWorkers("org", count)
		for index := range workers {
			workers[index].ID = fmt.Sprintf("busy-%d", index)
			workers[index].State = model.WorkerBusy
		}
		return workers
	}
	limitTo := func(in *PlanInput, limit int) { in.Desired.TemporaryCapacityOverride = &limit }
	tests := []struct {
		name string
		edit func(*PlanInput)
		want map[string]int
	}{
		{name: "limit below the idle count", want: map[string]int{"org": 2}, edit: func(in *PlanInput) {
			limitTo(in, 2)
			in.Workers = idleWorkers("org", 3)
		}},
		{name: "pool maximum below the idle count", want: map[string]int{"org": 2}, edit: func(in *PlanInput) {
			in.Config.GitHub.Targets[0].MaxCapacity = 2
			in.Workers = idleWorkers("org", 3)
		}},
		{name: "peer wants a warm worker", want: map[string]int{"org": 2, "peer": 0}, edit: func(in *PlanInput) {
			limitTo(in, 2)
			withPeer(in, PoolSnapshot{}, 1)
			in.Workers = idleWorkers("org", 2)
		}},
		{name: "peer wants the only slot for a warm worker", want: map[string]int{"org": 1, "peer": 0}, edit: func(in *PlanInput) {
			limitTo(in, 1)
			in.Config.GitHub.Targets[0].WarmIdle = 0
			withPeer(in, PoolSnapshot{}, 1)
			in.Workers = idleWorkers("org", 1)
		}},
		{name: "peer job waits for a slot", want: map[string]int{"org": 3, "peer": 0}, edit: func(in *PlanInput) {
			withPeer(in, PoolSnapshot{TotalAssignedJobs: 1, DrainServiceCapacity: 1}, 0)
			in.Workers = idleWorkers("org", 3)
		}},
		{name: "two pools share the limit", want: map[string]int{"org": 1, "peer": 1}, edit: func(in *PlanInput) {
			limitTo(in, 2)
			withPeer(in, PoolSnapshot{}, 1)
			in.Workers = append(idleWorkers("org", 3), idleWorkers("peer", 3)...)
		}},
		{name: "busy workers fill the limit", want: map[string]int{"org": 2}, edit: func(in *PlanInput) {
			limitTo(in, 2)
			in.Workers = append(busy(2), idleWorkers("org", 3)...)
		}},
		{name: "busy workers exceed the limit", want: map[string]int{"org": 0}, edit: func(in *PlanInput) {
			limitTo(in, 1)
			in.Workers = append(busy(2), idleWorkers("org", 1)...)
		}},
		{name: "host memory at its floor", want: map[string]int{"org": 0}, edit: func(in *PlanInput) {
			in.Config.Resources.WorkerMemoryBudget = 24 << 30
			in.Resources.AvailableMemoryBytes = 1 << 30
			in.Workers = idleWorkers("org", 3)
		}},
		{name: "unregistered worker holds a slot", want: map[string]int{"org": 2}, edit: func(in *PlanInput) {
			in.Workers = idleWorkers("org", 3)
			in.Workers[0].State = model.WorkerUnregistered
		}},
		{name: "unregistered worker holds its memory", want: map[string]int{"org": 1}, edit: func(in *PlanInput) {
			in.Config.Resources.WorkerMemoryBudget = 16 << 30
			in.Workers = idleWorkers("org", 1)
			in.Workers[0].State = model.WorkerUnregistered
			in.Pools[0].TotalAssignedJobs = 1
		}},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			t.Parallel()
			input := healthyInput()
			input.RetirementBlocked = true
			test.edit(&input)

			plan := BuildPlan(input)
			if !maps.Equal(plan.AdvertisedCapacity, test.want) {
				t.Errorf("capacity = %v, want %v", plan.AdvertisedCapacity, test.want)
			}
		})
	}
}

func TestRetirementBlockedPlanCountsUnregisteredWorkersAsRunning(t *testing.T) {
	t.Parallel()
	for _, mode := range []model.Mode{model.ModeEnabled, model.ModeDisabled} {
		for dead, wantStarts := range []int{3, 2, 1, 0} {
			t.Run(fmt.Sprintf("%s %d dead", mode, dead), func(t *testing.T) {
				t.Parallel()
				input := healthyInput()
				input.RetirementBlocked = true
				input.Desired.Mode = mode
				input.Pools[0].TotalAssignedJobs, input.Pools[0].DrainServiceCapacity = 3, 3
				input.Workers = idleWorkers("org", dead)
				for index := range input.Workers {
					input.Workers[index].State = model.WorkerUnregistered
				}

				if starts := totalStarts(BuildPlan(input).Start); starts != wantStarts {
					t.Errorf("starts = %d, want %d within the host limit of 3", starts, wantStarts)
				}
			})
		}
	}
}

func TestUnreadablePowerKeepsTheACWindowAndStartsNothingNew(t *testing.T) {
	t.Parallel()
	for _, desktopRunning := range []bool{true, false} {
		t.Run(fmt.Sprintf("desktop running %t", desktopRunning), func(t *testing.T) {
			t.Parallel()
			input := healthyInput()
			input.Config.Power.Policy = config.PowerACOnly
			acSince := input.Now.Add(-time.Hour)
			input.Previous.PowerGate.ACSince = &acSince
			input.Power, input.PowerUnreadable, input.NewWorkBlocked = model.PowerSnapshot{}, true, true
			input.Desktop = model.DesktopStatus{DesktopRunning: desktopRunning, EngineReachable: desktopRunning}

			plan := BuildPlan(input)
			if since := plan.PowerGate.ACSince; since == nil || !since.Equal(acSince) {
				t.Errorf("AC power since %v, want %s", since, acSince)
			}
			if plan.Phase != model.PhaseDegraded || plan.AdvertisedCapacity["org"] != 0 || len(plan.Start) != 0 || plan.StartDesktop {
				t.Errorf("phase=%s capacity=%v starts=%v desktop=%t, want degraded and idle", plan.Phase, plan.AdvertisedCapacity, plan.Start, plan.StartDesktop)
			}
		})
	}
}

func TestResourceGateStateLegacyJSONBackwardCompatibility(t *testing.T) {
	t.Parallel()
	var state model.ResourceGateState
	if err := json.Unmarshal([]byte(`{"blocked":true}`), &state); err != nil {
		t.Fatal(err)
	}
	if !state.Blocked || state.Reason != "" {
		t.Fatalf("legacy resource gate = %#v", state)
	}
	encoded, err := json.Marshal(state)
	if err != nil {
		t.Fatal(err)
	}
	if bytes.Contains(encoded, []byte(`"reason"`)) {
		t.Fatalf("legacy empty reason was not omitted: %s", encoded)
	}
}

func TestResourceGateStateReasonJSONRoundTrip(t *testing.T) {
	t.Parallel()
	want := model.ResourceGateState{Blocked: true, Reason: model.ResourceGateReasonInvalidObservation}
	encoded, err := json.Marshal(want)
	if err != nil {
		t.Fatal(err)
	}
	var got model.ResourceGateState
	if err := json.Unmarshal(encoded, &got); err != nil {
		t.Fatal(err)
	}
	if got != want {
		t.Fatalf("resource gate round trip = %#v, want %#v", got, want)
	}
}

func TestLowMemoryRetainsIdleWarmCapacityWithoutBlockingGate(t *testing.T) {
	t.Parallel()
	input := healthyInput()
	input.Resources.AvailableMemoryBytes = 20 << 30
	input.Workers = []model.Worker{{ID: "idle", PoolID: "org", State: model.WorkerIdle}}
	plan := BuildPlan(input)
	if plan.Phase != model.PhaseReady || plan.ResourceGate.Blocked || plan.ResourceGate.HealthySince != nil {
		t.Fatalf("low-memory gate = %#v phase=%s", plan.ResourceGate, plan.Phase)
	}
	if len(plan.Start) != 0 || len(plan.Remove) != 0 || plan.AdvertisedCapacity["org"] != 1 || plan.DesiredWorkers["org"] != 1 {
		t.Fatalf("low-memory plan disturbed satisfied warm capacity: %#v", plan)
	}
}

func TestLowMemoryWithNoPendingWorkDoesNotBlockGate(t *testing.T) {
	t.Parallel()
	input := healthyInput()
	input.Config.GitHub.Targets[0].WarmIdle = 0
	input.Resources.AvailableMemoryBytes = 20 << 30

	plan := BuildPlan(input)
	wantGate := model.ResourceGateState{}
	if plan.Phase != model.PhaseReady || plan.ResourceGate != wantGate || len(plan.Start) != 0 {
		t.Fatalf("no-pending low-memory plan = %#v", plan)
	}
}

func TestUnaffordableLargeTargetPreservesExistingSmallerPool(t *testing.T) {
	t.Parallel()
	input := healthyInput()
	input.Config.GitHub.Targets[0].Priority = 10
	input.Workers = []model.Worker{{ID: "ordinary-idle", PoolID: "org", State: model.WorkerIdle}}
	highMemory := config.ByteSize(24 << 30)
	input.Config.GitHub.Targets = append(input.Config.GitHub.Targets, config.Target{
		ID: "codeql", MaxCapacity: 1, WarmIdle: 1, Priority: 0,
		Resources: config.TargetResources{Worker: &config.WorkerOverrides{Memory: &highMemory, MemorySwap: &highMemory}},
	})
	input.Pools = append(input.Pools, PoolSnapshot{TargetID: "codeql", Ready: true})
	input.Resources.AvailableMemoryBytes = 20 << 30

	plan := BuildPlan(input)
	if plan.Phase != model.PhaseReady || plan.ResourceGate.Blocked || len(plan.Start) != 0 || len(plan.Remove) != 0 {
		t.Fatalf("unaffordable large-target plan = %#v", plan)
	}
	if plan.AdvertisedCapacity["org"] != 1 || plan.AdvertisedCapacity["codeql"] != 0 {
		t.Fatalf("capacity = %#v, want existing ordinary capacity only", plan.AdvertisedCapacity)
	}
}

func TestLowMemoryNeverRetiresBusyWorker(t *testing.T) {
	t.Parallel()
	input := healthyInput()
	input.Resources.AvailableMemoryBytes = 16 << 30
	input.Workers = []model.Worker{{ID: "busy", PoolID: "org", State: model.WorkerBusy}}

	plan := BuildPlan(input)
	if plan.Phase != model.PhaseReady || plan.ResourceGate.Blocked || len(plan.Start) != 0 {
		t.Fatalf("busy low-memory plan = %#v", plan)
	}
	assertNotRemoved(t, plan.Remove, "busy")
	if plan.AdvertisedCapacity["org"] != 1 {
		t.Fatalf("busy capacity = %d, want 1", plan.AdvertisedCapacity["org"])
	}
}

func TestDormantLargeTargetDoesNotReduceOrdinaryAdmission(t *testing.T) {
	t.Parallel()
	input := healthyInput()
	highMemory := config.ByteSize(24 << 30)
	input.Config.GitHub.Targets = append(input.Config.GitHub.Targets, config.Target{
		ID: "codeql", MaxCapacity: 1, Priority: 10,
		Resources: config.TargetResources{Worker: &config.WorkerOverrides{Memory: &highMemory, MemorySwap: &highMemory}},
	})
	input.Pools = append(input.Pools, PoolSnapshot{TargetID: "codeql", Ready: true})
	input.Resources.AvailableMemoryBytes = 24 << 30

	plan := BuildPlan(input)
	if len(plan.Start) != 1 || plan.Start[0] != (StartDecision{PoolID: "org", Count: 1}) {
		t.Fatalf("starts = %#v, want the ordinary worker", plan.Start)
	}
	if plan.AdvertisedCapacity["org"] != 1 || plan.AdvertisedCapacity["codeql"] != 0 {
		t.Fatalf("advertised capacity = %#v", plan.AdvertisedCapacity)
	}
}

func TestLargeTargetRequiresItsOwnMemoryHeadroom(t *testing.T) {
	t.Parallel()
	input := healthyInput()
	input.Config.GitHub.Targets[0].WarmIdle = 0
	highMemory := config.ByteSize(24 << 30)
	input.Config.GitHub.Targets = append(input.Config.GitHub.Targets, config.Target{
		ID: "codeql", MaxCapacity: 1, WarmIdle: 1,
		Resources: config.TargetResources{Worker: &config.WorkerOverrides{Memory: &highMemory, MemorySwap: &highMemory}},
	})
	input.Pools = append(input.Pools, PoolSnapshot{TargetID: "codeql", Ready: true})
	input.Resources.AvailableMemoryBytes = 39 << 30

	plan := BuildPlan(input)
	if plan.Phase != model.PhaseReady || plan.ResourceGate.Blocked || totalStarts(plan.Start) != 0 {
		t.Fatalf("underfunded plan = %#v", plan)
	}

	input.Resources.AvailableMemoryBytes = 40 << 30
	plan = BuildPlan(input)
	if len(plan.Start) != 1 || plan.Start[0] != (StartDecision{PoolID: "codeql", Count: 1}) {
		t.Fatalf("exactly funded starts = %#v", plan.Start)
	}
}

func TestMixedProfilesChargeExactMemory(t *testing.T) {
	t.Parallel()
	input := healthyInput()
	input.Config.Resources.MaximumConcurrentWorkers = 2
	highMemory := config.ByteSize(24 << 30)
	input.Config.GitHub.Targets = append(input.Config.GitHub.Targets, config.Target{
		ID: "codeql", MaxCapacity: 1, WarmIdle: 1, Priority: 10,
		Resources: config.TargetResources{Worker: &config.WorkerOverrides{Memory: &highMemory, MemorySwap: &highMemory}},
	})
	input.Pools = append(input.Pools, PoolSnapshot{TargetID: "codeql", Ready: true})
	input.Resources.AvailableMemoryBytes = 48 << 30

	plan := BuildPlan(input)
	wantOrg := StartDecision{PoolID: "org", Count: 1}
	wantCodeQL := StartDecision{PoolID: "codeql", Count: 1}
	if len(plan.Start) != 2 || plan.Start[0] != wantOrg || plan.Start[1] != wantCodeQL {
		t.Fatalf("starts = %#v, want exact 8+24-GiB allocation", plan.Start)
	}
}

func TestOversizedHighPriorityTargetDoesNotStarveSmallerTarget(t *testing.T) {
	t.Parallel()
	input := healthyInput()
	input.Config.Resources.MaximumConcurrentWorkers = 2
	input.Config.GitHub.Targets[0].Priority = 10
	highMemory := config.ByteSize(24 << 30)
	input.Config.GitHub.Targets = append(input.Config.GitHub.Targets, config.Target{
		ID: "codeql", MaxCapacity: 1, WarmIdle: 1, Priority: 0,
		Resources: config.TargetResources{Worker: &config.WorkerOverrides{Memory: &highMemory, MemorySwap: &highMemory}},
	})
	input.Pools = append(input.Pools, PoolSnapshot{TargetID: "codeql", Ready: true})
	input.Resources.AvailableMemoryBytes = 24 << 30

	plan := BuildPlan(input)
	wantStart := StartDecision{PoolID: "org", Count: 1}
	if len(plan.Start) != 1 || plan.Start[0] != wantStart {
		t.Fatalf("starts = %#v, want smaller lower-priority target", plan.Start)
	}
}

func TestOutstandingAssignmentsUseWeightedMemoryAdmission(t *testing.T) {
	t.Parallel()
	input := healthyInput()
	input.Desired.Mode = model.ModeDisabled
	input.Config.GitHub.Targets[0].Priority = 10
	input.Pools[0].TotalAssignedJobs = 1
	input.Pools[0].DrainServiceCapacity = 1
	highMemory := config.ByteSize(24 << 30)
	input.Config.GitHub.Targets = append(input.Config.GitHub.Targets, config.Target{
		ID: "codeql", MaxCapacity: 1, Priority: 0,
		Resources: config.TargetResources{Worker: &config.WorkerOverrides{Memory: &highMemory, MemorySwap: &highMemory}},
	})
	input.Pools = append(input.Pools, PoolSnapshot{TargetID: "codeql", TotalAssignedJobs: 1, DrainServiceCapacity: 1, Ready: true})
	input.Resources.AvailableMemoryBytes = 24 << 30

	plan := BuildPlan(input)
	wantStart := StartDecision{PoolID: "org", Count: 1}
	if len(plan.Start) != 1 || plan.Start[0] != wantStart {
		t.Fatalf("outstanding starts = %#v, want the smaller service obligation", plan.Start)
	}
}

func TestUniformProfilesRetainSlotCompatibility(t *testing.T) {
	t.Parallel()
	input := healthyInput()
	input.Config.Resources.MaximumConcurrentWorkers = 3
	input.Config.GitHub.Targets[0].WarmIdle = 2
	input.Config.GitHub.Targets = append(input.Config.GitHub.Targets, config.Target{
		ID: "personal", MaxCapacity: 1, WarmIdle: 1, Priority: 10,
	})
	input.Pools = append(input.Pools, PoolSnapshot{TargetID: "personal", Ready: true})
	input.Resources.AvailableMemoryBytes = 40 << 30

	plan := BuildPlan(input)
	if totalStarts(plan.Start) != 3 || plan.AdvertisedCapacity["org"] != 2 || plan.AdvertisedCapacity["personal"] != 1 {
		t.Fatalf("uniform allocation changed: starts=%#v capacity=%#v", plan.Start, plan.AdvertisedCapacity)
	}
}

func TestCapacityOverrideZeroIsDataOnlyPause(t *testing.T) {
	t.Parallel()
	input := healthyInput()
	zero := 0
	input.Desired.TemporaryCapacityOverride = &zero
	input.Workers = []model.Worker{{ID: "idle", PoolID: "org", State: model.WorkerIdle}}
	plan := BuildPlan(input)
	if plan.AdvertisedCapacity["org"] != 0 || plan.DesiredWorkers["org"] != 0 {
		t.Fatalf("capacity = %#v desired = %#v", plan.AdvertisedCapacity, plan.DesiredWorkers)
	}
	assertRemoved(t, plan.Remove, "idle")
}

func TestEnabledPoolKeepsSingleExcessIdleWorkerAvailableForNaturalConvergence(t *testing.T) {
	t.Parallel()
	input := healthyInput()
	input.Config.Resources.MaximumConcurrentWorkers = 12
	input.Config.Resources.Worker.Memory = config.ByteSize(2 << 30)
	input.Config.GitHub.Targets[0].MaxCapacity = 12
	input.Config.GitHub.Targets[0].WarmIdle = 3
	input.Workers = []model.Worker{
		{ID: "idle-1", PoolID: "org", State: model.WorkerIdle},
		{ID: "idle-2", PoolID: "org", State: model.WorkerIdle},
		{ID: "idle-3", PoolID: "org", State: model.WorkerIdle},
		{ID: "idle-4", PoolID: "org", State: model.WorkerIdle},
	}

	plan := BuildPlan(input)

	if plan.DesiredWorkers["org"] != 3 || plan.AdvertisedCapacity["org"] != 12 {
		t.Fatalf("desired=%d capacity=%d, want three warm workers and uninterrupted service capacity", plan.DesiredWorkers["org"], plan.AdvertisedCapacity["org"])
	}
	if plan.Phase != model.PhaseReady {
		t.Fatalf("phase = %s, want ready", plan.Phase)
	}
	assertNotRemoved(t, plan.Remove, "idle-1", "idle-2", "idle-3", "idle-4")
}

func TestSingleExcessBurstInventorySharesOneGlobalCapacityBudget(t *testing.T) {
	t.Parallel()
	input := healthyInput()
	input.Config.Resources.MaximumConcurrentWorkers = 12
	input.Config.Resources.Worker.Memory = config.ByteSize(2 << 30)
	input.Config.GitHub.Targets[0] = config.Target{ID: "light", MaxCapacity: 12, WarmIdle: 11, Priority: 0}
	input.Config.GitHub.Targets = append(input.Config.GitHub.Targets,
		config.Target{ID: "build", MaxCapacity: 12, WarmIdle: 0, Priority: 10},
	)
	input.Pools = []PoolSnapshot{{TargetID: "light", Ready: true}, {TargetID: "build", Ready: true}}
	for index := range 12 {
		input.Workers = append(input.Workers, model.Worker{ID: fmt.Sprintf("light-%d", index), PoolID: "light", State: model.WorkerIdle})
	}
	input.Workers = append(input.Workers, model.Worker{ID: "build-0", PoolID: "build", State: model.WorkerIdle})

	plan := BuildPlan(input)

	if plan.DesiredWorkers["light"] != 11 || plan.DesiredWorkers["build"] != 0 {
		t.Fatalf("desired workers = %#v, want 11/0", plan.DesiredWorkers)
	}
	if plan.AdvertisedCapacity["light"] != 11 || plan.AdvertisedCapacity["build"] != 1 {
		t.Fatalf("advertised capacity = %#v, want zero-warm pool preserved inside 11/1 global budget", plan.AdvertisedCapacity)
	}
	if totalAdvertisedCapacity(plan.AdvertisedCapacity) > input.Config.Resources.MaximumConcurrentWorkers {
		t.Fatalf("advertised capacity %#v exceeds host limit %d", plan.AdvertisedCapacity, input.Config.Resources.MaximumConcurrentWorkers)
	}
	assertNotRemoved(t, plan.Remove, "build-0", "light-0")
}

func TestWarmSevenAcrossTwoPoolsNeverAdvertisesPastHostLimit(t *testing.T) {
	t.Parallel()
	input := healthyInput()
	input.Config.Resources.MaximumConcurrentWorkers = 12
	input.Config.Resources.Worker.Memory = config.ByteSize(2 << 30)
	input.Config.GitHub.Targets[0] = config.Target{ID: "light", MaxCapacity: 12, WarmIdle: 7, Priority: 0}
	input.Config.GitHub.Targets = append(input.Config.GitHub.Targets,
		config.Target{ID: "build", MaxCapacity: 12, WarmIdle: 7, Priority: 10},
	)
	input.Pools = []PoolSnapshot{{TargetID: "light", Ready: true}, {TargetID: "build", Ready: true}}
	for index := range 8 {
		input.Workers = append(input.Workers, model.Worker{ID: fmt.Sprintf("light-%d", index), PoolID: "light", State: model.WorkerIdle})
	}
	for index := range 6 {
		input.Workers = append(input.Workers, model.Worker{ID: fmt.Sprintf("build-%d", index), PoolID: "build", State: model.WorkerIdle})
	}

	plan := BuildPlan(input)

	if plan.DesiredWorkers["light"] != 7 || plan.DesiredWorkers["build"] != 5 {
		t.Fatalf("desired workers = %#v, want globally allocated warm inventory 7/5", plan.DesiredWorkers)
	}
	if got := totalAdvertisedCapacity(plan.AdvertisedCapacity); got != 12 {
		t.Fatalf("advertised capacity = %#v (sum %d), want host-bounded sum 12", plan.AdvertisedCapacity, got)
	}
	if plan.AdvertisedCapacity["light"] == 0 || plan.AdvertisedCapacity["build"] == 0 {
		t.Fatalf("one-worker retention blacked out a pool: %#v", plan.AdvertisedCapacity)
	}
}

func TestAssignedExcessDefersOnlyVoluntaryDownscales(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name string
		edit func(*PlanInput)
		want int
	}{
		{"assignment before busy hook", func(*PlanInput) {}, 8},
		{"budget funds only existing workers", func(in *PlanInput) { in.Config.Resources.WorkerMemoryBudget = 12 << 30 }, 6},
		{"budget reduced", func(in *PlanInput) { in.Config.Resources.WorkerMemoryBudget = 11 << 30 }, 0},
		{"engine limit reduced", func(in *PlanInput) { in.EngineMemoryTotalBytes = 11 << 30 }, 0},
		{"host at memory floor", func(in *PlanInput) { in.Resources.AvailableMemoryBytes = 9 << 30 }, 0},
		{"host limit reduced", func(in *PlanInput) { in.Config.Resources.MaximumConcurrentWorkers = 5 }, 0},
		{"temporary override", func(in *PlanInput) { in.Desired.TemporaryCapacityOverride = new(5) }, 0},
		{"pool limit reduced", func(in *PlanInput) { in.Config.GitHub.Targets[0].MaxCapacity = 5 }, 0},
		{"interactive limit", func(in *PlanInput) {
			in.Config.Resources.InteractiveMaximumConcurrentWorkers = 5
			in.Config.Resources.InteractiveIdleThreshold.Duration = time.Minute
			in.InputIdle = new(time.Duration)
		}, 0},
		{"CPU blocked", func(in *PlanInput) {
			in.Previous.ResourceGate = model.ResourceGateState{Blocked: true, Reason: model.ResourceGateReasonCPU}
			in.Resources.CPUUtilizationPercent = 90
		}, 0},
		{"battery", func(in *PlanInput) {
			in.Config.Power.Policy = config.PowerACOnly
			in.Power.ACConnected = false
		}, 0},
		{"disabled", func(in *PlanInput) { in.Desired.Mode = model.ModeDisabled }, 0},
		{"gaming", func(in *PlanInput) { in.Desired.Mode = model.ModeGaming }, 0},
		{"unavailable", func(in *PlanInput) { in.Pools[0].Ready = false }, 0},
		{"unconfirmed assignment", func(in *PlanInput) { in.Pools[0].AssignmentsUnconfirmed = true }, 0},
		{"invalid count", func(in *PlanInput) {
			in.Pools[0].TotalAssignedJobs = -1
			in.Workers[0].State = model.WorkerBusy
		}, 0},
		{"old assignment cleared", func(in *PlanInput) {
			in.Previous.Pools = []model.PoolObservation{{ID: "default", TotalAssignedJobs: 1, MaxCapacity: 8}}
			in.Pools[0].TotalAssignedJobs = 0
		}, 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			input := budgetInput()
			input.Pools[0].TotalAssignedJobs = 1
			input.Workers = idleWorkers("default", 6)
			tc.edit(&input)
			plan := BuildPlan(input)
			if got := plan.AdvertisedCapacity["default"]; got != tc.want || len(plan.Start) != 0 {
				t.Fatalf("capacity=%d want=%d starts=%v", got, tc.want, plan.Start)
			}
			if tc.want > 0 && (len(plan.Remove) != 0 || plan.DesiredWorkers["default"] != 1 || plan.Phase != model.PhaseReady) {
				t.Fatalf("unexpected turnover with assigned work: %+v", plan)
			}
		})
	}
}

func TestAssignedExcessYieldsToSiblingReservations(t *testing.T) {
	t.Parallel()
	input := budgetInput()
	input.Config.Resources.MaximumConcurrentWorkers = 7
	input.Workers = idleWorkers("default", 6)
	input.Pools[0].TotalAssignedJobs = 1
	input.Config.GitHub.Targets = append(input.Config.GitHub.Targets, config.Target{ID: "review", MaxCapacity: 2})
	input.Pools = append(input.Pools, PoolSnapshot{TargetID: "review", Ready: true, TotalAssignedJobs: 1})
	plan := BuildPlan(input)
	if plan.AdvertisedCapacity["default"] != 6 || plan.AdvertisedCapacity["review"] != 1 || totalStarts(plan.Start) != 1 {
		t.Fatalf("lost a serviceable sibling assignment: %+v", plan)
	}
	input.Pools[1].TotalAssignedJobs = 2
	plan = BuildPlan(input)
	if plan.AdvertisedCapacity["default"] != 0 || plan.AdvertisedCapacity["review"] != 1 || totalStarts(plan.Start) != 1 ||
		plan.DesiredWorkers["review"] != 2 || !hasProblem(plan.Problems, "assigned-job-capacity-unavailable", "review") {
		t.Fatalf("retained extras needed by the sibling: %+v", plan)
	}
}

func TestAssignedExcessFreesReservedSiblingWarmSlot(t *testing.T) {
	t.Parallel()
	input := budgetInput()
	input.Config.Resources.MaximumConcurrentWorkers = 4
	input.Config.GitHub.Targets[0].WarmIdle = 3
	input.Workers = idleWorkers("default", 4)
	input.Config.GitHub.Targets = append(input.Config.GitHub.Targets, config.Target{ID: "review", MaxCapacity: 1, WarmIdle: 1})
	input.Pools = append(input.Pools, PoolSnapshot{TargetID: "review", Ready: true})
	plan := BuildPlan(input)
	if plan.DesiredWorkers["review"] != 1 || totalStarts(plan.Start) != 0 || len(plan.Remove) != 1 ||
		plan.AdvertisedCapacity["default"] != 0 || plan.AdvertisedCapacity["review"] != 0 {
		t.Fatalf("warm reservation blocked by retained inventory: %+v", plan)
	}
}

func TestAssignedExcessSharesLegacyMemoryWithHigherPriorityPool(t *testing.T) {
	t.Parallel()
	input := budgetInput()
	input.Config.Resources.WorkerMemoryBudget = 0
	input.Config.Resources.MinimumAvailableMemoryPct = 25
	input.Workers = idleWorkers("default", 6)
	input.Pools[0].TotalAssignedJobs = 1
	input.Config.GitHub.Targets[0].Priority = 10
	input.Config.GitHub.Targets = append(input.Config.GitHub.Targets, config.Target{ID: "review", MaxCapacity: 1, Priority: 0})
	input.Pools = append(input.Pools, PoolSnapshot{TargetID: "review", Ready: true})
	for _, want := range []struct{ available, regular, review int }{{26, 0, 1}, {28, 5, 1}, {30, 6, 1}} {
		input.Resources.AvailableMemoryBytes = uint64(want.available) << 30
		got := BuildPlan(input).AdvertisedCapacity
		if got["default"] != want.regular || got["review"] != want.review ||
			advertisedCapacityExceedsMemoryFunding(got, input.Resources, input.Workers, input.Config, 0) {
			t.Fatalf("%d GiB available: capacity=%v", want.available, got)
		}
	}
}

func TestAssignedExcessHonorsPollFundingForSmallerSibling(t *testing.T) {
	t.Parallel()
	input := budgetInput()
	input.Config.Resources.WorkerMemoryBudget = 13 << 30
	input.Config.GitHub.Targets[0].Priority = 10
	input.Workers = idleWorkers("default", 6)
	input.Pools[0].TotalAssignedJobs = 1
	small := config.ByteSize(1 << 30)
	input.Config.GitHub.Targets = append(input.Config.GitHub.Targets, config.Target{
		ID: "review", MaxCapacity: 1, Resources: config.TargetResources{Worker: &config.WorkerOverrides{Memory: &small, MemorySwap: &small}},
	})
	input.Pools = append(input.Pools, PoolSnapshot{TargetID: "review", Ready: true})
	input.Previous.Pools = []model.PoolObservation{{ID: "review", MaxCapacity: 1, CapacityAcknowledged: true}}
	got := BuildPlan(input).AdvertisedCapacity
	if got["default"] != 5 || got["review"] != 1 || advertisedCapacityExceedsMemoryFunding(got, input.Resources, input.Workers, input.Config, 0) {
		t.Fatalf("capacity=%v", got)
	}
}

func TestEnabledPoolQuiescesBeforeShrinkingMultipleExcessIdleWorkers(t *testing.T) {
	t.Parallel()
	input := healthyInput()
	input.Workers = []model.Worker{
		{ID: "idle-1", PoolID: "org", State: model.WorkerIdle},
		{ID: "idle-2", PoolID: "org", State: model.WorkerIdle},
		{ID: "idle-3", PoolID: "org", State: model.WorkerIdle},
	}
	plan := BuildPlan(input)
	if plan.DesiredWorkers["org"] != 1 || plan.AdvertisedCapacity["org"] != 0 {
		t.Fatalf("desired=%d capacity=%d, want one worker behind a zero-capacity quiesce", plan.DesiredWorkers["org"], plan.AdvertisedCapacity["org"])
	}
	if plan.Phase != model.PhaseDraining {
		t.Fatalf("phase = %s, want draining", plan.Phase)
	}
	if len(plan.Remove) != 2 {
		t.Fatalf("removals = %#v, want exactly two excess workers", plan.Remove)
	}
}

func TestBusyWorkersRemainWhenLimitDropsBelowBusyCount(t *testing.T) {
	t.Parallel()
	input := healthyInput()
	one := 1
	input.Desired.TemporaryCapacityOverride = &one
	input.Workers = []model.Worker{
		{ID: "busy-1", PoolID: "org", State: model.WorkerBusy},
		{ID: "busy-2", PoolID: "org", State: model.WorkerBusy},
	}
	plan := BuildPlan(input)
	assertNotRemoved(t, plan.Remove, "busy-1", "busy-2")
	if plan.AdvertisedCapacity["org"] != 0 {
		t.Fatalf("capacity debt should advertise zero, got %d", plan.AdvertisedCapacity["org"])
	}
	if len(plan.Problems) == 0 || plan.Problems[0].Code != "capacity-below-busy-count" {
		t.Fatalf("problems = %#v", plan.Problems)
	}
}

func TestEffectiveMaximumConcurrentWorkersPrefersOverride(t *testing.T) {
	t.Parallel()
	resources := config.Resources{MaximumConcurrentWorkers: 1}

	if got := EffectiveMaximumConcurrentWorkers(resources, model.DesiredState{}); got != 1 {
		t.Fatalf("no override: EffectiveMaximumConcurrentWorkers = %d, want static cap 1", got)
	}

	override := 10
	desired := model.DesiredState{TemporaryCapacityOverride: &override}
	if got := EffectiveMaximumConcurrentWorkers(resources, desired); got != 10 {
		t.Fatalf("override=10 > static cap=1: EffectiveMaximumConcurrentWorkers = %d, want the override 10", got)
	}

	smaller := 0
	desired = model.DesiredState{TemporaryCapacityOverride: &smaller}
	if got := EffectiveMaximumConcurrentWorkers(resources, desired); got != 0 {
		t.Fatalf("override=0 < static cap=1: EffectiveMaximumConcurrentWorkers = %d, want the override 0", got)
	}
}

func TestInteractiveCapFollowsInputIdle(t *testing.T) {
	t.Parallel()
	idle := func(d time.Duration) *time.Duration { return &d }
	two := 2
	tests := map[string]struct {
		inputIdle *time.Duration
		override  *int
		want      int
		active    bool
	}{
		"present":                  {inputIdle: idle(time.Minute), want: 1, active: true},
		"brief pause holds cap":    {inputIdle: idle(5*time.Minute - time.Second), want: 1, active: true},
		"idle past threshold":      {inputIdle: idle(5 * time.Minute), want: 3},
		"presence unavailable":     {want: 3},
		"override wins over cap":   {inputIdle: idle(time.Minute), override: &two, want: 2},
		"assignments gated closed": {inputIdle: idle(time.Minute), want: 1, active: true},
	}
	for name, test := range tests {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			input := healthyInput()
			input.Config.Resources.InteractiveMaximumConcurrentWorkers = 1
			input.Config.Resources.InteractiveIdleThreshold = config.Duration{Duration: 5 * time.Minute}
			input.InputIdle = test.inputIdle
			input.Desired.TemporaryCapacityOverride = test.override
			input.Pools[0].TotalAssignedJobs = 3
			if name == "assignments gated closed" {
				input.Pools[0].DrainServiceCapacity = 3
				input.Resources = model.ResourceSnapshot{}
			}
			plan := BuildPlan(input)
			if got := totalStarts(plan.Start); got != test.want {
				t.Fatalf("starts = %d, want %d", got, test.want)
			}
			if plan.Presence.InteractiveCapActive != test.active {
				t.Fatalf("interactive cap active = %t, want %t", plan.Presence.InteractiveCapActive, test.active)
			}
			if (plan.Presence.InputIdleSeconds == nil) != (test.inputIdle == nil) {
				t.Fatalf("input idle seconds = %v, want reported iff observed", plan.Presence.InputIdleSeconds)
			}
		})
	}
}

func TestUnavailablePoolFailsClosedLocally(t *testing.T) {
	t.Parallel()
	input := healthyInput()
	input.Pools[0].Ready = false
	input.Workers = []model.Worker{{ID: "idle", PoolID: "org", State: model.WorkerIdle}}
	plan := BuildPlan(input)
	if plan.AdvertisedCapacity["org"] != 0 || len(plan.Start) != 0 {
		t.Fatalf("unavailable pool admitted work: %#v", plan)
	}
	assertRemoved(t, plan.Remove, "idle")
}

func TestUnavailableEmptyPoolNeverReceivesSpareCapacity(t *testing.T) {
	t.Parallel()
	input := healthyInput()
	input.Pools = nil

	plan := BuildPlan(input)

	if plan.AdvertisedCapacity["org"] != 0 || plan.DesiredWorkers["org"] != 0 || len(plan.Start) != 0 {
		t.Fatalf("unavailable empty pool admitted spare capacity: %#v", plan)
	}
	if len(plan.Problems) == 0 || plan.Problems[0].Code != "pool-unavailable" {
		t.Fatalf("unavailable pool problem = %#v", plan.Problems)
	}
}

func TestSpareCapacityIsAllocatedOnlyToReadyPools(t *testing.T) {
	t.Parallel()
	input := healthyInput()
	input.Config.GitHub.Targets = append(input.Config.GitHub.Targets,
		config.Target{ID: "unavailable", MaxCapacity: 3, WarmIdle: 1, Priority: -1},
	)
	input.Pools = append(input.Pools, PoolSnapshot{TargetID: "unavailable", Ready: false})

	plan := BuildPlan(input)

	if plan.AdvertisedCapacity["org"] != 3 || plan.DesiredWorkers["org"] != 1 {
		t.Fatalf("ready pool lost service capacity: desired %#v capacity %#v", plan.DesiredWorkers, plan.AdvertisedCapacity)
	}
	if plan.AdvertisedCapacity["unavailable"] != 0 || plan.DesiredWorkers["unavailable"] != 0 {
		t.Fatalf("unavailable higher-priority pool received capacity: desired %#v capacity %#v", plan.DesiredWorkers, plan.AdvertisedCapacity)
	}
}

func TestOrphanedBusyWorkerIsReportedAndPreserved(t *testing.T) {
	t.Parallel()
	input := healthyInput()
	input.Workers = []model.Worker{
		{ID: "orphan-busy", PoolID: "removed-pool", State: model.WorkerBusy},
		{ID: "orphan-idle", PoolID: "removed-pool", State: model.WorkerIdle},
	}
	plan := BuildPlan(input)
	assertNotRemoved(t, plan.Remove, "orphan-idle", "orphan-busy")
	if len(plan.Problems) == 0 || plan.Problems[0].Code != "orphaned-busy-worker" {
		t.Fatalf("problems = %#v", plan.Problems)
	}
}

func TestBuildPlanStartsDesktopDespiteInvalidResourceObservation(t *testing.T) {
	t.Parallel()
	input := healthyInput()
	input.Desktop = model.DesktopStatus{}
	input.Resources = model.ResourceSnapshot{}
	plan := BuildPlan(input)
	if !plan.StartDesktop || plan.Phase != model.PhaseStarting {
		t.Fatalf("blocked resource gate suppressed the desktop start: StartDesktop=%v phase=%s", plan.StartDesktop, plan.Phase)
	}
	if !plan.ResourceGate.Blocked {
		t.Fatalf("expected the zeroed observation to still block the gate: %#v", plan.ResourceGate)
	}
}

func budgetInput() PlanInput {
	input := healthyInput()
	input.Config.Resources.MaximumConcurrentWorkers = 12
	input.Config.Resources.Worker = config.Worker{Memory: config.ByteSize(2 << 30)}
	input.Config.Resources.WorkerMemoryBudget = config.ByteSize(36 << 30)
	input.Config.Resources.MinimumAvailableMemoryPct = 15
	input.Config.GitHub.Targets = []config.Target{{ID: "default", MaxCapacity: 8, WarmIdle: 0, Priority: 0}}
	input.Pools = []PoolSnapshot{{TargetID: "default", Ready: true}}
	input.Resources = model.ResourceSnapshot{TotalMemoryBytes: 64 << 30, AvailableMemoryBytes: 17 << 30, CPUUtilizationPercent: 10}
	return input
}

func TestBudgetBasisAdvertisesFullPoolMaxAcrossHeterogeneousPools(t *testing.T) {
	t.Parallel()
	buildMemory := config.ByteSize(4 << 30)
	input := budgetInput()
	input.Config.GitHub.Targets = append(input.Config.GitHub.Targets,
		config.Target{ID: "build", MaxCapacity: 2, Priority: 1, Resources: config.TargetResources{Worker: &config.WorkerOverrides{Memory: &buildMemory}}},
		config.Target{ID: "review", MaxCapacity: 2, Priority: 2, Resources: config.TargetResources{Worker: &config.WorkerOverrides{Memory: &buildMemory}}},
	)
	input.Pools = append(input.Pools,
		PoolSnapshot{TargetID: "build", Ready: true},
		PoolSnapshot{TargetID: "review", Ready: true},
	)

	plan := BuildPlan(input)

	if plan.AdvertisedCapacity["default"] != 8 || plan.AdvertisedCapacity["build"] != 2 || plan.AdvertisedCapacity["review"] != 2 {
		t.Fatalf("advertised = %#v, want full pool max 8/2/2", plan.AdvertisedCapacity)
	}
	if plan.MemoryHeadroom != 4<<30 {
		t.Fatalf("memory headroom = %d, want 4GiB remaining of the budget", plan.MemoryHeadroom)
	}
	if plan.MemoryAffordable["default"] != 2 || plan.MemoryAffordable["build"] != 1 || plan.MemoryAffordable["review"] != 1 {
		t.Fatalf("affordable workers = %#v, want 2/1/1 from the 4GiB remainder", plan.MemoryAffordable)
	}
	if plan.MemoryClamped["default"] || plan.MemoryClamped["build"] || plan.MemoryClamped["review"] {
		t.Fatalf("memory clamp signal = %#v, want none", plan.MemoryClamped)
	}
}

func TestBudgetBasisSubtractsAllActiveWorkersUpFrontWithoutDoubleCounting(t *testing.T) {
	t.Parallel()
	input := budgetInput()
	input.Config.Resources.MaximumConcurrentWorkers = 4
	input.Config.Resources.WorkerMemoryBudget = config.ByteSize(8 << 30)
	input.Config.GitHub.Targets[0].MaxCapacity = 4
	input.Config.GitHub.Targets[0].WarmIdle = 4
	input.Pools[0].TotalAssignedJobs = 2
	input.Workers = []model.Worker{
		{ID: "w1", PoolID: "default", State: model.WorkerBusy},
		{ID: "w2", PoolID: "default", State: model.WorkerBusy},
		{ID: "w3", PoolID: "default", State: model.WorkerIdle},
	}

	plan := BuildPlan(input)

	if got := totalStarts(plan.Start); got != 1 {
		t.Fatalf("starts = %d, want exactly 1", got)
	}
	if plan.DesiredWorkers["default"] != 4 {
		t.Fatalf("desired = %d, want 4", plan.DesiredWorkers["default"])
	}
	if plan.MemoryHeadroom != 0 {
		t.Fatalf("memory headroom = %d, want 0 after the fourth reservation", plan.MemoryHeadroom)
	}
}

func TestBudgetBasisChargesWorkersTheMemoryLimitTheyWereStartedWith(t *testing.T) {
	t.Parallel()
	input := budgetInput()
	input.Config.Resources.MaximumConcurrentWorkers = 4
	input.Config.Resources.WorkerMemoryBudget = config.ByteSize(8 << 30)
	input.Config.GitHub.Targets[0].MaxCapacity = 4
	input.Config.GitHub.Targets[0].WarmIdle = 4
	input.Workers = []model.Worker{
		{ID: "w1", PoolID: "default", State: model.WorkerBusy, MemoryLimitBytes: 4 << 30},
		{ID: "w2", PoolID: "default", State: model.WorkerIdle, MemoryLimitBytes: 4 << 30},
	}

	plan := BuildPlan(input)

	if got := totalStarts(plan.Start); got != 0 {
		t.Fatalf("starts = %d, want 0: the started limits already consume the budget", got)
	}
	if plan.MemoryHeadroom != 0 {
		t.Fatalf("memory headroom = %d, want 0 after charging 2x4GiB against the 8GiB budget", plan.MemoryHeadroom)
	}
}

func TestBudgetBasisChargesMixedProfileWorkersEachTheirOwnLimit(t *testing.T) {
	t.Parallel()
	input := budgetInput()
	input.Config.Resources.MaximumConcurrentWorkers = 4
	input.Config.Resources.WorkerMemoryBudget = config.ByteSize(8 << 30)
	input.Config.GitHub.Targets[0].MaxCapacity = 4
	input.Config.GitHub.Targets[0].WarmIdle = 4
	input.Workers = []model.Worker{
		{ID: "w1", PoolID: "default", State: model.WorkerBusy, MemoryLimitBytes: 4 << 30},
		{ID: "w2", PoolID: "default", State: model.WorkerIdle, MemoryLimitBytes: 1 << 30},
		{ID: "w3", PoolID: "default", State: model.WorkerBusy},
	}

	plan := BuildPlan(input)

	if plan.MemoryHeadroom != 1<<30 {
		t.Fatalf("memory headroom = %d, want 1GiB after charging 4GiB + 1GiB + the 2GiB profile", plan.MemoryHeadroom)
	}
	if got := totalStarts(plan.Start); got != 0 {
		t.Fatalf("starts = %d, want 0: 1GiB of headroom cannot fund a 2GiB worker", got)
	}
}

func TestBudgetBasisFallsBackToTheProfileWhenNoStartedLimitIsReported(t *testing.T) {
	t.Parallel()
	input := budgetInput()
	input.Config.Resources.MaximumConcurrentWorkers = 4
	input.Config.Resources.WorkerMemoryBudget = config.ByteSize(8 << 30)
	input.Config.GitHub.Targets[0].MaxCapacity = 4
	input.Config.GitHub.Targets[0].WarmIdle = 4
	input.Workers = []model.Worker{
		{ID: "w1", PoolID: "default", State: model.WorkerBusy},
		{ID: "w2", PoolID: "default", State: model.WorkerIdle},
	}

	plan := BuildPlan(input)

	if got := totalStarts(plan.Start); got != 2 {
		t.Fatalf("starts = %d, want 2 from the unchanged profile fallback", got)
	}
}

func TestBudgetBasisFloorGateBlocksNewStartsAndGrowthWhenHostMemoryCritical(t *testing.T) {
	t.Parallel()
	input := budgetInput()
	input.Config.GitHub.Targets[0].WarmIdle = 4
	input.Resources.AvailableMemoryBytes = 9 << 30
	input.Previous.Pools = []model.PoolObservation{{ID: "default", MaxCapacity: 3, CapacityAcknowledged: true}}

	plan := BuildPlan(input)

	if got := totalStarts(plan.Start); got != 0 {
		t.Fatalf("starts = %d, want 0 under the floor", got)
	}
	if plan.AdvertisedCapacity["default"] != 3 {
		t.Fatalf("advertised = %d, want previously held 3 with no growth", plan.AdvertisedCapacity["default"])
	}
	if !plan.MemoryClamped["default"] {
		t.Fatalf("memory clamp signal = %#v, want default clamped", plan.MemoryClamped)
	}
}

func TestBudgetBasisFloorGateIsNotTrippedByWorkerDrivenMemoryDrop(t *testing.T) {
	t.Parallel()
	input := budgetInput()
	input.Previous.Pools = []model.PoolObservation{{ID: "default", MaxCapacity: 3, CapacityAcknowledged: true}}

	plan := BuildPlan(input)

	if plan.AdvertisedCapacity["default"] != 8 {
		t.Fatalf("advertised = %d, want full pool max 8", plan.AdvertisedCapacity["default"])
	}
	if plan.MemoryClamped["default"] {
		t.Fatalf("memory clamp signal = %#v, want none", plan.MemoryClamped)
	}
}

func TestBudgetBasisAdvertisedCapacityKeepsSchmittTriggerAtSlotBoundaries(t *testing.T) {
	t.Parallel()
	const gibibyte = uint64(1 << 30)
	tests := []struct {
		name             string
		previousCapacity int
		budgetBytes      uint64
		wantCapacity     int
	}{
		{name: "zero to one waits below upper boundary", budgetBytes: 2*gibibyte + gibibyte/2 - 1, wantCapacity: 0},
		{name: "zero to one grows at upper boundary", budgetBytes: 2*gibibyte + gibibyte/2, wantCapacity: 1},
		{name: "existing slot holds at lower boundary", previousCapacity: 1, budgetBytes: 2 * gibibyte, wantCapacity: 1},
		{name: "existing slot drops below lower boundary", previousCapacity: 1, budgetBytes: 2*gibibyte - 1, wantCapacity: 0},
		{name: "multi-slot decrease is immediate", previousCapacity: 3, budgetBytes: 4 * gibibyte, wantCapacity: 2},
		{name: "second slot waits for its upper boundary", previousCapacity: 1, budgetBytes: 4*gibibyte + gibibyte/2 - 1, wantCapacity: 1},
		{name: "second slot grows at its upper boundary", previousCapacity: 1, budgetBytes: 4*gibibyte + gibibyte/2, wantCapacity: 2},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			t.Parallel()
			input := budgetInput()
			input.Config.Resources.WorkerMemoryBudget = config.ByteSize(test.budgetBytes)
			input.Previous.Pools = []model.PoolObservation{{
				ID: "default", MaxCapacity: test.previousCapacity, CapacityAcknowledged: true,
			}}

			plan := BuildPlan(input)

			if got := plan.AdvertisedCapacity["default"]; got != test.wantCapacity {
				t.Fatalf("advertised capacity = %d, want %d", got, test.wantCapacity)
			}
		})
	}
}

func TestBudgetClampsToProbedEngineMemoryWithProblem(t *testing.T) {
	t.Parallel()
	input := budgetInput()
	input.EngineMemoryTotalBytes = 8 << 30

	plan := BuildPlan(input)

	if plan.AdvertisedCapacity["default"] != 3 {
		t.Fatalf("advertised = %d, want probe-clamped 3", plan.AdvertisedCapacity["default"])
	}
	if !hasProblem(plan.Problems, "worker-memory-budget-exceeds-engine-memory", "") {
		t.Fatalf("problems = %#v, want worker-memory-budget-exceeds-engine-memory", plan.Problems)
	}
}

func TestBudgetWithinProbedEngineMemoryIsNotClamped(t *testing.T) {
	t.Parallel()
	input := budgetInput()
	input.EngineMemoryTotalBytes = 40 << 30

	plan := BuildPlan(input)

	if plan.AdvertisedCapacity["default"] != 8 {
		t.Fatalf("advertised = %d, want full pool max 8", plan.AdvertisedCapacity["default"])
	}
	if hasProblem(plan.Problems, "worker-memory-budget-exceeds-engine-memory", "") {
		t.Fatalf("problems = %#v, want no budget cross-check problem", plan.Problems)
	}
}

func TestMemoryClampSignalFiresWhenBudgetBindsAdvertisedBelowPoolMax(t *testing.T) {
	t.Parallel()
	input := budgetInput()
	input.Config.Resources.WorkerMemoryBudget = config.ByteSize(4*(1<<30) + (1<<30)/2)

	plan := BuildPlan(input)

	if plan.AdvertisedCapacity["default"] != 2 {
		t.Fatalf("advertised = %d, want budget-bound 2", plan.AdvertisedCapacity["default"])
	}
	if !plan.MemoryClamped["default"] {
		t.Fatalf("memory clamp signal = %#v, want default clamped", plan.MemoryClamped)
	}
}

func TestMemoryClampSignalFiresOnLegacyHostBasisToo(t *testing.T) {
	t.Parallel()
	input := healthyInput()
	input.Config.Resources.MaximumConcurrentWorkers = 6
	input.Config.GitHub.Targets[0].MaxCapacity = 6
	input.Resources.AvailableMemoryBytes = 40 << 30

	plan := BuildPlan(input)

	if plan.AdvertisedCapacity["org"] != 2 {
		t.Fatalf("advertised = %d, want legacy memory-bound 2", plan.AdvertisedCapacity["org"])
	}
	if !plan.MemoryClamped["org"] {
		t.Fatalf("memory clamp signal = %#v, want org clamped", plan.MemoryClamped)
	}
}

func TestQuiesceReasonDistinguishesOperatorDrainFromConvergenceQuiesce(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name       string
		mutate     func(*PlanInput)
		wantPhase  model.Phase
		wantReason model.QuiesceReason
	}{
		{
			name:       "operator disabled with active work",
			mutate:     func(in *PlanInput) { in.Desired.Mode = model.ModeDisabled; in.Workers = idleWorkers("org", 1) },
			wantPhase:  model.PhaseDraining,
			wantReason: model.QuiesceReasonOperatorDisabled,
		},
		{
			name: "gaming mode holds for busy work",
			mutate: func(in *PlanInput) {
				in.Desired.Mode = model.ModeGaming
				in.Workers = []model.Worker{{ID: "busy", PoolID: "org", State: model.WorkerBusy}}
			},
			wantPhase:  model.PhaseDraining,
			wantReason: model.QuiesceReasonGamingActiveWork,
		},
		{
			name:       "gaming mode tears the host down",
			mutate:     func(in *PlanInput) { in.Desired.Mode = model.ModeGaming },
			wantPhase:  model.PhaseDraining,
			wantReason: model.QuiesceReasonGamingHostTeardown,
		},
		{
			name:       "enabled mode shrinks more excess workers than burst inventory retains",
			mutate:     func(in *PlanInput) { in.Workers = idleWorkers("org", 3) },
			wantPhase:  model.PhaseDraining,
			wantReason: model.QuiesceReasonExcessWorkers,
		},
		{
			name:       "enabled mode converged and ready",
			mutate:     func(*PlanInput) {},
			wantPhase:  model.PhaseReady,
			wantReason: "",
		},
		{
			name:       "disabled mode with nothing left to drain",
			mutate:     func(in *PlanInput) { in.Desired.Mode = model.ModeDisabled },
			wantPhase:  model.PhaseDisabled,
			wantReason: "",
		},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			t.Parallel()
			input := healthyInput()
			test.mutate(&input)

			plan := BuildPlan(input)

			if plan.Phase != test.wantPhase {
				t.Fatalf("phase = %s, want %s", plan.Phase, test.wantPhase)
			}
			if plan.QuiesceReason != test.wantReason {
				t.Fatalf("quiesce reason = %q, want %q", plan.QuiesceReason, test.wantReason)
			}
			if plan.Phase == model.PhaseDraining && plan.QuiesceReason == "" {
				t.Fatal("a draining plan must always name why it drains")
			}
		})
	}
}

func TestQuiesceReasonNamesAnExhaustedAdvertisementBudget(t *testing.T) {
	t.Parallel()
	input := healthyInput()
	input.Config.Resources.MaximumConcurrentWorkers = 2
	input.Config.GitHub.Targets = []config.Target{
		{ID: "org", MaxCapacity: 3, WarmIdle: 0, Priority: 0},
		{ID: "build", MaxCapacity: 2, WarmIdle: 2, Priority: 1},
	}
	input.Pools = []PoolSnapshot{{TargetID: "org", Ready: true}, {TargetID: "build", Ready: true}}
	input.Workers = idleWorkers("org", 1)

	plan := BuildPlan(input)

	if plan.AdvertisedCapacity["org"] != 0 {
		t.Fatalf("advertised capacity = %#v, want the budget-starved pool held at zero", plan.AdvertisedCapacity)
	}
	if plan.Phase != model.PhaseDraining {
		t.Fatalf("phase = %s, want draining", plan.Phase)
	}
	if plan.QuiesceReason != model.QuiesceReasonAdvertisementBudgetExhausted {
		t.Fatalf("quiesce reason = %q, want %q", plan.QuiesceReason, model.QuiesceReasonAdvertisementBudgetExhausted)
	}
}

func TestQuiesceReasonSurvivesTheDegradedPhaseOverlay(t *testing.T) {
	t.Parallel()
	input := healthyInput()
	input.Pools = []PoolSnapshot{{TargetID: "org", Ready: false}}
	input.Workers = idleWorkers("org", 2)

	plan := BuildPlan(input)

	if plan.Phase != model.PhaseDegraded {
		t.Fatalf("phase = %s, want degraded", plan.Phase)
	}
	if plan.QuiesceReason != model.QuiesceReasonExcessWorkers {
		t.Fatalf("quiesce reason = %q, want the reason retained under a degraded overlay", plan.QuiesceReason)
	}
}

func idleWorkers(poolID string, count int) []model.Worker {
	workers := make([]model.Worker, 0, count)
	for index := range count {
		workers = append(workers, model.Worker{
			ID: fmt.Sprintf("%s-idle-%d", poolID, index), PoolID: poolID, State: model.WorkerIdle,
		})
	}
	return workers
}

func healthyInput() PlanInput {
	now := time.Date(2026, 7, 9, 20, 0, 0, 0, time.UTC)
	return PlanInput{
		Config: config.Config{
			SchemaVersion: config.SupportedSchemaVersion,
			Host:          config.Host{ID: "melo-desk-001", RunnerNamePrefix: "melo-desk-001"},
			GitHub:        config.GitHub{Targets: []config.Target{{ID: "org", MaxCapacity: 3, WarmIdle: 1, Priority: 0}}},
			Resources: config.Resources{
				MaximumConcurrentWorkers:        3,
				Worker:                          config.Worker{Memory: config.ByteSize(8 << 30)},
				MinimumAvailableMemoryPct:       25,
				MemoryCapacityIncreaseMarginPct: 25,
				CPUBlockPercent:                 75,
				CPUResumePercent:                60,
				CPUObservationWindow:            config.Duration{Duration: 60 * time.Second},
				CPUHysteresisWindow:             config.Duration{Duration: 60 * time.Second},
			},
			Power: config.Power{Policy: config.PowerAlways, StableACWindow: config.Duration{Duration: 30 * time.Second}},
		},
		Desired:   model.DesiredState{SchemaVersion: 1, Mode: model.ModeEnabled},
		Pools:     []PoolSnapshot{{TargetID: "org", Ready: true}},
		Resources: model.ResourceSnapshot{TotalMemoryBytes: 64 << 30, AvailableMemoryBytes: 64 << 30, CPUUtilizationPercent: 10},
		Power:     model.PowerSnapshot{ACConnected: true, ObservedAt: now},
		Desktop:   model.DesktopStatus{DesktopRunning: true, EngineReachable: true},
		Now:       now,
	}
}

func totalStarts(decisions []StartDecision) int {
	total := 0
	for _, decision := range decisions {
		total += decision.Count
	}
	return total
}

func totalAdvertisedCapacity(capacities map[string]int) int {
	total := 0
	for _, capacity := range capacities {
		total += capacity
	}
	return total
}

func hasProblem(problems []model.Problem, code, poolID string) bool {
	for _, item := range problems {
		if item.Code == code && item.PoolID == poolID {
			return true
		}
	}
	return false
}

func assertRemoved(t *testing.T, workers []model.Worker, ids ...string) {
	t.Helper()
	found := make(map[string]bool, len(workers))
	for _, worker := range workers {
		found[worker.ID] = true
	}
	for _, id := range ids {
		if !found[id] {
			t.Errorf("worker %q was not removed; removals = %#v", id, workers)
		}
	}
}

func assertNotRemoved(t *testing.T, workers []model.Worker, ids ...string) {
	t.Helper()
	for _, worker := range workers {
		for _, id := range ids {
			if worker.ID == id {
				t.Errorf("busy worker %q was selected for removal", id)
			}
		}
	}
}
