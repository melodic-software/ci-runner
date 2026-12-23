package app

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/melodic-software/ci-runner/internal/config"
	"github.com/melodic-software/ci-runner/internal/control"
	"github.com/melodic-software/ci-runner/internal/controller"
	"github.com/melodic-software/ci-runner/internal/model"
)

const (
	testServerExitReason = "control server exited unexpectedly"
	testStuckMessage     = "reconcile step did not release its lock within 25ms of cancellation; exiting so the scheduled task restarts the controller"
)

type recordingLogSink struct{ events chan controller.LogEvent }

func (s recordingLogSink) Write(_ context.Context, event controller.LogEvent) error {
	s.events <- event
	return nil
}

func (s recordingLogSink) await(t *testing.T, code string) controller.LogEvent {
	t.Helper()
	deadline := time.After(10 * time.Second)
	for {
		select {
		case event := <-s.events:
			if event.Code == code {
				return event
			}
		case <-deadline:
			t.Fatalf("no %q log event", code)
		}
	}
}

type checkingReceiptWriter struct{}

func (checkingReceiptWriter) SaveRestartReceipt(_ context.Context, receipt model.RestartReceipt) error {
	if receipt.RequestID != "restart-1" || receipt.ProcessID != 42 || receipt.Version != "1.0.0" {
		return fmt.Errorf("unexpected receipt %#v", receipt)
	}
	return nil
}

type loopHarness struct {
	handler  *controller.ControlHandler
	listener *stubListener
	logs     recordingLogSink
	wedged   *wedgedScaleSet
	cancel   context.CancelFunc
	done     chan error
}

func startLoop(t *testing.T, cfg config.Config, grace time.Duration) *loopHarness {
	t.Helper()
	harness := &loopHarness{
		listener: &stubListener{closed: make(chan struct{})},
		logs:     recordingLogSink{events: make(chan controller.LogEvent, 4096)},
		wedged:   &wedgedScaleSet{entered: make(chan struct{}), release: make(chan struct{})},
		done:     make(chan error, 1),
	}
	reconciler, err := controller.NewReconciler(cfg, "1.0.0", controller.Dependencies{
		ScaleSets: harness.wedged,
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
	harness.handler, err = controller.NewControlHandler(reconciler, 42)
	if err != nil {
		t.Fatal(err)
	}
	server, err := control.NewServer(harness.listener, harness.handler)
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	harness.cancel = cancel
	t.Cleanup(cancel)
	go func() {
		harness.done <- runControllerLoop(ctx, controllerLoopDeps{
			cfg:                    cfg,
			reconciler:             reconciler,
			handler:                harness.handler,
			server:                 server,
			logs:                   harness.logs,
			restartReceipts:        checkingReceiptWriter{},
			processID:              42,
			version:                "1.0.0",
			stepDrainGraceOverride: grace,
		})
	}()
	return harness
}

func (h *loopHarness) result(t *testing.T) error {
	t.Helper()
	select {
	case err := <-h.done:
		return err
	case <-time.After(10 * time.Second):
		t.Fatal("runControllerLoop did not return")
		return nil
	}
}

func (h *loopHarness) requestRestart(t *testing.T) {
	t.Helper()
	response := h.handler.Handle(context.Background(), control.Request{
		SchemaVersion: control.SchemaVersion,
		RequestID:     "restart-1",
		Operation:     control.OperationShutdown,
		Shutdown: &control.ShutdownRequest{
			Reason: "test restart", ExpectedProcessID: 42, ExpectedVersion: "1.0.0", RestartViaTaskScheduler: true,
		},
	})
	if !response.OK {
		t.Fatalf("restart request rejected: %s", response.Error)
	}
	h.handler.CommitShutdown("restart-1")
}

var loopStopCases = []struct {
	reason string
	stop   func(*testing.T, *loopHarness)
	want   error
}{
	{reason: "process interrupt", stop: func(_ *testing.T, h *loopHarness) { h.cancel() }, want: controller.ErrShutdownDegraded},
	{reason: testServerExitReason, stop: func(_ *testing.T, h *loopHarness) { _ = h.listener.Close() }, want: controller.ErrShutdownDegraded},
	{reason: "test restart", stop: func(t *testing.T, h *loopHarness) { h.requestRestart(t) }, want: ErrControllerRestartRequested},
}

func watchdogTestConfig() config.Config {
	cfg := loopTestConfig()
	cfg.WorkerImage.PullTimeout.Duration = time.Millisecond
	cfg.GitHub.RequestTimeout.Duration = time.Microsecond
	cfg.GitHub.Retry.Initial.Duration = time.Microsecond
	cfg.GitHub.Retry.Maximum.Duration = time.Microsecond
	cfg.DockerDesktop.StartTimeout.Duration = 10 * time.Millisecond
	cfg.DockerDesktop.StopTimeout.Duration = 10 * time.Millisecond
	return cfg
}

func TestRunControllerLoopStopsInEveryPhase(t *testing.T) {
	t.Parallel()
	betweenSteps := loopTestConfig()
	betweenSteps.Controller.ReconcileInterval.Duration = time.Minute
	for phase, setup := range map[string]struct {
		cfg   config.Config
		reach func(*testing.T, *loopHarness)
	}{
		"between steps": {cfg: betweenSteps, reach: func(t *testing.T, h *loopHarness) {
			close(h.wedged.release)
			h.logs.await(t, "reconcile-error")
		}},
		"during step": {cfg: loopTestConfig(), reach: func(_ *testing.T, h *loopHarness) { <-h.wedged.entered }},
		"after watchdog timeout": {cfg: watchdogTestConfig(), reach: func(t *testing.T, h *loopHarness) {
			h.logs.await(t, "reconcile-watchdog-timeout")
		}},
	} {
		for _, tc := range loopStopCases {
			t.Run(phase+"/"+tc.reason, func(t *testing.T) {
				t.Parallel()
				harness := startLoop(t, setup.cfg, 5*time.Second)
				setup.reach(t, harness)
				tc.stop(t, harness)
				if phase != "between steps" {
					time.Sleep(50 * time.Millisecond)
					close(harness.wedged.release)
				}
				if got := harness.logs.await(t, "controller-draining").Message; got != tc.reason {
					t.Fatalf("drain reason = %q, want %q", got, tc.reason)
				}
				err := harness.result(t)
				if !errors.Is(err, tc.want) || strings.HasPrefix(err.Error(), testServerExitReason+"\n") != (tc.reason == testServerExitReason) {
					t.Fatalf("loop error = %v, want %v", err, tc.want)
				}
			})
		}
	}
}

func TestRunControllerLoopAbandonsStuckStep(t *testing.T) {
	t.Parallel()
	for name, tc := range map[string]struct {
		cfg     config.Config
		trigger func(*testing.T, *loopHarness)
		want    string
	}{
		"interrupted":       {cfg: loopTestConfig(), trigger: func(_ *testing.T, h *loopHarness) { h.cancel() }, want: errReconcileStepAbandoned.Error()},
		"server exited":     {cfg: loopTestConfig(), trigger: func(_ *testing.T, h *loopHarness) { _ = h.listener.Close() }, want: testServerExitReason + "\n" + errReconcileStepAbandoned.Error()},
		"watchdog timeout":  {cfg: watchdogTestConfig(), trigger: func(*testing.T, *loopHarness) {}, want: errReconcileStepAbandoned.Error()},
		"watchdog and exit": {cfg: watchdogTestConfig(), trigger: func(t *testing.T, h *loopHarness) { h.logs.await(t, "reconcile-watchdog-timeout"); h.cancel() }, want: errReconcileStepAbandoned.Error()},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			harness := startLoop(t, tc.cfg, 25*time.Millisecond)
			t.Cleanup(func() { close(harness.wedged.release) })
			<-harness.wedged.entered
			tc.trigger(t, harness)
			if got := harness.logs.await(t, "reconcile-watchdog-stuck").Message; got != testStuckMessage {
				t.Fatalf("stuck message = %q", got)
			}
			if err := harness.result(t); err == nil || err.Error() != tc.want {
				t.Fatalf("stuck error = %v, want %q", err, tc.want)
			}
		})
	}
}

func TestRunControllerLoopReportsServerExitWhenStepStaysStuckAfterWatchdog(t *testing.T) {
	t.Parallel()
	harness := startLoop(t, watchdogTestConfig(), time.Second)
	t.Cleanup(func() { close(harness.wedged.release) })
	harness.logs.await(t, "reconcile-watchdog-timeout")
	_ = harness.listener.Close()
	harness.logs.await(t, "reconcile-watchdog-stuck")
	err := harness.result(t)
	if want := testServerExitReason + "\n" + errReconcileStepAbandoned.Error(); err == nil || err.Error() != want {
		t.Fatalf("stuck error = %v, want %q", err, want)
	}
}

func TestRunControllerLoopClosesServerBeforeAbandoningStep(t *testing.T) {
	t.Parallel()
	harness := startLoop(t, watchdogTestConfig(), time.Millisecond)
	t.Cleanup(func() { close(harness.wedged.release) })
	if err := harness.result(t); !errors.Is(err, errReconcileStepAbandoned) {
		t.Fatalf("stuck error = %v, want %v", err, errReconcileStepAbandoned)
	}
	select {
	case <-harness.listener.closed:
	default:
		t.Fatal("control listener was still open when the loop returned")
	}
}
