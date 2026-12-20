package controller

import (
	"context"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/melodic-software/ci-runner/internal/model"
	"github.com/melodic-software/ci-runner/internal/scaleset"
)

type asymmetricPollScaleSet struct {
	scaleset.Client
	mu           sync.Mutex
	scaleSetPool map[int64]string
	idlePool     string
	idleEntered  chan struct{}
	idleOnce     sync.Once
	idleCanceled atomic.Bool
}

func (s *asymmetricPollScaleSet) Ensure(ctx context.Context, definition scaleset.Definition, previous *scaleset.Identity) (scaleset.Identity, error) {
	id, err := s.Client.Ensure(ctx, definition, previous)
	if err == nil {
		s.mu.Lock()
		if s.scaleSetPool == nil {
			s.scaleSetPool = map[int64]string{}
		}
		s.scaleSetPool[id.ScaleSetID] = definition.TargetID
		s.mu.Unlock()
	}
	return id, err
}

func (s *asymmetricPollScaleSet) Statistics(ctx context.Context, identity scaleset.Identity, maxCapacity int) (scaleset.Statistics, error) {
	s.mu.Lock()
	poolID := s.scaleSetPool[identity.ScaleSetID]
	s.mu.Unlock()
	if poolID == s.idlePool {
		s.idleOnce.Do(func() { close(s.idleEntered) })
		<-ctx.Done()
		s.idleCanceled.Store(true)
		return scaleset.Statistics{}, ctx.Err()
	}
	return s.Client.Statistics(ctx, identity, maxCapacity)
}

func TestMultiPoolDemandPreemptsIdleSiblingLongPoll(t *testing.T) {
	t.Parallel()
	h := competingPools(t)
	h.controller.config.Resources.MaximumConcurrentWorkers = 4
	for i := range h.controller.config.GitHub.Targets {
		h.controller.config.GitHub.Targets[i].WarmIdle = 0
		h.controller.config.GitHub.Targets[i].MaxCapacity = 2
	}
	h.scaleSets.Stats["statistics:1"] = scaleset.Statistics{TotalAssignedJobs: 1}
	asymmetric := &asymmetricPollScaleSet{
		Client:      h.scaleSets,
		idlePool:    "review",
		idleEntered: make(chan struct{}),
	}
	h.controller.deps.ScaleSets = asymmetric

	ctx, cancel := context.WithTimeout(context.Background(), 500*time.Millisecond)
	defer cancel()
	result, err := h.controller.Step(ctx)
	if err != nil {
		t.Fatalf("Step failed or timed out behind idle sibling poll: %v", err)
	}
	if !asymmetric.idleCanceled.Load() {
		t.Fatal("idle sibling long-poll was not preempted when peer pool reported demand")
	}
	requests := h.runtime.startRequests()
	if len(requests) != 1 || requests[0].PoolID != "org" {
		t.Fatalf("start requests = %#v, want 1 start for org immediately", requests)
	}
	if result.Observed.Phase != model.PhaseReady {
		t.Fatalf("observed phase = %s, problems = %#v, want PhaseReady with no degraded error", result.Observed.Phase, result.Observed.Problems)
	}
	for _, pool := range result.Observed.Pools {
		if pool.ID == "review" && pool.ZeroCapacityConfirmations != 0 {
			t.Fatalf("preempted idle pool falsely recorded zero confirmation: %#v", pool)
		}
	}
}

type countingDesktop struct {
	DesktopManager
	statusCalls atomic.Int32
}

func (d *countingDesktop) Status(ctx context.Context) (model.DesktopStatus, error) {
	d.statusCalls.Add(1)
	return d.DesktopManager.Status(ctx)
}

type countingResources struct {
	ResourceMonitor
	calls atomic.Int32
}

func (r *countingResources) Snapshot(ctx context.Context) (model.ResourceSnapshot, error) {
	r.calls.Add(1)
	return r.ResourceMonitor.Snapshot(ctx)
}

type countingRuntime struct {
	*testRuntime
	listCalls         atomic.Int32
	listSnapshotCalls atomic.Int32
}

func (r *countingRuntime) List(ctx context.Context) ([]model.Worker, error) {
	r.listCalls.Add(1)
	return r.testRuntime.List(ctx)
}

func (r *countingRuntime) ListSnapshot(ctx context.Context) ([]model.Worker, error) {
	r.listSnapshotCalls.Add(1)
	return r.testRuntime.List(ctx)
}

func TestBurstStartProbesHostAndDockerOncePerBatch(t *testing.T) {
	t.Parallel()
	h := newHarness(t, model.ModeEnabled)
	h.controller.config.Resources.MaximumConcurrentWorkers = 4
	h.controller.config.GitHub.Targets[0].MaxCapacity = 4
	h.controller.config.GitHub.Targets[0].WarmIdle = 4
	h.controller.deps.Resources = staticResources{snapshot: model.ResourceSnapshot{
		TotalMemoryBytes: 64 << 30, AvailableMemoryBytes: 64 << 30, CPUUtilizationPercent: 10,
	}}

	desktop := &countingDesktop{DesktopManager: h.desktop}
	resources := &countingResources{ResourceMonitor: h.controller.deps.Resources}
	runtime := &countingRuntime{testRuntime: h.runtime}
	h.controller.deps.Desktop = desktop
	h.controller.deps.Resources = resources
	h.controller.deps.Workers = runtime

	result, err := h.controller.Step(context.Background())
	if err != nil {
		t.Fatalf("Step error: %v", err)
	}
	if got := h.runtime.startCount(); got != 4 {
		t.Fatalf("started workers = %d, want 4", got)
	}
	if result.Observed.Phase != model.PhaseReady {
		t.Fatalf("observed phase = %s, want PhaseReady", result.Observed.Phase)
	}
	if got := desktop.statusCalls.Load(); got > 3 {
		t.Fatalf("Desktop.Status calls = %d, want <= 3 (step start + 1 batch probe + final status)", got)
	}
	if got := runtime.listSnapshotCalls.Load(); got > 4 {
		t.Fatalf("ListSnapshot calls = %d, want <= 4 (1 batch probe + pre/post/final refreshes)", got)
	}
	if got := resources.calls.Load(); got > 9 {
		t.Fatalf("Resources.Snapshot calls = %d, want <= 9 (1 step start + pre/post-JIT per worker)", got)
	}
}

type dropMemoryOnJITScaleSet struct {
	scaleset.Client
	resources *mutableResources
	dropped   bool
}

func (s *dropMemoryOnJITScaleSet) CreateJITConfig(ctx context.Context, identity scaleset.Identity, name string) (scaleset.JITConfig, error) {
	jit, err := s.Client.CreateJITConfig(ctx, identity, name)
	if err == nil && !s.dropped {
		s.dropped = true
		s.resources.set(model.ResourceSnapshot{
			TotalMemoryBytes:      64 << 30,
			AvailableMemoryBytes:  1 << 30,
			CPUUtilizationPercent: 10,
		})
	}
	return jit, err
}

func TestPostJITResourceContractionDeregistersUnusedRunner(t *testing.T) {
	t.Parallel()
	h := newHarness(t, model.ModeEnabled)
	resources := &mutableResources{snapshot: model.ResourceSnapshot{
		TotalMemoryBytes:      64 << 30,
		AvailableMemoryBytes:  64 << 30,
		CPUUtilizationPercent: 10,
	}}
	h.controller.deps.Resources = resources
	h.controller.deps.ScaleSets = &dropMemoryOnJITScaleSet{
		Client:    h.scaleSets,
		resources: resources,
	}

	if _, err := h.controller.Step(context.Background()); err != nil {
		t.Fatalf("Step error: %v", err)
	}
	if got := h.runtime.startCount(); got != 0 {
		t.Fatalf("started workers = %d, want 0 after post-JIT memory drop", got)
	}
	removed := 0
	for _, call := range h.scaleSets.SnapshotCalls() {
		if call.Operation == "remove-runner" {
			removed++
		}
	}
	if removed != 1 {
		t.Fatalf("deregistered unused JIT runners = %d, want 1", removed)
	}
}
