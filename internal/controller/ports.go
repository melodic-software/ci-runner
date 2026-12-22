package controller

import (
	"context"
	"errors"
	"time"

	"github.com/melodic-software/ci-runner/internal/config"
	"github.com/melodic-software/ci-runner/internal/jobindex"
	"github.com/melodic-software/ci-runner/internal/model"
	"github.com/melodic-software/ci-runner/internal/scaleset"
	statepkg "github.com/melodic-software/ci-runner/internal/state"
)

type ScaleSetClient interface{ scaleset.Client }
type StateStore interface{ statepkg.Store }

type ActiveJobLookup interface {
	Load(context.Context) (jobindex.Catalog, error)
}

type StartWorkerRequest struct {
	PoolID       string
	Name         string
	ResourceTier string
	JITConfig    scaleset.JITConfig
	Limits       config.Worker
	// SeccompProfile names an embedded seccomp profile; empty keeps Docker's
	// built-in default.
	SeccompProfile string
}

type WorkerStartError struct {
	Err               error
	RunnerMayBeActive bool
}

func (e *WorkerStartError) Error() string { return e.Err.Error() }
func (e *WorkerStartError) Unwrap() error { return e.Err }

// RunnerStartMayBeActive fails closed for untyped runtime errors.
func RunnerStartMayBeActive(err error) bool {
	typed, ok := errors.AsType[*WorkerStartError](err)
	return !ok || typed.RunnerMayBeActive
}

// WorkerBookkeepingError reports that List read the complete worker inventory
// but could not finish its artifact bookkeeping.
type WorkerBookkeepingError struct {
	Err error
	// JobIndexUnreadable is set when the job index could not be read, so which
	// workers hold a running job is unknown.
	JobIndexUnreadable bool
}

func (e *WorkerBookkeepingError) Error() string { return e.Err.Error() }
func (e *WorkerBookkeepingError) Unwrap() error { return e.Err }

type WorkerRuntime interface {
	// List returns the complete worker list with a *WorkerBookkeepingError.
	// Any other error means the inventory is unknown.
	List(context.Context) ([]model.Worker, error)
	Start(context.Context, StartWorkerRequest) (model.Worker, error)
	// RemoveIfIdle must re-check the worker at the point of removal and return
	// false without stopping it if work has been acquired. This is the final
	// defense against a job-acquisition race during drain.
	RemoveIfIdle(context.Context, string) (bool, error)
}

// WorkerInventoryLister is an optional read-only inventory path for callers
// (such as poll-cadence watches and mid-step refreshes) that only need current
// managed worker state without running artifact adoption, retention cleanup, or
// finalizer startup.
type WorkerInventoryLister interface {
	ListSnapshot(context.Context) ([]model.Worker, error)
}

type DesktopManager interface {
	Status(context.Context) (model.DesktopStatus, error)
	Start(context.Context, time.Duration) error
	Stop(context.Context, time.Duration) error
	ShutdownAllWSL(context.Context) error
}

type PowerMonitor interface {
	Snapshot(context.Context) (model.PowerSnapshot, error)
}

type ResourceMonitor interface {
	Snapshot(context.Context) (model.ResourceSnapshot, error)
}

// PresenceMonitor reports how long the controller's interactive session has gone without keyboard
// or mouse input.
type PresenceMonitor interface {
	InputIdle() (time.Duration, error)
}

// EngineMemoryProbe reports the total memory of the VM backing the Docker
// engine (the WSL2 VM on Windows), the kernel-truth ceiling a configured
// worker memory budget is cross-checked against.
type EngineMemoryProbe interface {
	EngineMemoryTotal(context.Context) (uint64, error)
}

type unknownEngineMemory struct{}

func (unknownEngineMemory) EngineMemoryTotal(context.Context) (uint64, error) { return 0, nil }

type SecretMaterial = scaleset.SecretMaterial
type SecretStore = scaleset.SecretStore

var NewSecretMaterial = scaleset.NewSecretMaterial

type LogEvent struct {
	At      time.Time
	Code    string
	Message string
	// Cause carries the underlying error detail behind a classified Message.
	// Message stays a stable, sanitized summary (see safeScaleSetMessage) while
	// Cause preserves diagnostic specifics such as a GitHub activity or request
	// ID. Sinks redact Cause like every other field before it is persisted.
	Cause    string
	Source   string
	PoolID   string
	WorkerID string
	// ResourceGate carries the observation and policy behind a resource-gate transition.
	ResourceGate *ResourceGateLogFields
}

// ResourceGateLogFields is the observation behind a resource-gate transition, with the policy it
// was judged against. Observed floats are set only when finite, so an invalid observation still
// encodes as JSON; the CPU sample is instantaneous, judged against the windows below.
type ResourceGateLogFields struct {
	Reason                        string     `json:"reason,omitempty"`
	CPUPercent                    *float64   `json:"cpuPercent,omitempty"`
	HighCPUSince                  *time.Time `json:"highCpuSince,omitempty"`
	AvailableMemoryBytes          uint64     `json:"availableMemoryBytes"`
	TotalMemoryBytes              uint64     `json:"totalMemoryBytes"`
	AvailableMemoryPercent        *float64   `json:"availableMemoryPercent,omitempty"`
	CPUBlockPercent               float64    `json:"cpuBlockPercent"`
	CPUResumePercent              float64    `json:"cpuResumePercent"`
	CPUObservationWindowSeconds   float64    `json:"cpuObservationWindowSeconds"`
	CPUHysteresisWindowSeconds    float64    `json:"cpuHysteresisWindowSeconds"`
	MinimumAvailableMemoryPercent float64    `json:"minimumAvailableMemoryPercent"`
}

type LogSink interface {
	Write(context.Context, LogEvent) error
}

type DiscardLogSink struct{}

func (DiscardLogSink) Write(context.Context, LogEvent) error { return nil }
