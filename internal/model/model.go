package model

import "time"

type Mode string

const (
	ModeEnabled  Mode = "enabled"
	ModeDisabled Mode = "disabled"
	ModeGaming   Mode = "gaming"
)

func (m Mode) Valid() bool {
	switch m {
	case ModeEnabled, ModeDisabled, ModeGaming:
		return true
	default:
		return false
	}
}

type Phase string

const (
	PhaseStarting            Phase = "starting"
	PhaseReady               Phase = "ready"
	PhaseResourceConstrained Phase = "resource-constrained"
	PhasePowerSuspended      Phase = "power-suspended"
	PhaseDraining            Phase = "draining"
	PhaseDisabled            Phase = "disabled"
	PhaseGaming              Phase = "gaming"
	PhaseDegraded            Phase = "degraded"
)

func (p Phase) Valid() bool {
	switch p {
	case PhaseStarting, PhaseReady, PhaseResourceConstrained, PhasePowerSuspended,
		PhaseDraining, PhaseDisabled, PhaseGaming, PhaseDegraded:
		return true
	default:
		return false
	}
}

type QuiesceReason string

const (
	QuiesceReasonOperatorDisabled             QuiesceReason = "operator-disabled"
	QuiesceReasonGamingActiveWork             QuiesceReason = "gaming-mode-active-work"
	QuiesceReasonGamingHostTeardown           QuiesceReason = "gaming-mode-host-teardown"
	QuiesceReasonExcessWorkers                QuiesceReason = "excess-workers-not-advertisable"
	QuiesceReasonAdvertisementBudgetExhausted QuiesceReason = "advertisement-budget-exhausted"
)

type DesiredState struct {
	SchemaVersion             int       `json:"schemaVersion"`
	Mode                      Mode      `json:"mode"`
	TemporaryCapacityOverride *int      `json:"temporaryCapacityOverride,omitempty"`
	UpdatedAt                 time.Time `json:"updatedAt"`
}

type RestartReceipt struct {
	SchemaVersion int       `json:"schemaVersion"`
	RequestID     string    `json:"requestId"`
	ProcessID     uint32    `json:"pid"`
	Version       string    `json:"version"`
	CompletedAt   time.Time `json:"completedAt"`
}

type WorkerState string

const (
	WorkerStarting     WorkerState = "starting"
	WorkerIdle         WorkerState = "idle"
	WorkerBusy         WorkerState = "busy"
	WorkerUnregistered WorkerState = "unregistered"
	WorkerExited       WorkerState = "exited"
)

type Worker struct {
	ID               string      `json:"id"`
	AdapterID        string      `json:"adapterId,omitempty"`
	PoolID           string      `json:"poolId"`
	Name             string      `json:"name"`
	State            WorkerState `json:"state"`
	JobID            string      `json:"jobId,omitempty"`
	RunnerID         int64       `json:"runnerId,omitempty"`
	StartedAt        time.Time   `json:"startedAt"`
	MemoryLimitBytes int64       `json:"memoryLimitBytes,omitempty"`
}

func (w Worker) Active() bool {
	return w.State == WorkerStarting || w.State == WorkerIdle || w.State == WorkerBusy
}

type PoolObservation struct {
	ID                        string    `json:"id"`
	ScaleSetID                int64     `json:"scaleSetId,omitempty"`
	ListenerID                string    `json:"listenerId,omitempty"`
	TotalAssignedJobs         int       `json:"totalAssignedJobs"`
	MaxCapacity               int       `json:"maxCapacity"`
	CapacityAcknowledged      bool      `json:"capacityAcknowledged"`
	ZeroCapacityConfirmations int       `json:"zeroCapacityConfirmations"`
	DrainServiceCapacity      int       `json:"drainServiceCapacity,omitempty"`
	DesiredWorkers            int       `json:"desiredWorkers"`
	UpdatedAt                 time.Time `json:"updatedAt"`
}

type ResourceSnapshot struct {
	TotalMemoryBytes      uint64  `json:"totalMemoryBytes"`
	AvailableMemoryBytes  uint64  `json:"availableMemoryBytes"`
	CPUUtilizationPercent float64 `json:"cpuUtilizationPercent"`
}

type PowerSnapshot struct {
	ACConnected bool      `json:"acConnected"`
	ObservedAt  time.Time `json:"observedAt"`
}

type DesktopStatus struct {
	DesktopRunning  bool `json:"desktopRunning"`
	EngineReachable bool `json:"engineReachable"`
	RunningWSLCount int  `json:"runningWslCount"`
}

type ResourceGateReason string

const (
	ResourceGateReasonCPU                ResourceGateReason = "cpu"
	ResourceGateReasonInvalidObservation ResourceGateReason = "invalid-observation"
)

type ResourceGateState struct {
	Blocked      bool               `json:"blocked"`
	Reason       ResourceGateReason `json:"reason,omitempty"`
	HighCPUSince *time.Time         `json:"highCpuSince,omitempty"`
	HealthySince *time.Time         `json:"healthySince,omitempty"`
}

type PowerGateState struct {
	ACSince *time.Time `json:"acSince,omitempty"`
}

type Problem struct {
	Code      string    `json:"code"`
	Message   string    `json:"message"`
	PoolID    string    `json:"poolId,omitempty"`
	Retryable bool      `json:"retryable"`
	At        time.Time `json:"at"`
}

type ControllerCost struct {
	LastTickDurationSeconds float64 `json:"lastTickDurationSeconds"`
	ProcessCPUSeconds       float64 `json:"processCpuSeconds"`
}

type Presence struct {
	InputIdleSeconds     *float64 `json:"inputIdleSeconds,omitempty"`
	InteractiveCapActive bool     `json:"interactiveCapActive"`
}

type ObservedState struct {
	SchemaVersion  int               `json:"schemaVersion"`
	Phase          Phase             `json:"phase"`
	HeartbeatAt    time.Time         `json:"heartbeatAt"`
	DrainStartedAt *time.Time        `json:"drainStartedAt,omitempty"`
	QuiesceReason  QuiesceReason     `json:"quiesceReason,omitempty"`
	Version        string            `json:"version"`
	Pools          []PoolObservation `json:"pools"`
	Workers        []Worker          `json:"workers"`
	Resources      ResourceSnapshot  `json:"resources"`
	Power          PowerSnapshot     `json:"power"`
	Desktop        DesktopStatus     `json:"desktop"`
	ResourceGate   ResourceGateState `json:"resourceGate"`
	PowerGate      PowerGateState    `json:"powerGate"`
	Controller     ControllerCost    `json:"controller"`
	Presence       Presence          `json:"presence"`
	Problems       []Problem         `json:"problems,omitempty"`
}
