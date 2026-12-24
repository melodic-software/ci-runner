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
	PoolID         string
	Name           string
	ResourceTier   string
	JITConfig      scaleset.JITConfig
	Limits         config.Worker
	SeccompProfile string
}

type WorkerStartError struct {
	Err               error
	RunnerMayBeActive bool
}

func (e *WorkerStartError) Error() string { return e.Err.Error() }
func (e *WorkerStartError) Unwrap() error { return e.Err }

func RunnerStartMayBeActive(err error) bool {
	typed, ok := errors.AsType[*WorkerStartError](err)
	return !ok || typed.RunnerMayBeActive
}

type WorkerRuntime interface {
	List(context.Context) ([]model.Worker, error)
	Start(context.Context, StartWorkerRequest) (model.Worker, error)
	RemoveIfIdle(context.Context, string) (bool, error)
}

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

type PresenceMonitor interface {
	InputIdle() (time.Duration, error)
}

type EngineMemoryProbe interface {
	EngineMemoryTotal(context.Context) (uint64, error)
}

type unknownEngineMemory struct{}

func (unknownEngineMemory) EngineMemoryTotal(context.Context) (uint64, error) { return 0, nil }

type LogEvent struct {
	At           time.Time
	Code         string
	Message      string
	Cause        string
	Source       string
	PoolID       string
	WorkerID     string
	ResourceGate *ResourceGateLogFields
}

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
