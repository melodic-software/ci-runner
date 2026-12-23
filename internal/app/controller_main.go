package app

import (
	"context"
	"errors"
	"fmt"
	"io"
	"math"
	"os"
	"time"

	"github.com/melodic-software/ci-runner/internal/buildinfo"
	"github.com/melodic-software/ci-runner/internal/config"
	"github.com/melodic-software/ci-runner/internal/control"
	"github.com/melodic-software/ci-runner/internal/controller"
	"github.com/melodic-software/ci-runner/internal/host"
	"github.com/melodic-software/ci-runner/internal/jobindex"
	"github.com/melodic-software/ci-runner/internal/model"
	"github.com/melodic-software/ci-runner/internal/scaleset"
	"github.com/melodic-software/ci-runner/internal/secret"
	statefs "github.com/melodic-software/ci-runner/internal/state/fs"
	"github.com/melodic-software/ci-runner/internal/telemetry"
)

// ControllerRestartExitCode is emitted only after the authenticated restart
// drain and durable receipt commit both succeed. The CLI requires this exact
// code in addition to the receipt before it may start the scheduled task.
const ControllerRestartExitCode uint32 = 75

var ErrControllerRestartRequested = errors.New("controller restart requested after graceful drain")

type restartReceiptWriter interface {
	SaveRestartReceipt(context.Context, model.RestartReceipt) error
}

// RunControllerMain composes the native Windows controller. It returns nil
// only after a clean transient drain has closed the message sessions and Docker
// runtime; it never changes the user's persisted desired mode.
func RunControllerMain(ctx context.Context, args []string, errOut io.Writer) error {
	configPath, remaining, err := resolveConfigArgument(args)
	if err != nil {
		return err
	}
	if len(remaining) != 0 {
		return errors.New("usage: ci-runner-controller [--config ABSOLUTE_PATH]")
	}
	cfg, err := loadConfiguration(configPath)
	if err != nil {
		return err
	}
	acl := secret.NewAccessController()
	for _, directory := range []string{cfg.Paths.State, controllerLogDirectory(cfg), workerLogDirectory(cfg), cfg.Paths.Diagnostics} {
		if err := preparePrivateRuntimeDirectory(directory, acl); err != nil {
			return err
		}
	}
	if err := ensureNoReparsePoints(cfg.Paths.Secrets); err != nil {
		return fmt.Errorf("verify secret directory path: %w", err)
	}
	if err := acl.Verify(cfg.Paths.Secrets); err != nil {
		return fmt.Errorf("verify secret directory ACL: %w", err)
	}
	logs, err := host.NewJSONLogSink(controllerLogDirectory(cfg), cfg.Logs.Controller, cfg.Logs.CleanupEvery.Duration, acl)
	if err != nil {
		return err
	}
	defer func() {
		_ = logs.Close()
	}()
	logEvent := func(code, message string) {
		writeControllerLog(logs, code, message)
	}
	for _, warning := range cfg.Warnings {
		logEvent("config-warning", warning)
	}
	fail := func(code string, err error) error {
		if err != nil {
			logEvent(code, err.Error())
		}
		return err
	}
	telemetryOptions := telemetry.Options{
		HostID: cfg.Host.ID, Version: buildinfo.Version,
		OnExportNotice: func(notice telemetry.ExportNotice) {
			switch notice.Kind {
			case telemetry.ExportNoticeUnreachable:
				if notice.Err != nil {
					logEvent("telemetry-export-unreachable", notice.Err.Error())
				}
			case telemetry.ExportNoticeDegradedSummary:
				message := "OTLP export still failing"
				if notice.Err != nil {
					message = notice.Err.Error()
				}
				if notice.Suppressed > 0 {
					message = fmt.Sprintf("%s (%d suppressed export failures since last notice)", message, notice.Suppressed)
				}
				logEvent("telemetry-export-degraded", message)
			case telemetry.ExportNoticeRestored:
				logEvent("telemetry-export-restored", "OTLP export resumed")
			default:
				if notice.Err != nil {
					logEvent("telemetry-export-error", notice.Err.Error())
				}
			}
		},
	}
	if cfg.Telemetry.Enabled() {
		telemetryOptions.Export = &telemetry.ExportConfig{
			Endpoint: cfg.Telemetry.Endpoint, Protocol: cfg.Telemetry.Protocol,
			Traces: cfg.Telemetry.Traces, Metrics: cfg.Telemetry.Metrics,
			MetricExportInterval: cfg.Telemetry.MetricExportInterval.Duration,
			MetricExportTimeout:  cfg.Telemetry.MetricExportTimeout.Duration,
		}
	}
	telemetryProvider, telemetryProblems := telemetry.NewFromEnv(ctx, telemetryOptions)
	for _, telemetryErr := range telemetryProblems {
		logEvent("telemetry-configuration-error", telemetryErr.Error())
	}
	defer func() {
		shutdownContext, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		if shutdownErr := telemetryProvider.Shutdown(shutdownContext); shutdownErr != nil {
			logEvent("telemetry-shutdown-error", shutdownErr.Error())
		}
	}()

	manifest, err := LoadCompatibilityManifest(cfg.Release.CompatibilityManifest, buildinfo.Version)
	if err != nil {
		return fail("compatibility-manifest-error", err)
	}
	locker, err := statefs.NewPlatformLocker(cfg.Paths.State)
	if err != nil {
		return fail("state-mutex-error", err)
	}
	store, err := statefs.New(cfg.Paths.State, locker, acl)
	if err != nil {
		return fail("state-store-error", err)
	}
	jobLocker, err := statefs.NewPlatformLocker(jobindex.LockScope(cfg.Paths.State))
	if err != nil {
		return fail("job-index-mutex-error", err)
	}
	jobs, err := jobindex.NewFileStore(cfg.Paths.State, jobLocker, acl)
	if err != nil {
		return fail("job-index-error", err)
	}
	secretStore := secret.Store{Protector: secret.NewDPAPIProtector(), Directory: cfg.Paths.Secrets}
	scaleSets, err := scaleset.NewOfficialClient(scaleset.OfficialOptions{
		HostID: cfg.Host.ID, Version: buildinfo.Version, CommitSHA: manifest.Source.SHA,
		RequestTimeout: cfg.GitHub.RequestTimeout.Duration, Secrets: secretStore,
		Events:   jobindex.EventSink{Store: jobs},
		Observer: telemetryProvider,
	})
	if err != nil {
		return fail("scale-set-client-error", err)
	}
	workers, err := newWorkerRuntime(workerRuntimeOptions{
		cfg:               cfg,
		manifest:          manifest,
		acl:               acl,
		jobs:              jobs,
		telemetryRecorder: telemetryProvider,
		onError: func(runtimeErr error) {
			if runtimeErr != nil {
				logEvent("worker-runtime-error", runtimeErr.Error())
			}
		},
	})
	if err != nil {
		_ = scaleSets.Close(context.Background())
		return fail("docker-runtime-error", err)
	}
	failRuntime := func(code string, err error) error {
		_ = workers.Close()
		_ = scaleSets.Close(context.Background())
		return fail(code, err)
	}
	reconciler, err := controller.NewReconciler(cfg, buildinfo.Version, controller.Dependencies{
		ScaleSets:    scaleSets,
		Workers:      workers,
		Desktop:      host.NewControllerDesktopAdapter(),
		Power:        host.WindowsPowerMonitor{},
		Resources:    &host.WindowsResourceMonitor{},
		Presence:     host.WindowsPresenceMonitor{},
		State:        store,
		Jobs:         jobs,
		Logs:         logs,
		Telemetry:    telemetryProvider,
		EngineMemory: host.NewEngineMemoryProbe(),
		ACL:          acl,
	})
	if err != nil {
		return failRuntime("controller-construction-error", err)
	}
	processID := uint32(os.Getpid())
	handler, err := controller.NewControlHandler(reconciler, processID)
	if err != nil {
		return failRuntime("control-handler-error", err)
	}
	server, err := control.NewCurrentUserServer(handler)
	if err != nil {
		return failRuntime("control-server-error", err)
	}
	logEvent("controller-started", fmt.Sprintf("version=%s host=%s worker=%s", buildinfo.Version, cfg.Host.ID, manifest.WorkerReference()))
	err = runControllerLoop(ctx, controllerLoopDeps{
		cfg:             cfg,
		reconciler:      reconciler,
		handler:         handler,
		server:          server,
		logs:            logs,
		restartReceipts: store,
		processID:       processID,
		version:         buildinfo.Version,
	})
	if err != nil {
		return fail("controller-stopped-with-error", err)
	}
	logEvent("controller-stopped", "graceful shutdown completed")
	return nil
}

func loadConfiguration(path string) (config.Config, error) {
	file, err := os.Open(path)
	if err != nil {
		return config.Config{}, fmt.Errorf("open configuration %q: %w", path, err)
	}
	cfg, loadErr := config.Load(file)
	closeErr := file.Close()
	if err := errors.Join(loadErr, closeErr); err != nil {
		return config.Config{}, fmt.Errorf("load configuration %q: %w", path, err)
	}
	return cfg, nil
}

const reconcileStepMinRetryAttempts = 3

const reconcileStepOpsPerTarget = 4

const reconcileStepJITOpsPerWorker = 2

const reconcileStepRetirementOpsPerWorker = 1

const reconcileStepRegistrationCheckOpsPerWorker = 1

const reconcileStepIdleConfirmationWaitsPerWorker = 1

const reconcileStepUnregisteredRemovalIdleConfirmationWaitsPerWorker = 1

const reconcileStepDesktopStartAttempts = 2

func reconcileStepWorkerImagePullBudget(cfg config.Config) time.Duration {
	return cfg.WorkerImage.PullTimeout.Duration
}

const reconcileStepJITBudgetFloorWorkers = 64

func reconcileStepTimeout(cfg config.Config, effectiveMaxConcurrentWorkers int) time.Duration {
	attempts := max(cfg.GitHub.Retry.MaxAttempts, reconcileStepMinRetryAttempts)
	staticWorkerCap := max(cfg.Resources.MaximumConcurrentWorkers, 1)
	stepOps := reconcileStepOpsPerTarget * max(len(cfg.GitHub.Targets), 1)
	jitOps := saturatingMulInt(reconcileStepJITOpsPerWorker, max(effectiveMaxConcurrentWorkers, reconcileStepJITBudgetFloorWorkers))
	retirementOps := reconcileStepRetirementOpsPerWorker * staticWorkerCap
	registrationCheckOps := reconcileStepRegistrationCheckOpsPerWorker * staticWorkerCap
	totalOps := saturatingAddInt(stepOps, saturatingAddInt(jitOps, saturatingAddInt(retirementOps, registrationCheckOps)))
	totalRetryUnits := saturatingMulInt(totalOps, attempts)
	perAttemptBudget := saturatingAddDuration(cfg.GitHub.RequestTimeout.Duration, maxJitteredBackoff(cfg))
	retryBudget := saturatingScaleDuration(perAttemptBudget, totalRetryUnits)
	githubBudget := saturatingAddDuration(retryBudget, retryBudget/2)
	desktopBudget := saturatingAddDuration(
		saturatingAddDuration(
			saturatingScaleDuration(cfg.DockerDesktop.StartTimeout.Duration, reconcileStepDesktopStartAttempts),
			cfg.DockerDesktop.StopTimeout.Duration,
		),
		reconcileStepWorkerImagePullBudget(cfg),
	)
	idleConfirmationWaits := saturatingMulInt(reconcileStepIdleConfirmationWaitsPerWorker+reconcileStepUnregisteredRemovalIdleConfirmationWaitsPerWorker, staticWorkerCap)
	idleConfirmationBudget := saturatingScaleDuration(cfg.Drain.IdleConfirmationWindow.Duration, idleConfirmationWaits)
	return saturatingAddDuration(saturatingAddDuration(githubBudget, desktopBudget), idleConfirmationBudget)
}

func maxJitteredBackoff(cfg config.Config) time.Duration {
	maximum := cfg.GitHub.Retry.Maximum.Duration
	jitter := float64(maximum) * cfg.GitHub.Retry.JitterRatio
	if jitter >= float64(math.MaxInt64-maximum) {
		return math.MaxInt64
	}
	return maximum + time.Duration(jitter)
}

func saturatingMulInt(left, right int) int {
	if left <= 0 || right <= 0 {
		return 0
	}
	product := left * right
	if product/left != right {
		return math.MaxInt
	}
	return product
}

func saturatingAddInt(left, right int) int {
	if left < 0 || right < 0 {
		return 0
	}
	sum := left + right
	if sum < left {
		return math.MaxInt
	}
	return sum
}

func saturatingScaleDuration(unit time.Duration, count int) time.Duration {
	if unit <= 0 || count <= 0 {
		return 0
	}
	if int64(unit) > math.MaxInt64/int64(count) {
		return math.MaxInt64
	}
	return unit * time.Duration(count)
}

func saturatingAddDuration(left, right time.Duration) time.Duration {
	if left < 0 || right < 0 {
		return 0
	}
	sum := left + right
	if sum < left {
		return math.MaxInt64
	}
	return sum
}

func reconcileStepDrainGrace(cfg config.Config) time.Duration {
	return saturatingAddDuration(
		saturatingAddDuration(cfg.GitHub.RequestTimeout.Duration, cfg.GitHub.Retry.Maximum.Duration),
		controller.StepDetachedPersistDrain,
	)
}

var errReconcileStepAbandoned = errors.New("reconcile step did not release its lock within the watchdog drain grace period")

const maxConsecutiveReconcileStepErrors = 20

var errReconcilePersistentlyFailing = errors.New("every recent reconcile step completed with an error; exiting so the scheduled task restarts the controller")

type stepOutcome struct {
	err            error
	newWorkBlocked bool
}

type reconcileFailureStreak struct{ count int }

func (s *reconcileFailureStreak) observe(outcome stepOutcome) bool {
	if outcome.err == nil || !outcome.newWorkBlocked {
		s.count = 0
		return false
	}
	s.count++
	return s.count >= maxConsecutiveReconcileStepErrors
}

type controllerLoopDeps struct {
	cfg                    config.Config
	reconciler             *controller.Reconciler
	handler                *controller.ControlHandler
	server                 *control.Server
	logs                   controller.LogSink
	restartReceipts        restartReceiptWriter
	processID              uint32
	version                string
	stepDrainGraceOverride time.Duration
}

const controlServerExitedReason = "control server exited unexpectedly"

func writeControllerLog(logs controller.LogSink, code, message string) {
	_ = logs.Write(context.Background(), controller.LogEvent{At: time.Now().UTC(), Code: code, Message: message})
}

func runControllerLoop(ctx context.Context, deps controllerLoopDeps) error {
	cfg := deps.cfg
	reconciler := deps.reconciler
	handler := deps.handler
	server := deps.server
	serverContext, stopServer := context.WithCancel(context.Background())
	defer stopServer()
	serverErrors := make(chan error, 1)
	go func() { serverErrors <- server.Serve(serverContext) }()
	go reconciler.WatchHeartbeat(serverContext)

	logEvent := func(code, message string) { writeControllerLog(deps.logs, code, message) }
	shutdown := func(signal controller.ShutdownSignal, awaitServer bool) error {
		logEvent("controller-draining", signal.Reason)
		shutdownErr := reconciler.Shutdown(context.Background())
		result := errors.Join(shutdownErr, server.Close())
		stopServer()
		if awaitServer {
			select {
			case serveErr := <-serverErrors:
				result = errors.Join(result, serveErr)
			case <-time.After(cfg.Controller.ShutdownPollInterval.Duration):
				result = errors.Join(result, errors.New("control server did not stop after listener close"))
			}
		}
		return completeControllerShutdown(context.Background(), controllerShutdownCompletion{
			shutdownErr:     result,
			signal:          signal,
			restartReceipts: deps.restartReceipts,
			processID:       deps.processID,
			version:         deps.version,
		})
	}
	shutdownOnInterrupt := func() error {
		return shutdown(controller.ShutdownSignal{Reason: "process interrupt"}, true)
	}
	shutdownOnServerExit := func(serveErr error) error {
		return errors.Join(serveErr, shutdown(controller.ShutdownSignal{Reason: controlServerExitedReason}, false))
	}

	stepDrainGrace := reconcileStepDrainGrace(cfg)
	if deps.stepDrainGraceOverride > 0 {
		stepDrainGrace = deps.stepDrainGraceOverride
	}
	abandonStep := func() error {
		logEvent("reconcile-watchdog-stuck", fmt.Sprintf("reconcile step did not release its lock within %s of cancellation; exiting so the scheduled task restarts the controller", stepDrainGrace))
		_ = server.Close()
		stopServer()
		return errReconcileStepAbandoned
	}
	waitForStepDrain := func(stepDone <-chan stepOutcome) error {
		timer := time.NewTimer(stepDrainGrace)
		defer timer.Stop()
		select {
		case <-stepDone:
			return nil
		case <-timer.C:
			return abandonStep()
		}
	}
	logStepError := func(outcome stepOutcome) {
		if outcome.err != nil {
			logEvent("reconcile-error", outcome.err.Error())
		}
	}
	var failureStreak reconcileFailureStreak
	noteStepOutcome := func(outcome stepOutcome) error {
		logStepError(outcome)
		if !failureStreak.observe(outcome) {
			return nil
		}
		logEvent("reconcile-persistent-failure", fmt.Sprintf("%d consecutive reconcile steps completed with an error while all new work was blocked; exiting so the scheduled task restarts the controller", failureStreak.count))
		return errReconcilePersistentlyFailing
	}
	for {
		stepTimeout := reconcileStepTimeout(cfg, reconciler.EffectiveMaximumConcurrentWorkers(ctx))
		stepContext, cancelStep := context.WithTimeout(context.Background(), stepTimeout)
		stepDone := make(chan stepOutcome, 1)
		go func() {
			result, stepErr := reconciler.Step(stepContext)
			stepDone <- stepOutcome{err: stepErr, newWorkBlocked: result.NewWorkBlocked}
		}()
		select {
		case signal := <-handler.ShutdownRequests():
			cancelStep()
			if err := waitForStepDrain(stepDone); err != nil {
				return err
			}
			return shutdown(signal, true)
		case <-ctx.Done():
			cancelStep()
			if err := waitForStepDrain(stepDone); err != nil {
				return err
			}
			return shutdownOnInterrupt()
		case serveErr := <-serverErrors:
			cancelStep()
			serveErr = controlServerExitError(serveErr)
			if err := waitForStepDrain(stepDone); err != nil {
				return errors.Join(serveErr, err)
			}
			return shutdownOnServerExit(serveErr)
		case <-stepContext.Done():
			cancelStep()
			logEvent("reconcile-watchdog-timeout", fmt.Sprintf("reconcile step exceeded its %s watchdog deadline and was cancelled", stepTimeout))
			var finish func() error
			var serverExit error
			select {
			case signal := <-handler.ShutdownRequests():
				finish = func() error { return shutdown(signal, true) }
			case <-ctx.Done():
				finish = shutdownOnInterrupt
			case serveErr := <-serverErrors:
				serverExit = controlServerExitError(serveErr)
				finish = func() error { return shutdownOnServerExit(serverExit) }
			case outcome := <-stepDone:
				if escalate := noteStepOutcome(outcome); escalate != nil {
					return escalate
				}
			case <-time.After(stepDrainGrace):
				return abandonStep()
			}
			if finish != nil {
				select {
				case outcome := <-stepDone:
					logStepError(outcome)
					return finish()
				case <-time.After(stepDrainGrace):
					return errors.Join(serverExit, abandonStep())
				}
			}
		case outcome := <-stepDone:
			cancelStep()
			if escalate := noteStepOutcome(outcome); escalate != nil {
				return escalate
			}
		}

		select {
		case signal := <-handler.ShutdownRequests():
			return shutdown(signal, true)
		case <-ctx.Done():
			return shutdownOnInterrupt()
		case serveErr := <-serverErrors:
			return shutdownOnServerExit(controlServerExitError(serveErr))
		case <-time.After(cfg.Controller.ReconcileInterval.Duration):
		}
	}
}

func controlServerExitError(serveErr error) error {
	if serveErr == nil {
		return errors.New(controlServerExitedReason)
	}
	return serveErr
}

type controllerShutdownCompletion struct {
	shutdownErr     error
	signal          controller.ShutdownSignal
	restartReceipts restartReceiptWriter
	processID       uint32
	version         string
}

func completeControllerShutdown(ctx context.Context, completion controllerShutdownCompletion) error {
	if !completion.signal.Restart {
		return completion.shutdownErr
	}
	if completion.shutdownErr != nil && !errors.Is(completion.shutdownErr, controller.ErrShutdownDegraded) {
		return completion.shutdownErr
	}
	if completion.restartReceipts == nil || completion.signal.RequestID == "" || completion.processID == 0 || completion.version == "" {
		return errors.New("restart completion receipt dependencies are invalid")
	}
	receipt := model.RestartReceipt{
		SchemaVersion: 1,
		RequestID:     completion.signal.RequestID,
		ProcessID:     completion.processID,
		Version:       completion.version,
		CompletedAt:   time.Now().UTC(),
	}
	if err := completion.restartReceipts.SaveRestartReceipt(ctx, receipt); err != nil {
		return fmt.Errorf("persist restart completion receipt: %w", err)
	}
	return ErrControllerRestartRequested
}
