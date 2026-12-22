package app

import (
	"context"
	"errors"
	"net"
	"testing"
	"time"

	"github.com/melodic-software/ci-runner/internal/config"
	"github.com/melodic-software/ci-runner/internal/control"
	"github.com/melodic-software/ci-runner/internal/controller"
	"github.com/melodic-software/ci-runner/internal/jobindex"
	"github.com/melodic-software/ci-runner/internal/model"
	"github.com/melodic-software/ci-runner/internal/scaleset"
	statepkg "github.com/melodic-software/ci-runner/internal/state"
)

type wedgedScaleSet struct {
	entered chan struct{}
	release chan struct{}
}

func (s *wedgedScaleSet) Ensure(context.Context, scaleset.Definition, *scaleset.Identity) (scaleset.Identity, error) {
	select {
	case <-s.entered:
	default:
		close(s.entered)
	}
	<-s.release
	return scaleset.Identity{}, errors.New("unblocked")
}

func (*wedgedScaleSet) Statistics(context.Context, scaleset.Identity, int) (scaleset.Statistics, error) {
	return scaleset.Statistics{}, nil
}

func (*wedgedScaleSet) CreateJITConfig(context.Context, scaleset.Identity, string) (scaleset.JITConfig, error) {
	return scaleset.JITConfig{}, nil
}

func (*wedgedScaleSet) RunnerRegistered(context.Context, string, int64, string) (bool, error) {
	return true, nil
}

func (*wedgedScaleSet) RemoveRunner(context.Context, string, int64) error { return nil }
func (*wedgedScaleSet) Close(context.Context) error                       { return nil }

type noopWorkerRuntime struct{}

func (noopWorkerRuntime) List(context.Context) ([]model.Worker, error) { return nil, nil }
func (noopWorkerRuntime) Start(context.Context, controller.StartWorkerRequest) (model.Worker, error) {
	return model.Worker{}, nil
}
func (noopWorkerRuntime) RemoveIfIdle(context.Context, string) (bool, error) { return true, nil }
func (noopWorkerRuntime) Close() error                                       { return nil }

type noopDesktop struct{}

func (noopDesktop) Status(context.Context) (model.DesktopStatus, error) {
	return model.DesktopStatus{DesktopRunning: true, EngineReachable: true}, nil
}
func (noopDesktop) Start(context.Context, time.Duration) error { return nil }
func (noopDesktop) Stop(context.Context, time.Duration) error  { return nil }
func (noopDesktop) ShutdownAllWSL(context.Context) error       { return nil }

type noopPower struct{}

func (noopPower) Snapshot(context.Context) (model.PowerSnapshot, error) {
	return model.PowerSnapshot{ACConnected: true}, nil
}

type noopResources struct{}

func (noopResources) Snapshot(context.Context) (model.ResourceSnapshot, error) {
	return model.ResourceSnapshot{TotalMemoryBytes: 64 << 30, AvailableMemoryBytes: 32 << 30, CPUUtilizationPercent: 10}, nil
}

type memoryStateStore struct{}

func (memoryStateStore) LoadDesired(context.Context) (model.DesiredState, error) {
	return model.DesiredState{SchemaVersion: 1, Mode: model.ModeEnabled}, nil
}
func (memoryStateStore) SaveDesired(context.Context, model.DesiredState) error { return nil }
func (memoryStateStore) LoadObserved(context.Context) (model.ObservedState, error) {
	return model.ObservedState{}, statepkg.ErrNotFound
}
func (memoryStateStore) SaveObserved(context.Context, model.ObservedState) error { return nil }
func (memoryStateStore) QuarantineObserved(context.Context, time.Time) (string, error) {
	return "", nil
}

type noopJobs struct{}

func (noopJobs) Load(context.Context) (jobindex.Catalog, error) { return jobindex.Catalog{}, nil }

type stubListener struct {
	closed chan struct{}
}

func (l *stubListener) Accept() (net.Conn, error) {
	<-l.closed
	return nil, net.ErrClosed
}
func (l *stubListener) Close() error {
	select {
	case <-l.closed:
	default:
		close(l.closed)
	}
	return nil
}
func (l *stubListener) Addr() net.Addr { return &net.TCPAddr{} }

func loopTestConfig() config.Config {
	return config.Config{
		SchemaVersion: 1,
		Host:          config.Host{ID: "host-a", RunnerNamePrefix: "host-a"},
		Paths: config.Paths{
			Secrets:     `C:\ci-runner\secrets`,
			State:       `C:\ci-runner\state`,
			Logs:        `C:\ci-runner\logs`,
			Diagnostics: `C:\ci-runner\diag`,
		},
		Release: config.Release{
			CompatibilityManifest: `C:\ci-runner\compatibility.json`,
		},
		WorkerImage: config.WorkerImage{
			PullTimeout: config.Duration{Duration: time.Minute},
		},
		GitHub: config.GitHub{
			RequestTimeout: config.Duration{Duration: time.Second},
			Retry: config.Retry{
				Initial:     config.Duration{Duration: time.Millisecond},
				Maximum:     config.Duration{Duration: 10 * time.Millisecond},
				Multiplier:  2,
				JitterRatio: 0,
				MaxAttempts: 1,
			},
			Targets: []config.Target{{
				ID:             "org",
				Scope:          config.ScopeOrganization,
				URL:            "https://github.com/melodic-software",
				ClientID:       "Iv23li0123456789abcd",
				InstallationID: 1,
				SecretID:       "org",
				RunnerGroup:    "Default",
				ScaleSetName:   "test-runners",
				Labels:         []string{"test-runners"},
				MaxCapacity:    1,
				WarmIdle:       0,
				Priority:       1,
			}},
		},
		Controller: config.Controller{
			ReconcileInterval:    config.Duration{Duration: 10 * time.Millisecond},
			ShutdownPollInterval: config.Duration{Duration: 50 * time.Millisecond},
			LocalProbeTimeout:    config.Duration{Duration: time.Second},
			StartupTimeout:       config.Duration{Duration: time.Second},
		},
		Resources: config.Resources{
			MaximumConcurrentWorkers:  1,
			CPUBlockPercent:           85,
			CPUResumePercent:          70,
			CPUObservationWindow:      config.Duration{Duration: time.Second},
			CPUHysteresisWindow:       config.Duration{Duration: time.Second},
			MinimumAvailableMemoryPct: 10,
			Worker:                    config.Worker{CPUs: 2, Memory: 4 << 30, MemorySwap: 4 << 30, PIDs: 512},
		},
		Power: config.Power{
			Policy:         config.PowerACOnly,
			StableACWindow: config.Duration{Duration: time.Second},
		},
		Drain: config.Drain{
			IdleConfirmationWindow: config.Duration{Duration: time.Millisecond},
			WarningAfter:           config.Duration{Duration: time.Minute},
		},
		DockerDesktop: config.DockerDesktop{
			StartTimeout: config.Duration{Duration: time.Second},
			StopTimeout:  config.Duration{Duration: time.Second},
		},
		Logs: config.Logs{
			CleanupEvery:              config.Duration{Duration: time.Hour},
			WorkerFinalizationTimeout: config.Duration{Duration: time.Minute},
			RawDiagnosticMaxInput:     1 << 20,
			Controller:                config.LogClass{MaxFileSize: 1 << 20, Retention: config.Duration{Duration: time.Hour}, TotalCap: 2 << 20},
			Diagnostics:               config.LogClass{MaxFileSize: 1 << 20, Retention: config.Duration{Duration: time.Hour}, TotalCap: 2 << 20},
			Docker:                    config.DockerLogs{Driver: "local", MaxSize: 1 << 20, MaxFiles: 2},
		},
	}
}

func TestRunControllerLoopHonorsStepDrainGraceOnShutdown(t *testing.T) {
	t.Parallel()
	cfg := loopTestConfig()

	wedged := &wedgedScaleSet{entered: make(chan struct{}), release: make(chan struct{})}
	defer close(wedged.release)

	rec, err := controller.NewReconciler(cfg, "1.0.0", controller.Dependencies{
		ScaleSets: wedged,
		Workers:   noopWorkerRuntime{},
		Desktop:   noopDesktop{},
		Power:     noopPower{},
		Resources: noopResources{},
		State:     memoryStateStore{},
		Jobs:      noopJobs{},
		Logs:      controller.DiscardLogSink{},
	})
	if err != nil {
		t.Fatal(err)
	}
	handler, err := controller.NewControlHandler(rec, 42)
	if err != nil {
		t.Fatal(err)
	}
	srv, err := control.NewServer(&stubListener{closed: make(chan struct{})}, handler)
	if err != nil {
		t.Fatal(err)
	}

	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() {
		done <- runControllerLoop(ctx, controllerLoopDeps{
			cfg:                    cfg,
			reconciler:             rec,
			handler:                handler,
			server:                 srv,
			logs:                   controller.DiscardLogSink{},
			stepDrainGraceOverride: 25 * time.Millisecond,
		})
	}()

	<-wedged.entered
	cancel()

	select {
	case err := <-done:
		if !errors.Is(err, errReconcileStepAbandoned) {
			t.Fatalf("runControllerLoop err = %v, want errReconcileStepAbandoned", err)
		}
	case <-time.After(500 * time.Millisecond):
		t.Fatal("runControllerLoop hung indefinitely on shutdown while Step was wedged")
	}
}
