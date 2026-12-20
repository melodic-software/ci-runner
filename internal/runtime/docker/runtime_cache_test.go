package docker

import (
	"context"
	"sync/atomic"
	"testing"

	"github.com/moby/moby/client"

	"github.com/melodic-software/ci-runner/internal/config"
	"github.com/melodic-software/ci-runner/internal/controller"
	"github.com/melodic-software/ci-runner/internal/model"
	"github.com/melodic-software/ci-runner/internal/scaleset"
)

type countingInspectEngine struct {
	*fakeEngine
	inspectCalls atomic.Int32
	copyCalls    atomic.Int32
}

func (e *countingInspectEngine) ContainerInspect(ctx context.Context, id string, options client.ContainerInspectOptions) (client.ContainerInspectResult, error) {
	e.inspectCalls.Add(1)
	return e.fakeEngine.ContainerInspect(ctx, id, options)
}

func (e *countingInspectEngine) CopyFromContainer(ctx context.Context, id string, options client.CopyFromContainerOptions) (client.CopyFromContainerResult, error) {
	e.copyCalls.Add(1)
	return e.fakeEngine.CopyFromContainer(ctx, id, options)
}

func TestListContainersCachesImmutableMemoryLimitAndMonotonicBusyState(t *testing.T) {
	t.Parallel()
	base := newFakeEngine()
	engine := &countingInspectEngine{fakeEngine: base}
	runtime, err := New(engine, testOptions(&memoryArtifacts{}))
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = runtime.Close() }()

	ctx := context.Background()
	started, err := runtime.Start(ctx, controller.StartWorkerRequest{
		PoolID:       "org",
		Name:         "runner-started",
		ResourceTier: "default",
		JITConfig:    scaleset.NewRunnerJITConfig([]byte("jit-token"), 101),
		Limits:       config.Worker{CPUs: 2, Memory: 8 << 30, MemorySwap: 8 << 30, PIDs: 1024},
	})
	if err != nil {
		t.Fatal(err)
	}
	if cachedLimit, ok := runtime.cachedMemoryLimit(started.ID); !ok || cachedLimit != 8<<30 {
		t.Fatalf("Start() did not pre-cache memory limit: got %d, %t; want %d, true", cachedLimit, ok, int64(8<<30))
	}

	base.mu.Lock()
	delete(base.containers, started.ID)
	base.containers["adopted-busy"] = &fakeContainer{
		id:          "adopted-busy",
		state:       "running",
		hookState:   "busy",
		memoryLimit: 8 << 30,
		labels: map[string]string{
			managedLabel:    "true",
			hostLabel:       "melo-desk-001",
			poolLabel:       "org",
			workerNameLabel: "runner-busy",
			runnerIDLabel:   "101",
		},
	}
	base.containers["adopted-idle"] = &fakeContainer{
		id:          "adopted-idle",
		state:       "running",
		hookState:   "idle",
		memoryLimit: 4 << 30,
		labels: map[string]string{
			managedLabel:    "true",
			hostLabel:       "melo-desk-001",
			poolLabel:       "org",
			workerNameLabel: "runner-adopted",
			runnerIDLabel:   "102",
		},
	}
	base.mu.Unlock()

	if err := runtime.Close(); err != nil {
		t.Fatal(err)
	}
	runtime, err = New(engine, testOptions(&memoryArtifacts{}))
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = runtime.Close() }()

	engine.inspectCalls.Store(0)
	engine.copyCalls.Store(0)

	for i := range 3 {
		workers, err := runtime.ListSnapshot(ctx)
		if err != nil {
			t.Fatalf("snapshot %d: %v", i, err)
		}
		if len(workers) != 2 {
			t.Fatalf("snapshot %d workers = %d, want 2", i, len(workers))
		}
		for _, w := range workers {
			if w.ID == "adopted-busy" && (w.State != model.WorkerBusy || w.MemoryLimitBytes != 8<<30) {
				t.Fatalf("busy worker = %+v, want busy with 8 GiB limit", w)
			}
			if w.ID == "adopted-idle" && (w.State != model.WorkerIdle || w.MemoryLimitBytes != 4<<30) {
				t.Fatalf("adopted worker = %+v, want idle with 4 GiB limit", w)
			}
		}
	}

	if got := engine.inspectCalls.Load(); got != 2 {
		t.Fatalf("ContainerInspect calls = %d, want 2 (1 cached per running container across 3 snapshots)", got)
	}
	if got := engine.copyCalls.Load(); got != 4 {
		t.Fatalf("CopyFromContainer calls = %d, want 4 (1 cached for busy container + 3 live reads for idle container)", got)
	}

	base.mu.Lock()
	base.containers["adopted-idle"].hookState = "busy"
	base.mu.Unlock()
	engine.copyCalls.Store(0)

	for range 3 {
		workers, err := runtime.ListSnapshot(ctx)
		if err != nil {
			t.Fatal(err)
		}
		for _, w := range workers {
			if w.State != model.WorkerBusy {
				t.Fatalf("worker %s state = %s, want busy", w.ID, w.State)
			}
		}
	}
	if got := engine.copyCalls.Load(); got != 1 {
		t.Fatalf("CopyFromContainer calls after idle->busy transition = %d, want 1", got)
	}
}
