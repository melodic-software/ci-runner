package docker

import (
	"archive/tar"
	"bytes"
	"context"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"iter"
	"net"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	cerrdefs "github.com/containerd/errdefs"
	containertypes "github.com/moby/moby/api/types/container"
	"github.com/moby/moby/api/types/jsonstream"
	"github.com/moby/moby/api/types/system"
	"github.com/moby/moby/client"

	"github.com/melodic-software/ci-runner/internal/config"
	"github.com/melodic-software/ci-runner/internal/controller"
	"github.com/melodic-software/ci-runner/internal/jobindex"
	"github.com/melodic-software/ci-runner/internal/model"
	"github.com/melodic-software/ci-runner/internal/scaleset"
	"github.com/melodic-software/ci-runner/internal/seccomp"
	"github.com/melodic-software/ci-runner/internal/telemetry"
)

const pinnedTestImage = "ghcr.io/actions/actions-runner:2.335.1@sha256:08c30b0a7105f64bddfc485d2487a22aa03932a791402393352fdf674bda2c29"

func closeRuntime(t *testing.T, runtime *Runtime) {
	t.Helper()
	if err := runtime.Close(); err != nil {
		t.Errorf("close runtime: %v", err)
	}
}

func TestStartCreatesConstrainedSecretMinimalContainer(t *testing.T) {
	t.Parallel()
	engine := newFakeEngine()
	sink := &memoryArtifacts{}
	runtime := newTestRuntime(t, engine, sink)
	defer closeRuntime(t, runtime)
	request := controller.StartWorkerRequest{
		PoolID: "org", Name: "melo-desk-001-worker", JITConfig: scaleset.NewRunnerJITConfig([]byte("test-jit"), 99),
		Limits: config.Worker{CPUs: 2, Memory: config.ByteSize(8 << 30), MemorySwap: config.ByteSize(8 << 30), PIDs: 4096},
	}
	worker, err := runtime.Start(context.Background(), request)
	if err != nil {
		t.Fatal(err)
	}
	if worker.State != model.WorkerStarting || worker.PoolID != "org" || worker.RunnerID != 99 {
		t.Fatalf("worker = %#v", worker)
	}
	if worker.MemoryLimitBytes != 8<<30 {
		t.Fatalf("memory limit = %d, want the requested 8GiB", worker.MemoryLimitBytes)
	}
	created := engine.createOptions()
	if created.Config == nil || created.HostConfig == nil {
		t.Fatal("missing container or host configuration")
	}
	if created.Config.Image != pinnedTestImage || created.Platform == nil || created.Platform.OS != "linux" || created.Platform.Architecture != "amd64" {
		t.Fatalf("image/platform = %q %#v", created.Config.Image, created.Platform)
	}
	if got := created.Config.Env; len(got) != 1 || got[0] != "ACTIONS_RUNNER_PRINT_LOG_TO_STDOUT=1" {
		t.Fatalf("environment = %#v", got)
	}
	if !created.Config.AttachStdin || !created.Config.OpenStdin || !created.Config.StdinOnce {
		t.Fatalf("secret stdin configuration = %#v", created.Config)
	}
	if got := engine.attachedInput(); got != "test-jit\n" {
		t.Fatalf("attached input = %q", got)
	}
	if created.Config.Labels[runnerIDLabel] != "99" {
		t.Fatalf("GitHub runner ID label = %q", created.Config.Labels[runnerIDLabel])
	}
	wantComposeLabels := map[string]string{
		composeProjectLabel: "ci-runner-melo-desk-001",
		composeServiceLabel: composeServiceName,
		composeNumberLabel:  "99",
		composeOneoffLabel:  "False",
	}
	for label, want := range wantComposeLabels {
		if got := created.Config.Labels[label]; got != want {
			t.Errorf("Docker Desktop project label %q = %q, want %q", label, got, want)
		}
	}
	for _, value := range created.Config.Env {
		if strings.Contains(value, "PRIVATE_KEY") || strings.Contains(value, "INSTALLATION_TOKEN") || strings.Contains(value, "DOCKER_HOST") {
			t.Fatalf("unexpected credential or host control in worker env: %q", value)
		}
	}
	host := created.HostConfig
	if host.Privileged || host.AutoRemove || host.PublishAllPorts || len(host.Binds) != 0 || len(host.Mounts) != 0 || len(host.VolumesFrom) != 0 {
		t.Fatalf("unsafe host configuration = %#v", host)
	}
	if len(host.Devices) != 0 || len(host.DeviceRequests) != 0 || len(host.DeviceCgroupRules) != 0 {
		t.Fatalf("worker received devices: %#v", host.Resources)
	}
	if len(host.SecurityOpt) != 0 || len(host.CapAdd) != 0 || len(host.CapDrop) != 0 {
		t.Fatalf("default worker security options = %#v cap-add %#v cap-drop %#v", host.SecurityOpt, host.CapAdd, host.CapDrop)
	}
	if host.NanoCPUs != 2_000_000_000 || host.Memory != 8<<30 || host.MemorySwap != 8<<30 || host.PidsLimit == nil || *host.PidsLimit != 4096 {
		t.Fatalf("resource limits = %#v", host.Resources)
	}
	if host.LogConfig.Type != "local" || host.LogConfig.Config["max-size"] != "10485760" || host.LogConfig.Config["max-file"] != "3" {
		t.Fatalf("log config = %#v", host.LogConfig)
	}
	if host.RestartPolicy.Name != containertypes.RestartPolicyDisabled {
		t.Fatalf("restart policy = %#v", host.RestartPolicy)
	}
	if len(created.Config.Volumes) != 0 || len(created.Config.ExposedPorts) != 0 {
		t.Fatal("worker image exposed persistent volumes or ports")
	}
	if engine.pullCount() != 0 {
		t.Fatal("cached pinned image was pulled unnecessarily")
	}
}

func startForHostConfig(t *testing.T, profile string) *containertypes.HostConfig {
	t.Helper()
	engine := newFakeEngine()
	runtime := newTestRuntime(t, engine, &memoryArtifacts{})
	defer closeRuntime(t, runtime)
	if _, err := runtime.Start(context.Background(), controller.StartWorkerRequest{
		PoolID: "review", Name: "worker", JITConfig: scaleset.NewRunnerJITConfig([]byte("jit"), 99),
		Limits:         config.Worker{CPUs: 1, Memory: 1 << 30, MemorySwap: 1 << 30, PIDs: 128},
		SeccompProfile: profile,
	}); err != nil {
		t.Fatal(err)
	}
	host := engine.createOptions().HostConfig
	if host == nil {
		t.Fatal("missing host configuration")
	}
	return host
}

func TestStartWithUserNSProfileChangesOnlyTheSeccompOption(t *testing.T) {
	t.Parallel()
	want, err := seccomp.Profile(seccomp.UserNS)
	if err != nil {
		t.Fatal(err)
	}
	host := startForHostConfig(t, seccomp.UserNS)
	if len(host.SecurityOpt) != 1 || host.SecurityOpt[0] != "seccomp="+string(want) {
		t.Fatalf("security options = %d entries, want exactly the inline userns profile", len(host.SecurityOpt))
	}
	if slices.Contains(host.SecurityOpt, "no-new-privileges") || slices.Contains(host.SecurityOpt, "no-new-privileges:true") {
		t.Fatal("no-new-privileges appeared; the default worker does not set it today")
	}
	if host.Privileged || len(host.CapAdd) != 0 || len(host.CapDrop) != 0 {
		t.Fatalf("privileged %v cap-add %#v cap-drop %#v", host.Privileged, host.CapAdd, host.CapDrop)
	}
	withoutProfile := *host
	withoutProfile.SecurityOpt = nil
	if baseline := startForHostConfig(t, ""); !reflect.DeepEqual(&withoutProfile, baseline) {
		t.Fatalf("userns worker host config differs from the default beyond SecurityOpt:\n got %#v\nwant %#v", withoutProfile, *baseline)
	}
}

func TestStartEnforcesMandatoryWorkerIsolationInvariants(t *testing.T) {
	t.Parallel()
	const jitSentinel = "secret-jit-payload-sentinel"
	engine := newFakeEngine()
	runtime := newTestRuntime(t, engine, &memoryArtifacts{})
	defer closeRuntime(t, runtime)

	if _, err := runtime.Start(context.Background(), controller.StartWorkerRequest{
		PoolID:         "org",
		Name:           "melo-desk-001-worker",
		JITConfig:      scaleset.NewRunnerJITConfig([]byte(jitSentinel), 99),
		Limits:         config.Worker{CPUs: 2, Memory: config.ByteSize(8 << 30), MemorySwap: config.ByteSize(8 << 30), PIDs: 4096},
		SeccompProfile: seccomp.UserNS,
	}); err != nil {
		t.Fatal(err)
	}

	created := engine.createOptions()
	if created.Config.User != "" {
		t.Fatalf("worker container overrode image non-root user: %q", created.Config.User)
	}
	if len(created.Config.Cmd) != 0 || len(created.Config.Entrypoint) != 0 {
		t.Fatalf("worker container overrode image entrypoint/cmd: entrypoint=%#v cmd=%#v", created.Config.Entrypoint, created.Config.Cmd)
	}
	host := created.HostConfig
	if host.NetworkMode != "bridge" || host.PidMode != "" || host.IpcMode != "" || host.UTSMode != "" || host.UsernsMode != "" {
		t.Fatalf("worker container namespace isolation broken: net=%q pid=%q ipc=%q uts=%q userns=%q",
			host.NetworkMode, host.PidMode, host.IpcMode, host.UTSMode, host.UsernsMode)
	}
	if len(host.SecurityOpt) != 1 || !strings.HasPrefix(host.SecurityOpt[0], "seccomp={") {
		t.Fatalf("worker seccomp option must be inline JSON, got %#v", host.SecurityOpt)
	}
	serializedConfig, err := json.Marshal(created.Config)
	if err != nil {
		t.Fatal(err)
	}
	serializedHost, err := json.Marshal(created.HostConfig)
	if err != nil {
		t.Fatal(err)
	}
	if bytes.Contains(serializedConfig, []byte(jitSentinel)) || bytes.Contains(serializedHost, []byte(jitSentinel)) {
		t.Fatal("JIT configuration leaked into Docker persistent container or host config")
	}
}

func TestStartRejectsUnknownSeccompProfileBeforeCreate(t *testing.T) {
	t.Parallel()
	engine := newFakeEngine()
	runtime := newTestRuntime(t, engine, &memoryArtifacts{})
	defer closeRuntime(t, runtime)
	_, err := runtime.Start(context.Background(), controller.StartWorkerRequest{
		PoolID: "review", Name: "worker", JITConfig: scaleset.NewRunnerJITConfig([]byte("jit"), 99),
		Limits:         config.Worker{CPUs: 1, Memory: 1 << 30, MemorySwap: 1 << 30, PIDs: 128},
		SeccompProfile: "unconfined",
	})
	if err == nil || controller.RunnerStartMayBeActive(err) {
		t.Fatalf("error = %v, want a definite pre-create failure", err)
	}
	if engine.createOptions().HostConfig != nil {
		t.Fatal("a container was created for an unknown seccomp profile")
	}
}

func TestStartPullsOnlyWhenPinnedImageMissing(t *testing.T) {
	t.Parallel()
	engine := newFakeEngine()
	engine.imagePresent = false
	runtime := newTestRuntime(t, engine, &memoryArtifacts{})
	defer closeRuntime(t, runtime)
	_, err := runtime.Start(context.Background(), controller.StartWorkerRequest{
		PoolID: "org", Name: "worker", JITConfig: scaleset.NewRunnerJITConfig([]byte("jit"), 99),
		Limits: config.Worker{CPUs: 1, Memory: 1 << 30, MemorySwap: 1 << 30, PIDs: 128},
	})
	if err != nil {
		t.Fatal(err)
	}
	if engine.pullCount() != 1 || engine.pulledImage() != pinnedTestImage {
		t.Fatalf("pull count/image = %d %q", engine.pullCount(), engine.pulledImage())
	}
}

func TestStartReportsImagePullCloseFailure(t *testing.T) {
	t.Parallel()
	engine := newFakeEngine()
	engine.imagePresent = false
	engine.pullCloseErr = errors.New("test image pull close failure")
	runtime := newTestRuntime(t, engine, &memoryArtifacts{})
	defer closeRuntime(t, runtime)
	_, err := runtime.Start(context.Background(), controller.StartWorkerRequest{
		PoolID: "org", Name: "worker", JITConfig: scaleset.NewRunnerJITConfig([]byte("jit"), 99),
		Limits: config.Worker{CPUs: 1, Memory: 1 << 30, MemorySwap: 1 << 30, PIDs: 128},
	})
	if err == nil || !strings.Contains(err.Error(), "close pinned worker image pull") {
		t.Fatalf("Start error = %v, want image pull close failure", err)
	}
}

// A hung pull under a never-expiring caller context must still end at
// ImagePullTimeout.
func TestStartBoundsHungImagePullByConfiguredTimeout(t *testing.T) {
	t.Parallel()
	engine := newFakeEngine()
	engine.imagePresent = false
	engine.pullBlocksForever = true
	options := testOptions(&memoryArtifacts{})
	options.ImagePullTimeout = 20 * time.Millisecond
	runtime, err := New(engine, options)
	if err != nil {
		t.Fatal(err)
	}
	defer closeRuntime(t, runtime)

	started := time.Now()
	_, startErr := runtime.Start(context.Background(), controller.StartWorkerRequest{
		PoolID: "org", Name: "worker", JITConfig: scaleset.NewRunnerJITConfig([]byte("jit"), 99),
		Limits: config.Worker{CPUs: 1, Memory: 1 << 30, MemorySwap: 1 << 30, PIDs: 128},
	})
	elapsed := time.Since(started)

	if !errors.Is(startErr, context.DeadlineExceeded) {
		t.Fatalf("Start error = %v, want context.DeadlineExceeded (through wrapping), proving ImagePullTimeout -- not the never-expiring caller context -- ended the pull", startErr)
	}
	if elapsed > time.Second {
		t.Fatalf("Start with a permanently hung image pull took %s, want well under 1s (configured ImagePullTimeout=%s)", elapsed, options.ImagePullTimeout)
	}
}

func TestNewRejectsNonPositiveImagePullTimeout(t *testing.T) {
	t.Parallel()
	options := testOptions(&memoryArtifacts{})
	options.ImagePullTimeout = 0
	if _, err := New(newFakeEngine(), options); err == nil {
		t.Fatal("non-positive ImagePullTimeout accepted")
	}
}

func TestRuntimeEmitsBoundedWorkerLifecycleTelemetry(t *testing.T) {
	t.Parallel()
	engine := newFakeEngine()
	recorder := &recordingTelemetry{}
	options := testOptions(&memoryArtifacts{})
	options.Telemetry = recorder
	runtime, err := New(engine, options)
	if err != nil {
		t.Fatal(err)
	}
	defer closeRuntime(t, runtime)
	worker, err := runtime.Start(context.Background(), controller.StartWorkerRequest{
		PoolID: "org", Name: "worker", JITConfig: scaleset.NewRunnerJITConfig([]byte("jit"), 99),
		Limits: config.Worker{CPUs: 1, Memory: 1 << 30, MemorySwap: 1 << 30, PIDs: 128},
	})
	if err != nil {
		t.Fatal(err)
	}
	watch := runtime.watchForTest(worker.ID)
	engine.signalExit(worker.ID)
	ctx, cancel := context.WithTimeout(context.Background(), time.Second)
	defer cancel()
	if err := waitForWatch(ctx, watch); err != nil {
		t.Fatal(err)
	}
	starts, finalizations := recorder.snapshot()
	if len(starts) != 1 || starts[0].poolID != "org" || starts[0].outcome != telemetry.WorkerStartSucceeded {
		t.Fatalf("worker starts = %#v", starts)
	}
	if len(finalizations) != 1 || finalizations[0].poolID != "org" || telemetry.ClassifyWorkerFinalization(finalizations[0].value) != telemetry.WorkerFinalizationCompleted {
		t.Fatalf("worker finalizations = %#v", finalizations)
	}
}

func TestWatchCompletionFollowsFinalizationTelemetry(t *testing.T) {
	t.Parallel()
	engine := newFakeEngine()
	recorder := newBlockingFinalizationTelemetry()
	options := testOptions(&memoryArtifacts{})
	options.Telemetry = recorder
	runtime, err := New(engine, options)
	if err != nil {
		t.Fatal(err)
	}
	defer closeRuntime(t, runtime)
	worker, err := runtime.Start(context.Background(), controller.StartWorkerRequest{
		PoolID: "org", Name: "worker", ResourceTier: "default",
		JITConfig: scaleset.NewRunnerJITConfig([]byte("jit"), 99),
		Limits:    config.Worker{CPUs: 1, Memory: 1 << 30, MemorySwap: 1 << 30, PIDs: 128},
	})
	if err != nil {
		t.Fatal(err)
	}
	watch := runtime.watchForTest(worker.ID)
	engine.signalExit(worker.ID)
	waitForSignal(t, recorder.entered, "finalization telemetry was not invoked")
	select {
	case <-watch.done:
		t.Fatal("watch became done before finalization telemetry completed")
	default:
	}
	close(recorder.release)
	ctx, cancel := context.WithTimeout(context.Background(), time.Second)
	defer cancel()
	if err := waitForWatch(ctx, watch); err != nil {
		t.Fatal(err)
	}
	_, finalizations := recorder.snapshot()
	if len(finalizations) != 1 {
		t.Fatalf("finalization telemetry count = %d, want 1", len(finalizations))
	}
}

func TestControllerShutdownClassificationAcrossPostExitPhases(t *testing.T) {
	t.Parallel()
	for _, test := range []struct {
		phase       string
		wantOutcome telemetry.WorkerFinalizationOutcome
	}{
		{phase: "log", wantOutcome: telemetry.WorkerFinalizationCanceled},
		{phase: "diagnostics-copy", wantOutcome: telemetry.WorkerFinalizationCanceled},
		{phase: "diagnostics-persist", wantOutcome: telemetry.WorkerFinalizationCanceled},
		{phase: "evidence-copy", wantOutcome: telemetry.WorkerFinalizationCanceled},
		{phase: "evidence-persist", wantOutcome: telemetry.WorkerFinalizationCanceled},
		{phase: "index", wantOutcome: telemetry.WorkerFinalizationCanceled},
		{phase: "removal", wantOutcome: telemetry.WorkerFinalizationCanceled},
		{phase: "index-with-artifact-failure", wantOutcome: telemetry.WorkerFinalizationRuntimeError},
	} {
		t.Run(test.phase, func(t *testing.T) {
			t.Parallel()
			baseEngine := newFakeEngine()
			baseEngine.addContainer("shutdown-worker", "completed", "exited")
			entered := make(chan struct{})
			engine := &shutdownPhaseEngine{Engine: baseEngine, phase: test.phase, entered: entered}
			artifacts := &shutdownPhaseArtifacts{ArtifactSink: &memoryArtifacts{}, phase: test.phase, entered: entered}
			recorder := &recordingTelemetry{}
			options := testOptions(artifacts)
			options.Telemetry = recorder
			runtime, err := New(engine, options)
			if err != nil {
				t.Fatal(err)
			}
			defer closeRuntime(t, runtime)
			if _, err := runtime.List(context.Background()); err != nil {
				t.Fatal(err)
			}
			watch := runtime.watchForTest("shutdown-worker")
			baseEngine.signalExit("shutdown-worker")
			waitForSignal(t, entered, "finalization did not reach shutdown phase")
			runtime.cancel()
			ctx, cancel := context.WithTimeout(context.Background(), time.Second)
			defer cancel()
			_ = waitForWatch(ctx, watch)
			_, finalizations := recorder.snapshot()
			if len(finalizations) != 1 || telemetry.ClassifyWorkerFinalization(finalizations[0].value) != test.wantOutcome {
				t.Fatalf("phase %s finalization = %#v, want %s", test.phase, finalizations, test.wantOutcome)
			}
		})
	}
}

func TestResourceEvidenceCopyFailurePersistsFallbackWithoutBlockingDiagnostics(t *testing.T) {
	t.Parallel()
	engine := newFakeEngine()
	engine.resourceCopyErr = errors.New("Docker archive endpoint unavailable")
	sink := &memoryArtifacts{}
	recorder := &recordingTelemetry{}
	options := testOptions(sink)
	options.Telemetry = recorder
	runtime, err := New(engine, options)
	if err != nil {
		t.Fatal(err)
	}
	defer closeRuntime(t, runtime)
	worker, err := runtime.Start(context.Background(), controller.StartWorkerRequest{
		PoolID: "org", Name: "worker", ResourceTier: "target_override",
		JITConfig: scaleset.NewRunnerJITConfig([]byte("jit"), 99),
		Limits:    config.Worker{CPUs: 1, Memory: 1 << 30, MemorySwap: 1 << 30, PIDs: 128},
	})
	if err != nil {
		t.Fatal(err)
	}
	watch := runtime.watchForTest(worker.ID)
	engine.signalExit(worker.ID)
	ctx, cancel := context.WithTimeout(context.Background(), time.Second)
	defer cancel()
	if err := waitForWatch(ctx, watch); err != nil {
		t.Fatalf("bounded resource fallback blocked finalization: %v", err)
	}
	if engine.hasContainer(worker.ID) {
		t.Fatal("successfully diagnosed worker was retained after resource fallback")
	}
	sink.mu.Lock()
	if len(sink.resources) != 1 || sink.resources[0].Status != "unavailable" || sink.resources[0].Reason != "docker-copy-unavailable" {
		t.Fatalf("resource fallbacks = %#v", sink.resources)
	}
	gotEvents := append([]string(nil), sink.events...)
	sink.mu.Unlock()
	for _, event := range []string{"open-log", "diagnostics", "resources", "finalize"} {
		if !containsCall(gotEvents, event) {
			t.Fatalf("artifact event %q missing from %v", event, gotEvents)
		}
	}
	if resourceIndex, diagnosticIndex := slices.Index(gotEvents, "resources"), slices.Index(gotEvents, "diagnostics"); resourceIndex < 0 || diagnosticIndex < 0 || resourceIndex > diagnosticIndex {
		t.Fatalf("resource evidence was not attempted before diagnostics: %v", gotEvents)
	}
	_, finalizations := recorder.snapshot()
	if len(finalizations) != 1 || finalizations[0].value.ResourceTier != "target_override" || finalizations[0].value.ResourceEvidence == nil || finalizations[0].value.ResourceEvidence.Status != "unavailable" {
		t.Fatalf("fallback telemetry = %#v", finalizations)
	}
}

func TestResourceEvidenceAbsenceAndTransportFailureAreClassifiedDifferently(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name         string
		copyErr      error
		wantReported bool
	}{
		{
			name:    "absent evidence after idle teardown",
			copyErr: cerrdefs.ErrNotFound.WithMessage("Could not find the file " + defaultResourceEvidencePath + " in container absent-evidence-worker"),
		},
		{
			name:         "genuine copy failure",
			copyErr:      errors.New("RWLayer of container is unexpectedly nil"),
			wantReported: true,
		},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			t.Parallel()
			engine := newFakeEngine()
			engine.resourceCopyErr = test.copyErr
			sink := &memoryArtifacts{}
			var reported []error
			options := testOptions(sink)
			options.OnError = func(err error) { reported = append(reported, err) }
			runtime, err := New(engine, options)
			if err != nil {
				t.Fatal(err)
			}
			defer closeRuntime(t, runtime)
			worker, err := runtime.Start(context.Background(), controller.StartWorkerRequest{
				PoolID: "org", Name: "worker", ResourceTier: "default",
				JITConfig: scaleset.NewRunnerJITConfig([]byte("jit"), 99),
				Limits:    config.Worker{CPUs: 1, Memory: 1 << 30, MemorySwap: 1 << 30, PIDs: 128},
			})
			if err != nil {
				t.Fatal(err)
			}
			watch := runtime.watchForTest(worker.ID)
			engine.signalExit(worker.ID)
			ctx, cancel := context.WithTimeout(context.Background(), time.Second)
			defer cancel()
			if err := waitForWatch(ctx, watch); err != nil {
				t.Fatalf("bounded resource fallback blocked finalization: %v", err)
			}
			var evidenceReports []error
			for _, err := range reported {
				if strings.Contains(err.Error(), "copy terminal worker resource evidence") {
					evidenceReports = append(evidenceReports, err)
				}
			}
			if test.wantReported && len(evidenceReports) != 1 {
				t.Fatalf("evidence reports = %#v, want exactly one runtime error", evidenceReports)
			}
			if !test.wantReported && len(evidenceReports) != 0 {
				t.Fatalf("evidence reports = %#v, want absence reported as no runtime error", evidenceReports)
			}
			if engine.hasContainer(worker.ID) {
				t.Fatal("finalized worker was retained after bounded resource fallback")
			}
			sink.mu.Lock()
			defer sink.mu.Unlock()
			if len(sink.resources) != 1 || sink.resources[0].Status != "unavailable" || sink.resources[0].Reason != "docker-copy-unavailable" {
				t.Fatalf("resource fallbacks = %#v", sink.resources)
			}
		})
	}
}

func TestValidLogMarkerAvoidsPostExitArchiveFailure(t *testing.T) {
	t.Parallel()
	engine := newFakeEngine()
	payload := compactResourceEvidence(t, completeResourceEvidence)
	engine.setLogFrames(
		fakeLogFrame{stream: 2, payload: "2026-07-20T23:59:58Z ordinary stderr\n"},
		fakeLogFrame{stream: 1, payload: "2026-07-20T23:59:59.123456789Z " + resourceEvidenceLogMarker + payload + "\n"},
	)
	engine.resourceCopyErr = errors.New("RWLayer of container is unexpectedly nil")
	sink := &memoryArtifacts{}
	recorder := &recordingTelemetry{}
	options := testOptions(sink)
	options.Telemetry = recorder
	runtime, err := New(engine, options)
	if err != nil {
		t.Fatal(err)
	}
	defer closeRuntime(t, runtime)
	worker, err := runtime.Start(context.Background(), controller.StartWorkerRequest{
		PoolID: "org", Name: "worker", ResourceTier: "default",
		JITConfig: scaleset.NewRunnerJITConfig([]byte("jit"), 99),
		Limits:    config.Worker{CPUs: 1, Memory: 1 << 30, MemorySwap: 1 << 30, PIDs: 128},
	})
	if err != nil {
		t.Fatal(err)
	}
	watch := runtime.watchForTest(worker.ID)
	engine.signalExit(worker.ID)
	ctx, cancel := context.WithTimeout(context.Background(), time.Second)
	defer cancel()
	if err := waitForWatch(ctx, watch); err != nil {
		t.Fatal(err)
	}
	if engine.resourceCopyCount() != 0 {
		t.Fatal("valid log marker still used the post-exit archive endpoint")
	}
	if engine.hasContainer(worker.ID) {
		t.Fatal("successfully finalized marker-bearing worker was retained")
	}
	sink.mu.Lock()
	if len(sink.resources) != 1 || sink.resources[0].Source != resourceEvidenceSourceCgroup || sink.resources[0].Memory.PeakBytes != 1986422374 {
		t.Fatalf("marker evidence = %#v", sink.resources)
	}
	if len(sink.logs) != 1 {
		t.Fatalf("forwarded log count = %d", len(sink.logs))
	}
	if got, want := sink.logs[0].String(), "2026-07-20T23:59:58Z ordinary stderr\n2026-07-20T23:59:59.123456789Z "+resourceEvidenceLogMarker+payload+"\n"; got != want {
		t.Fatalf("forwarded logs = %q, want %q", got, want)
	}
	gotEvents := append([]string(nil), sink.events...)
	sink.mu.Unlock()
	if resourceIndex, diagnosticIndex := slices.Index(gotEvents, "resources"), slices.Index(gotEvents, "diagnostics"); resourceIndex < 0 || diagnosticIndex < 0 || resourceIndex > diagnosticIndex {
		t.Fatalf("artifact ordering = %v", gotEvents)
	}
	_, finalizations := recorder.snapshot()
	if len(finalizations) != 1 || telemetry.ClassifyWorkerFinalization(finalizations[0].value) != telemetry.WorkerFinalizationCompleted || !finalizations[0].value.RecordResourceEvidence {
		t.Fatalf("marker finalization = %#v", finalizations)
	}
}

func TestMissingLogMarkerUsesArchiveCompatibilityFallback(t *testing.T) {
	t.Parallel()
	engine := newFakeEngine()
	sink := &memoryArtifacts{}
	runtime := newTestRuntime(t, engine, sink)
	defer closeRuntime(t, runtime)
	worker, err := runtime.Start(context.Background(), controller.StartWorkerRequest{
		PoolID: "org", Name: "worker", JITConfig: scaleset.NewRunnerJITConfig([]byte("jit"), 99),
		Limits: config.Worker{CPUs: 1, Memory: 1 << 30, MemorySwap: 1 << 30, PIDs: 128},
	})
	if err != nil {
		t.Fatal(err)
	}
	watch := runtime.watchForTest(worker.ID)
	engine.signalExit(worker.ID)
	ctx, cancel := context.WithTimeout(context.Background(), time.Second)
	defer cancel()
	if err := waitForWatch(ctx, watch); err != nil {
		t.Fatal(err)
	}
	if engine.resourceCopyCount() != 1 {
		t.Fatalf("resource archive copies = %d, want 1", engine.resourceCopyCount())
	}
	sink.mu.Lock()
	defer sink.mu.Unlock()
	if len(sink.resources) != 1 || sink.resources[0].Source != resourceEvidenceSourceCgroup {
		t.Fatalf("archive evidence = %#v", sink.resources)
	}
}

func TestResourceEvidenceAndDiagnosticsPersistenceAreIndependent(t *testing.T) {
	t.Parallel()
	for _, test := range []struct {
		name          string
		resourceErr   error
		diagnosticErr error
		wantError     string
	}{
		{name: "resource persistence fails", resourceErr: errors.New("resource store unavailable"), wantError: "resource store unavailable"},
		{name: "diagnostic persistence fails", diagnosticErr: errors.New("diagnostic store unavailable"), wantError: "diagnostic store unavailable"},
	} {
		t.Run(test.name, func(t *testing.T) {
			t.Parallel()
			engine := newFakeEngine()
			engine.setLogFrames(fakeLogFrame{stream: 1, payload: resourceEvidenceLogMarker + compactResourceEvidence(t, completeResourceEvidence) + "\n"})
			sink := &memoryArtifacts{resourceErr: test.resourceErr, diagnosticErr: test.diagnosticErr}
			runtime := newTestRuntime(t, engine, sink)
			defer closeRuntime(t, runtime)
			worker, err := runtime.Start(context.Background(), controller.StartWorkerRequest{
				PoolID: "org", Name: "worker", JITConfig: scaleset.NewRunnerJITConfig([]byte("jit"), 99),
				Limits: config.Worker{CPUs: 1, Memory: 1 << 30, MemorySwap: 1 << 30, PIDs: 128},
			})
			if err != nil {
				t.Fatal(err)
			}
			watch := runtime.watchForTest(worker.ID)
			engine.signalExit(worker.ID)
			ctx, cancel := context.WithTimeout(context.Background(), time.Second)
			defer cancel()
			if err := waitForWatch(ctx, watch); err == nil || !strings.Contains(err.Error(), test.wantError) {
				t.Fatalf("finalization error = %v", err)
			}
			if !engine.hasContainer(worker.ID) {
				t.Fatal("artifact persistence failure removed retry source")
			}
			sink.mu.Lock()
			events := append([]string(nil), sink.events...)
			resourceAttempts := len(sink.resources)
			diagnosticAttempts := len(sink.diagnostics)
			sink.mu.Unlock()
			if resourceAttempts != 1 || diagnosticAttempts != 1 {
				t.Fatalf("resource attempts=%d diagnostic attempts=%d events=%v", resourceAttempts, diagnosticAttempts, events)
			}
			if resourceIndex, diagnosticIndex := slices.Index(events, "resources"), slices.Index(events, "diagnostics"); resourceIndex < 0 || diagnosticIndex < 0 || resourceIndex > diagnosticIndex {
				t.Fatalf("artifact ordering = %v", events)
			}
		})
	}
}

func TestStartRejectsMultilineJITAndNonLinuxEngine(t *testing.T) {
	t.Parallel()
	engine := newFakeEngine()
	runtime := newTestRuntime(t, engine, &memoryArtifacts{})
	defer closeRuntime(t, runtime)
	request := controller.StartWorkerRequest{
		PoolID: "org", Name: "worker", JITConfig: scaleset.NewRunnerJITConfig([]byte("line-one\nline-two"), 99),
		Limits: config.Worker{CPUs: 1, Memory: 1 << 30, MemorySwap: 1 << 30, PIDs: 128},
	}
	if _, err := runtime.Start(context.Background(), request); err == nil {
		t.Fatal("multiline JIT configuration accepted")
	}

	request.JITConfig = scaleset.NewRunnerJITConfig([]byte("jit"), 99)
	engine.setPlatform("windows", "amd64")
	if _, err := runtime.Start(context.Background(), request); err == nil || !strings.Contains(err.Error(), "linux/amd64") {
		t.Fatalf("non-Linux engine error = %v", err)
	}
}

func TestStartNeverForceRemovesAfterAmbiguousJITDelivery(t *testing.T) {
	t.Parallel()
	for _, test := range []struct {
		name          string
		writeErrorAt  int
		closeWriteErr error
	}{
		{name: "newline-write-returned-bytes-and-error", writeErrorAt: 2},
		{name: "close-write-error-after-complete-line", closeWriteErr: errors.New("close-write response lost")},
	} {
		t.Run(test.name, func(t *testing.T) {
			t.Parallel()
			engine := newFakeEngine()
			engine.attachWriteErrorAt = test.writeErrorAt
			engine.attachCloseWriteErr = test.closeWriteErr
			runtime := newTestRuntime(t, engine, &memoryArtifacts{})
			defer closeRuntime(t, runtime)
			_, err := runtime.Start(context.Background(), controller.StartWorkerRequest{
				PoolID: "org", Name: "worker", JITConfig: scaleset.NewRunnerJITConfig([]byte("jit"), 99),
				Limits: config.Worker{CPUs: 1, Memory: 1 << 30, MemorySwap: 1 << 30, PIDs: 128},
			})
			if err == nil {
				t.Fatal("expected ambiguous stream error")
			}
			if !engine.hasContainer("created-container") || containsCall(engine.callsSnapshot(), "remove:created-container") {
				t.Fatalf("ambiguous started container was force-removed: %v", engine.callsSnapshot())
			}
		})
	}
}

func TestNewLocalIgnoresDockerEnvironmentOverrides(t *testing.T) {
	t.Setenv("DOCKER_HOST", "tcp://attacker.example:2375")
	t.Setenv("DOCKER_API_VERSION", "1.24")
	t.Setenv("DOCKER_CERT_PATH", t.TempDir())
	runtime, err := NewLocal(testOptions(&memoryArtifacts{}))
	if err != nil {
		t.Fatal(err)
	}
	defer closeRuntime(t, runtime)
	apiClient, ok := runtime.engine.(*client.Client)
	if !ok {
		t.Fatalf("engine type = %T", runtime.engine)
	}
	if got := apiClient.DaemonHost(); got != localDockerHost {
		t.Fatalf("Docker host = %q, want fixed local endpoint %q", got, localDockerHost)
	}
}

func TestRemoveIfIdleRequiresTwoIdleObservationsAndNeverForces(t *testing.T) {
	t.Parallel()
	engine := newFakeEngine()
	engine.addContainer("idle-worker", "idle", "running")
	runtime := newTestRuntime(t, engine, &memoryArtifacts{})
	defer closeRuntime(t, runtime)
	removed, err := runtime.RemoveIfIdle(context.Background(), "idle-worker")
	if err != nil || !removed {
		t.Fatalf("removed=%v error=%v", removed, err)
	}
	if engine.stopCount() != 1 || engine.killCount() != 0 {
		t.Fatalf("normal drain stop=%d kill=%d", engine.stopCount(), engine.killCount())
	}
	if timeout := engine.lastStopTimeout(); timeout == nil || *timeout != -1 {
		t.Fatalf("normal stop timeout = %#v, want -1 (never force)", timeout)
	}
	assertCallBefore(t, engine.callsSnapshot(), "copy:/home/runner/_diag", "remove:idle-worker")
}

func TestRemoveIfIdlePreservesBusyOrChangingWorker(t *testing.T) {
	t.Parallel()
	engine := newFakeEngine()
	engine.addContainer("busy-worker", "busy", "running")
	runtime := newTestRuntime(t, engine, &memoryArtifacts{})
	defer closeRuntime(t, runtime)
	removed, err := runtime.RemoveIfIdle(context.Background(), "busy-worker")
	if err != nil || removed {
		t.Fatalf("removed=%v error=%v", removed, err)
	}
	if engine.stopCount() != 0 || engine.killCount() != 0 {
		t.Fatal("busy worker received a stop signal")
	}

	engine.addContainer("racing-worker", "idle", "running")
	engine.changeStateAfterReads("racing-worker", 1, "busy")
	removed, err = runtime.RemoveIfIdle(context.Background(), "racing-worker")
	if err != nil || removed {
		t.Fatalf("racing removed=%v error=%v", removed, err)
	}
	if engine.stopCount() != 0 || engine.killCount() != 0 {
		t.Fatal("worker that changed to busy received a stop signal")
	}
}

func TestForceStopUsesExplicitKillThenPreservesDiagnostics(t *testing.T) {
	t.Parallel()
	engine := newFakeEngine()
	engine.addContainer("busy-worker", "busy", "running")
	runtime := newTestRuntime(t, engine, &memoryArtifacts{})
	defer closeRuntime(t, runtime)
	if err := runtime.ForceStop(context.Background(), "busy-worker"); err != nil {
		t.Fatal(err)
	}
	if engine.killCount() != 1 || engine.stopCount() != 0 {
		t.Fatalf("force path kill=%d stop=%d", engine.killCount(), engine.stopCount())
	}
	assertCallBefore(t, engine.callsSnapshot(), "copy:/home/runner/_diag", "remove:busy-worker")
}

func TestListReportsArtifactCleanupErrorsThroughOnError(t *testing.T) {
	t.Parallel()
	sweepErr := errors.New("artifact path escapes configured root")
	var reported []error
	options := testOptions(&memoryArtifacts{adoptErr: sweepErr})
	options.OnError = func(err error) { reported = append(reported, err) }
	runtime, err := New(newFakeEngine(), options)
	if err != nil {
		t.Fatal(err)
	}
	defer closeRuntime(t, runtime)
	if _, err := runtime.List(context.Background()); !errors.Is(err, sweepErr) {
		t.Fatalf("List error = %v, want the sweep error", err)
	}
	if len(reported) != 1 || !errors.Is(reported[0], sweepErr) {
		t.Fatalf("reported = %v, want the sweep error once", reported)
	}
}

func TestListReturnsEveryWorkerWhenABookkeepingWriteFails(t *testing.T) {
	t.Parallel()
	root := t.TempDir()
	writeErr := errors.New("jobs.json is open in another process")
	store := &writeFailingJobStore{Store: newTestJobStore(t, filepath.Join(root, "state")), err: writeErr}
	engine := newFakeEngine()
	engine.addContainer("idle", "idle", "running")
	engine.addContainer("busy", "busy", "running")
	runtime := newTestRuntime(t, engine, newArtifactSinkForTest(t, root, store, defaultArtifactPolicy()))
	defer closeRuntime(t, runtime)

	workers, err := runtime.List(context.Background())
	bookkeeping, typed := errors.AsType[*controller.WorkerBookkeepingError](err)
	if !typed || bookkeeping.JobIndexUnreadable || !errors.Is(err, writeErr) {
		t.Fatalf("List error = %#v, want a bookkeeping write failure with a readable job index", err)
	}
	if len(workers) != 2 {
		t.Fatalf("workers = %#v, want both containers", workers)
	}

	store.setErr(nil)
	if _, err := runtime.List(context.Background()); err != nil {
		t.Fatalf("List after the write recovered = %v", err)
	}
}

func TestListMarksAnUnreadableJobIndex(t *testing.T) {
	t.Parallel()
	for _, containers := range []int{0, 1} {
		t.Run(fmt.Sprintf("%d containers", containers), func(t *testing.T) {
			t.Parallel()
			engine := newFakeEngine()
			for index := range containers {
				engine.addContainer(fmt.Sprintf("worker-%d", index), "idle", "running")
			}
			runtime := newTestRuntime(t, engine, newArtifactSinkForTest(t, t.TempDir(), failingJobStore{}, defaultArtifactPolicy()))
			defer closeRuntime(t, runtime)

			workers, err := runtime.List(context.Background())
			bookkeeping, typed := errors.AsType[*controller.WorkerBookkeepingError](err)
			if !typed || !bookkeeping.JobIndexUnreadable {
				t.Fatalf("List error = %#v, want an unreadable job index", err)
			}
			if len(workers) != containers {
				t.Fatalf("workers = %#v, want %d", workers, containers)
			}
		})
	}
}

func TestListFailureToReadDockerIsNotABookkeepingError(t *testing.T) {
	t.Parallel()
	engine := newFakeEngine()
	engine.addContainer("idle", "idle", "running")
	engine.listErr = errors.New("docker is unavailable")
	runtime := newTestRuntime(t, engine, &memoryArtifacts{})
	defer closeRuntime(t, runtime)

	workers, err := runtime.List(context.Background())
	if _, typed := errors.AsType[*controller.WorkerBookkeepingError](err); typed || !errors.Is(err, engine.listErr) {
		t.Fatalf("List error = %#v, want the Docker failure alone", err)
	}
	if workers != nil {
		t.Fatalf("workers = %#v, want none from an unknown inventory", workers)
	}
}

func TestListStillFinalizesExitedWorkersAfterABookkeepingFailure(t *testing.T) {
	t.Parallel()
	engine := newFakeEngine()
	engine.setLogFrames(fakeLogFrame{stream: 1, payload: resourceEvidenceLogMarker + compactResourceEvidence(t, completeResourceEvidence) + "\n"})
	engine.addContainer("exited-worker", "completed", "exited")
	runtime := newTestRuntime(t, engine, &memoryArtifacts{adoptErr: errors.New("jobs.json is open in another process")})
	defer closeRuntime(t, runtime)

	if _, err := runtime.List(context.Background()); err == nil {
		t.Fatal("the bookkeeping failure was not reported")
	}
	watch := runtime.watchForTest("exited-worker")
	if watch == nil {
		t.Fatal("the exited worker was not picked up for finalization")
	}
	engine.signalExit("exited-worker")
	ctx, cancel := context.WithTimeout(context.Background(), time.Second)
	defer cancel()
	if err := waitForWatch(ctx, watch); err != nil {
		t.Fatal(err)
	}
	if engine.hasContainer("exited-worker") {
		t.Fatal("the finalized container was not removed")
	}
}

func TestListReconstructsStateFromOfficialHookFile(t *testing.T) {
	t.Parallel()
	engine := newFakeEngine()
	engine.addContainer("idle", "idle", "running")
	engine.addContainer("busy", "busy", "running")
	engine.addContainer("complete", "completed", "running")
	engine.addContainer("exited", "completed", "exited")
	runtime := newTestRuntime(t, engine, &memoryArtifacts{})
	defer closeRuntime(t, runtime)
	workers, err := runtime.List(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	states := map[string]model.WorkerState{}
	for _, worker := range workers {
		states[worker.ID] = worker.State
	}
	if states["idle"] != model.WorkerIdle || states["busy"] != model.WorkerBusy || states["complete"] != model.WorkerBusy || states["exited"] != model.WorkerExited {
		t.Fatalf("states = %#v", states)
	}
}

func TestListReportsTheMemoryLimitEachWorkerWasStartedWith(t *testing.T) {
	t.Parallel()
	engine := newFakeEngine()
	engine.addContainer("large-profile", "busy", "running")
	engine.addContainer("small-profile", "idle", "running")
	engine.addContainer("unlimited", "idle", "running")
	engine.setMemoryLimit("large-profile", 4<<30)
	engine.setMemoryLimit("small-profile", 2<<30)
	runtime := newTestRuntime(t, engine, &memoryArtifacts{})
	defer closeRuntime(t, runtime)

	workers, err := runtime.List(context.Background())
	if err != nil {
		t.Fatal(err)
	}

	limits := map[string]int64{}
	for _, worker := range workers {
		limits[worker.ID] = worker.MemoryLimitBytes
	}
	if limits["large-profile"] != 4<<30 || limits["small-profile"] != 2<<30 || limits["unlimited"] != 0 {
		t.Fatalf("memory limits = %#v", limits)
	}
}

func TestListReportsNoMemoryLimitWhenTheEngineReportsANonPositiveOne(t *testing.T) {
	t.Parallel()
	engine := newFakeEngine()
	engine.addContainer("negative", "idle", "running")
	engine.setMemoryLimit("negative", -1)
	runtime := newTestRuntime(t, engine, &memoryArtifacts{})
	defer closeRuntime(t, runtime)

	workers, err := runtime.List(context.Background())
	if err != nil {
		t.Fatal(err)
	}

	if len(workers) != 1 || workers[0].MemoryLimitBytes != 0 {
		t.Fatalf("workers = %#v", workers)
	}
}

func TestListReportsNoMemoryLimitWhenTheResponseCarriesNoHostConfig(t *testing.T) {
	t.Parallel()
	engine := newFakeEngine()
	engine.addContainer("no-host-config", "idle", "running")
	engine.setMemoryLimit("no-host-config", 4<<30)
	engine.omitHostConfig("no-host-config")
	runtime := newTestRuntime(t, engine, &memoryArtifacts{})
	defer closeRuntime(t, runtime)

	workers, err := runtime.List(context.Background())
	if err != nil {
		t.Fatal(err)
	}

	if len(workers) != 1 || workers[0].MemoryLimitBytes != 0 {
		t.Fatalf("workers = %#v", workers)
	}
}

func TestListReportsInvalidWorkerStateDiagnostics(t *testing.T) {
	t.Parallel()
	engine := newFakeEngine()
	engine.addContainer("truncated", "comp", "running")
	var reported []error
	options := testOptions(&memoryArtifacts{})
	options.OnError = func(err error) { reported = append(reported, err) }
	runtime, err := New(engine, options)
	if err != nil {
		t.Fatal(err)
	}
	defer closeRuntime(t, runtime)

	workers, err := runtime.List(context.Background())
	if err != nil {
		t.Fatal(err)
	}

	if len(workers) != 1 || workers[0].State != model.WorkerStarting {
		t.Fatalf("workers = %#v, want unknown state preserved as Starting", workers)
	}
	if len(reported) != 2 {
		t.Fatalf("reported = %#v, want diagnostic plus wrapped read failure", reported)
	}
	if !strings.Contains(reported[0].Error(), `tarSize=4 rawHex=636f6d70`) {
		t.Fatalf("diagnostic = %v, want tar size and hex bytes for comp", reported[0])
	}
	if !strings.Contains(reported[1].Error(), `invalid worker state "comp"`) {
		t.Fatalf("read failure = %v, want invalid worker state error", reported[1])
	}
}

func TestListSuppressesStateReadFailureWhenContainerIsGoneOrNotRunning(t *testing.T) {
	t.Parallel()
	rwLayerNil := cerrdefs.ErrInternal.WithMessage("RWLayer of container is unexpectedly nil")

	t.Run("not found on re-inspect", func(t *testing.T) {
		t.Parallel()
		engine := newFakeEngine()
		engine.addContainer("gone", "idle", "running")
		engine.failStateCopy("gone", rwLayerNil)
		engine.containers["gone"].state = "exited"
		var reported []error
		options := testOptions(&memoryArtifacts{})
		options.OnError = func(err error) { reported = append(reported, err) }
		runtime, err := New(engine, options)
		if err != nil {
			t.Fatal(err)
		}
		defer closeRuntime(t, runtime)

		workers, err := runtime.List(context.Background())
		if err != nil {
			t.Fatal(err)
		}
		if len(workers) != 1 || workers[0].State != model.WorkerExited {
			t.Fatalf("workers = %#v, want benign teardown classified as exited", workers)
		}
		if len(reported) != 0 {
			t.Fatalf("reported = %#v, want no OnError for benign teardown", reported)
		}
	})

	t.Run("not found on memory inspect", func(t *testing.T) {
		t.Parallel()
		engine := newFakeEngine()
		engine.addContainer("gone", "idle", "running")
		engine.failInspect("gone", cerrdefs.ErrNotFound.WithMessage("container missing"))
		engine.failStateCopy("gone", rwLayerNil)
		var reported []error
		options := testOptions(&memoryArtifacts{})
		options.OnError = func(err error) { reported = append(reported, err) }
		runtime, err := New(engine, options)
		if err != nil {
			t.Fatal(err)
		}
		defer closeRuntime(t, runtime)

		workers, err := runtime.List(context.Background())
		if err != nil {
			t.Fatal(err)
		}
		if len(workers) != 1 || workers[0].State != model.WorkerExited {
			t.Fatalf("workers = %#v, want benign teardown classified as exited", workers)
		}
		if len(reported) != 0 {
			t.Fatalf("reported = %#v, want no OnError when memory inspect fails during teardown", reported)
		}
	})

	t.Run("still running on re-inspect", func(t *testing.T) {
		t.Parallel()
		engine := newFakeEngine()
		engine.addContainer("live", "idle", "running")
		engine.failStateCopy("live", rwLayerNil)
		var reported []error
		options := testOptions(&memoryArtifacts{})
		options.OnError = func(err error) { reported = append(reported, err) }
		runtime, err := New(engine, options)
		if err != nil {
			t.Fatal(err)
		}
		defer closeRuntime(t, runtime)

		workers, err := runtime.List(context.Background())
		if err != nil {
			t.Fatal(err)
		}
		if len(workers) != 1 || workers[0].State != model.WorkerStarting {
			t.Fatalf("workers = %#v, want unresolved read failure to stay Starting", workers)
		}
		if len(reported) != 1 {
			t.Fatalf("reported = %#v, want the state read failure surfaced once", reported)
		}
		if !strings.Contains(reported[0].Error(), "RWLayer") {
			t.Fatalf("reported = %v, want the daemon copy failure preserved", reported[0])
		}
	})
}

func TestListKeepsWorkerStateWhenTheMemoryLimitCannotBeRead(t *testing.T) {
	t.Parallel()
	engine := newFakeEngine()
	engine.addContainer("unreadable", "idle", "running")
	engine.failInspect("unreadable", errors.New("engine refused inspect"))
	var reported []error
	options := testOptions(&memoryArtifacts{})
	options.OnError = func(err error) { reported = append(reported, err) }
	runtime, err := New(engine, options)
	if err != nil {
		t.Fatal(err)
	}
	defer closeRuntime(t, runtime)

	workers, err := runtime.List(context.Background())
	if err != nil {
		t.Fatal(err)
	}

	if len(workers) != 1 || workers[0].State != model.WorkerIdle || workers[0].MemoryLimitBytes != 0 {
		t.Fatalf("workers = %#v", workers)
	}
	if len(reported) != 1 {
		t.Fatalf("reported = %v, want the limit read surfaced once", reported)
	}
}

func TestListAdoptsAllContainersBeforeStartingFinalizers(t *testing.T) {
	t.Parallel()
	engine := newFakeEngine()
	engine.addContainer("exited", "completed", "exited")
	sink := &memoryArtifacts{}
	runtime := newTestRuntime(t, engine, sink)
	defer closeRuntime(t, runtime)
	if _, err := runtime.List(context.Background()); err != nil {
		t.Fatal(err)
	}
	sink.mu.Lock()
	defer sink.mu.Unlock()
	if len(sink.events) == 0 || sink.events[0] != "adopt" || len(sink.adopted[0]) != 1 || sink.adopted[0][0].ContainerID != "exited" {
		t.Fatalf("artifact lifecycle events = %v adopted=%#v", sink.events, sink.adopted)
	}
}

func TestArtifactPersistenceFailureRetainsExitedContainerAndListRetries(t *testing.T) {
	t.Parallel()
	engine := newFakeEngine()
	engine.setLogFrames(fakeLogFrame{stream: 1, payload: resourceEvidenceLogMarker + compactResourceEvidence(t, completeResourceEvidence) + "\n"})
	engine.resourceCopyErr = errors.New("RWLayer of container is unexpectedly nil")
	engine.addContainer("retry-worker", "completed", "exited")
	sink := &memoryArtifacts{finalizeErr: errors.New("durable index unavailable")}
	recorder := &recordingTelemetry{}
	options := testOptions(sink)
	options.Telemetry = recorder
	runtime, err := New(engine, options)
	if err != nil {
		t.Fatal(err)
	}
	defer closeRuntime(t, runtime)
	if _, err := runtime.List(context.Background()); err != nil {
		t.Fatal(err)
	}
	firstWatch := runtime.watchForTest("retry-worker")
	engine.signalExit("retry-worker")
	ctx, cancel := context.WithTimeout(context.Background(), time.Second)
	defer cancel()
	if err := waitForWatch(ctx, firstWatch); err == nil || !strings.Contains(err.Error(), "durable index unavailable") {
		t.Fatalf("first finalization error = %v", err)
	}
	if !engine.hasContainer("retry-worker") {
		t.Fatal("artifact failure deleted the only diagnostic retry source")
	}

	sink.mu.Lock()
	sink.finalizeErr = nil
	sink.mu.Unlock()
	if _, err := runtime.List(context.Background()); err != nil {
		t.Fatal(err)
	}
	secondWatch := runtime.watchForTest("retry-worker")
	engine.signalExit("retry-worker")
	if err := waitForWatch(ctx, secondWatch); err != nil {
		t.Fatalf("retry finalization: %v", err)
	}
	if engine.hasContainer("retry-worker") {
		t.Fatal("successfully persisted exited container was not removed")
	}
	if engine.resourceCopyCount() != 0 {
		t.Fatalf("marker replay made %d resource archive copies", engine.resourceCopyCount())
	}
	_, finalizations := recorder.snapshot()
	if len(finalizations) != 2 || !finalizations[0].value.RecordResourceEvidence || finalizations[1].value.RecordResourceEvidence {
		t.Fatalf("retry resource recording flags = %#v", finalizations)
	}
}

func TestResourceEvidencePersistenceFailureRetriesMarkerWithoutDuplicateArchiveEvidence(t *testing.T) {
	t.Parallel()
	engine := newFakeEngine()
	engine.setLogFrames(fakeLogFrame{stream: 1, payload: resourceEvidenceLogMarker + compactResourceEvidence(t, completeResourceEvidence) + "\n"})
	engine.resourceCopyErr = errors.New("RWLayer of container retry-evidence-worker is unexpectedly nil")
	engine.addContainer("retry-evidence-worker", "completed", "exited")
	sink := &memoryArtifacts{resourceErr: errors.New("resource store unavailable")}
	recorder := &recordingTelemetry{}
	options := testOptions(sink)
	options.Telemetry = recorder
	runtime, err := New(engine, options)
	if err != nil {
		t.Fatal(err)
	}
	defer closeRuntime(t, runtime)
	if _, err := runtime.List(context.Background()); err != nil {
		t.Fatal(err)
	}
	firstWatch := runtime.watchForTest("retry-evidence-worker")
	engine.signalExit("retry-evidence-worker")
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	if err := waitForWatch(ctx, firstWatch); err == nil || !strings.Contains(err.Error(), "resource store unavailable") {
		t.Fatalf("first finalization error = %v", err)
	}
	if !engine.hasContainer("retry-evidence-worker") {
		t.Fatal("resource evidence persistence failure removed retry source")
	}

	sink.mu.Lock()
	sink.resourceErr = nil
	sink.mu.Unlock()
	if _, err := runtime.List(context.Background()); err != nil {
		t.Fatal(err)
	}
	secondWatch := runtime.watchForTest("retry-evidence-worker")
	engine.signalExit("retry-evidence-worker")
	if err := waitForWatch(ctx, secondWatch); err != nil {
		t.Fatalf("retry finalization: %v", err)
	}
	if engine.hasContainer("retry-evidence-worker") {
		t.Fatal("successfully persisted retry evidence did not remove container")
	}
	if engine.resourceCopyCount() != 0 {
		t.Fatalf("marker retry made %d resource archive copies", engine.resourceCopyCount())
	}
	sink.mu.Lock()
	resourceAttempts := len(sink.resources)
	sink.mu.Unlock()
	if resourceAttempts != 2 {
		t.Fatalf("resource persistence attempts = %d, want 2", resourceAttempts)
	}
	_, finalizations := recorder.snapshot()
	if len(finalizations) != 2 || finalizations[0].value.RecordResourceEvidence || !finalizations[1].value.RecordResourceEvidence {
		t.Fatalf("resource retry recording flags = %#v", finalizations)
	}
}

func TestWaitNotFoundIsBoundedMissingLifecycleEvidence(t *testing.T) {
	t.Parallel()
	engine := newFakeEngine()
	engine.addContainer("vanished-worker", "completed", "exited")
	recorder := &recordingTelemetry{}
	var reported []error
	options := testOptions(&memoryArtifacts{})
	options.Telemetry = recorder
	options.OnError = func(err error) { reported = append(reported, err) }
	runtime, err := New(engine, options)
	if err != nil {
		t.Fatal(err)
	}
	defer closeRuntime(t, runtime)
	if _, err := runtime.List(context.Background()); err != nil {
		t.Fatal(err)
	}
	watch := runtime.watchForTest("vanished-worker")
	engine.signalMissingWait("vanished-worker")
	ctx, cancel := context.WithTimeout(context.Background(), time.Second)
	defer cancel()
	if err := waitForWatch(ctx, watch); err != nil {
		t.Fatalf("Docker disappearance became runtime error: %v", err)
	}
	if len(reported) != 0 {
		t.Fatalf("Docker disappearance reported as adapter failure: %v", reported)
	}
	_, finalizations := recorder.snapshot()
	if len(finalizations) != 1 || telemetry.ClassifyWorkerFinalization(finalizations[0].value) != telemetry.WorkerFinalizationUnknown || finalizations[0].value.ResourceEvidence == nil || finalizations[0].value.ResourceEvidence.Status != "missing" {
		t.Fatalf("missing lifecycle telemetry = %#v", finalizations)
	}
}

func TestWaitFailureRecoversStoppedContainerExitCodeFromInspect(t *testing.T) {
	t.Parallel()
	engine := newFakeEngine()
	engine.addContainer("inspect-worker", "completed", "exited")
	engine.setExitCode("inspect-worker", 23)
	recorder := &recordingTelemetry{}
	options := testOptions(&memoryArtifacts{})
	options.Telemetry = recorder
	runtime, err := New(engine, options)
	if err != nil {
		t.Fatal(err)
	}
	defer closeRuntime(t, runtime)
	if _, err := runtime.List(context.Background()); err != nil {
		t.Fatal(err)
	}
	watch := runtime.watchForTest("inspect-worker")
	engine.signalWaitError("inspect-worker", errors.New("wait stream reset"))
	ctx, cancel := context.WithTimeout(context.Background(), time.Second)
	defer cancel()
	if err := waitForWatch(ctx, watch); err != nil {
		t.Fatal(err)
	}
	_, finalizations := recorder.snapshot()
	if len(finalizations) != 1 || !finalizations[0].value.ExitObserved || finalizations[0].value.ExitCode != 23 || telemetry.ClassifyWorkerFinalization(finalizations[0].value) != telemetry.WorkerFinalizationWorkerError {
		t.Fatalf("inspect fallback finalization = %#v", finalizations)
	}
}

func TestStuckLogStreamIsCanceledBeforeWatchRetry(t *testing.T) {
	t.Parallel()
	engine := newFakeEngine()
	engine.blockLogs = true
	engine.addContainer("stuck-worker", "completed", "running")
	options := testOptions(&memoryArtifacts{})
	options.FinalizationTimeout = 10 * time.Millisecond
	runtime, err := New(engine, options)
	if err != nil {
		t.Fatal(err)
	}
	defer closeRuntime(t, runtime)
	if _, err := runtime.List(context.Background()); err != nil {
		t.Fatal(err)
	}
	first := runtime.watchForTest("stuck-worker")
	engine.signalExit("stuck-worker")
	ctx, cancel := context.WithTimeout(context.Background(), time.Second)
	defer cancel()
	if err := waitForWatch(ctx, first); err == nil || !strings.Contains(err.Error(), "log stream did not close") {
		t.Fatalf("first finalization error = %v", err)
	}
	if active, maximum := engine.logStreamCounts(); active != 0 || maximum != 1 {
		t.Fatalf("log streams after timeout active=%d max=%d", active, maximum)
	}
	if _, err := runtime.List(context.Background()); err != nil {
		t.Fatal(err)
	}
	deadline := time.Now().Add(time.Second)
	for {
		active, maximum := engine.logStreamCounts()
		if active == 1 {
			if maximum != 1 {
				t.Fatalf("retry overlapped prior log writer active=%d max=%d", active, maximum)
			}
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("retry log writer did not start; active=%d max=%d", active, maximum)
		}
		time.Sleep(time.Millisecond)
	}
}

func TestFinalizationTimeoutDefersResourceEvidenceUntilRealRetry(t *testing.T) {
	t.Parallel()
	engine := newFakeEngine()
	engine.setBlockLogs(true)
	engine.addContainer("retry-evidence-worker", "completed", "running")
	sink := &memoryArtifacts{}
	artifacts := newDrainSignalingArtifacts(sink)
	recorder := &recordingTelemetry{}
	options := testOptions(artifacts)
	options.FinalizationTimeout = 200 * time.Millisecond
	options.Telemetry = recorder
	runtime, err := New(engine, options)
	if err != nil {
		t.Fatal(err)
	}
	defer closeRuntime(t, runtime)
	if _, err := runtime.List(context.Background()); err != nil {
		t.Fatal(err)
	}
	first := runtime.watchForTest("retry-evidence-worker")
	engine.signalExit("retry-evidence-worker")
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	if err := waitForWatch(ctx, first); err == nil || !strings.Contains(err.Error(), "log stream did not close") {
		t.Fatalf("first finalization error = %v", err)
	}
	sink.mu.Lock()
	firstResources := append([]ResourceEvidence(nil), sink.resources...)
	sink.mu.Unlock()
	if len(firstResources) != 0 {
		t.Fatalf("timeout persisted immutable fallback evidence: %#v", firstResources)
	}

	engine.setBlockLogs(false)
	artifacts.arm()
	if _, err := runtime.List(context.Background()); err != nil {
		t.Fatal(err)
	}
	second := runtime.watchForTest("retry-evidence-worker")
	waitForSignal(t, artifacts.drained, "retry log stream did not drain")
	engine.signalExit("retry-evidence-worker")
	if err := waitForWatch(ctx, second); err != nil {
		t.Fatalf("resource evidence retry failed: %v", err)
	}
	sink.mu.Lock()
	resources := append([]ResourceEvidence(nil), sink.resources...)
	sink.mu.Unlock()
	if len(resources) != 1 || resources[0].Source != resourceEvidenceSourceCgroup || resources[0].Status != "complete" {
		t.Fatalf("retry resource evidence = %#v, want one real cgroup record", resources)
	}
	_, finalizations := recorder.snapshot()
	recorded := 0
	for _, finalization := range finalizations {
		if finalization.value.RecordResourceEvidence {
			recorded++
		}
	}
	if len(finalizations) != 2 || recorded != 1 || !finalizations[1].value.RecordResourceEvidence || finalizations[1].value.ResourceEvidence == nil || finalizations[1].value.ResourceEvidence.Status != "complete" {
		t.Fatalf("retry finalization telemetry = %#v", finalizations)
	}
}

func TestNewRejectsMutableImageAndMissingArtifactSink(t *testing.T) {
	t.Parallel()
	base := testOptions(&memoryArtifacts{})
	base.Image = "ghcr.io/actions/actions-runner:latest"
	if _, err := New(newFakeEngine(), base); err == nil {
		t.Fatal("mutable image accepted")
	}
	base = testOptions(nil)
	if _, err := New(newFakeEngine(), base); err == nil {
		t.Fatal("missing artifact sink accepted")
	}
}

func TestFileArtifactSinkUsesPrivateAtomicFiles(t *testing.T) {
	t.Parallel()
	root := t.TempDir()
	jobs := newTestJobStore(t, filepath.Join(root, "state"))
	sink, err := NewFileArtifactSink(filepath.Join(root, "logs"), filepath.Join(root, "diag"), jobs, testJobACL{}, ArtifactPolicy{
		MaxFileSizeBytes: 1 << 20, RawDiagnosticMaxInputBytes: 2 << 20,
		Retention: time.Hour, TotalCapBytes: 4 << 20, CleanupEvery: time.Minute,
	})
	if err != nil {
		t.Fatal(err)
	}
	metadata := ArtifactMetadata{ContainerID: "abcdef0123456789", PoolID: "org", WorkerName: "worker/unsafe", StartedAt: time.Unix(1, 0)}
	log, err := sink.OpenLog(context.Background(), metadata)
	if err != nil {
		t.Fatal(err)
	}
	_, _ = log.Write([]byte("runner output"))
	if err := log.Close(); err != nil {
		t.Fatal(err)
	}
	record, err := jobs.FindByRunner(context.Background(), metadata.PoolID, metadata.WorkerName)
	if err != nil {
		t.Fatal(err)
	}
	firstContents, err := os.ReadFile(record.LogPath)
	if err != nil || string(firstContents) != "runner output" {
		t.Fatalf("first log = %q err=%v", firstContents, err)
	}
	retry, err := sink.OpenLog(context.Background(), metadata)
	if err != nil {
		t.Fatal(err)
	}
	_, _ = retry.Write([]byte("replacement output"))
	beforePublish, err := os.ReadFile(record.LogPath)
	if err != nil || string(beforePublish) != "runner output" {
		t.Fatalf("retry modified durable log before close: %q err=%v", beforePublish, err)
	}
	if err := retry.Close(); err != nil {
		t.Fatal(err)
	}
	afterPublish, err := os.ReadFile(record.LogPath)
	if err != nil || string(afterPublish) != "replacement output" {
		t.Fatalf("atomic replacement log = %q err=%v", afterPublish, err)
	}
	if err := sink.WriteDiagnostics(context.Background(), metadata, strings.NewReader("tar bytes")); err != nil {
		t.Fatal(err)
	}
	logs, _ := filepath.Glob(filepath.Join(root, "logs", "*.log"))
	diagnostics, _ := filepath.Glob(filepath.Join(root, "diag", "*.tar.gz"))
	if len(logs) != 1 || len(diagnostics) != 1 || strings.Contains(filepath.Base(logs[0]), "/") {
		t.Fatalf("logs=%v diagnostics=%v", logs, diagnostics)
	}
	if info, err := os.Stat(logs[0]); err != nil || info.Size() != int64(len("replacement output")) {
		t.Fatalf("log info=%v error=%v", info, err)
	}
}

func newTestRuntime(t *testing.T, engine *fakeEngine, sink ArtifactSink) *Runtime {
	t.Helper()
	runtime, err := New(engine, testOptions(sink))
	if err != nil {
		t.Fatal(err)
	}
	return runtime
}

func testOptions(sink ArtifactSink) Options {
	return Options{
		HostID: "melo-desk-001", ControllerVersion: "test", Image: pinnedTestImage,
		DockerLogMaxSizeBytes: 10 << 20, DockerLogMaxFiles: 3,
		IdleConfirmationWindow: time.Millisecond, FinalizationTimeout: time.Second,
		ImagePullTimeout: time.Second,
		Artifacts:        sink,
	}
}

type fakeContainer struct {
	id             string
	labels         map[string]string
	state          string
	hookState      string
	created        int64
	stateReads     int
	stateCopyErr   error
	changeAfter    int
	changeTo       string
	exitCode       int
	memoryLimit    int64
	omitHostConfig bool
	inspectErr     error
	waitResult     chan containertypes.WaitResponse
	waitError      chan error
}

type fakeLogFrame struct {
	stream  byte
	payload string
}

type fakeEngine struct {
	listErr             error
	mu                  sync.Mutex
	imagePresent        bool
	pulls               int
	pullImage           string
	pullCloseErr        error
	pullBlocksForever   bool
	created             client.ContainerCreateOptions
	containers          map[string]*fakeContainer
	calls               []string
	stops               int
	kills               int
	stopTimeout         *int
	attached            bytes.Buffer
	attachWrites        int
	attachWriteErrorAt  int
	attachCloseWriteErr error
	platform            system.Info
	blockLogs           bool
	activeLogs          int
	maximumLogs         int
	resourceCopyErr     error
	resourceCopies      int
	logFrames           []fakeLogFrame
}

func newFakeEngine() *fakeEngine {
	return &fakeEngine{
		imagePresent: true,
		containers:   map[string]*fakeContainer{},
		platform:     system.Info{OSType: "linux", Architecture: "amd64"},
	}
}

func (e *fakeEngine) ImageInspect(context.Context, string, ...client.ImageInspectOption) (client.ImageInspectResult, error) {
	e.mu.Lock()
	defer e.mu.Unlock()
	if !e.imagePresent {
		return client.ImageInspectResult{}, cerrdefs.ErrNotFound.WithMessage("missing image")
	}
	return client.ImageInspectResult{}, nil
}

func (e *fakeEngine) ImagePull(_ context.Context, image string, _ client.ImagePullOptions) (client.ImagePullResponse, error) {
	e.mu.Lock()
	e.pulls++
	e.pullImage = image
	e.imagePresent = true
	blocks := e.pullBlocksForever
	e.mu.Unlock()
	return &fakePull{closeErr: e.pullCloseErr, blockWait: blocks}, nil
}

func (e *fakeEngine) Info(context.Context, client.InfoOptions) (client.SystemInfoResult, error) {
	e.mu.Lock()
	defer e.mu.Unlock()
	return client.SystemInfoResult{Info: e.platform}, nil
}

func (e *fakeEngine) ContainerList(context.Context, client.ContainerListOptions) (client.ContainerListResult, error) {
	e.mu.Lock()
	defer e.mu.Unlock()
	if e.listErr != nil {
		return client.ContainerListResult{}, e.listErr
	}
	items := make([]containertypes.Summary, 0, len(e.containers))
	for _, container := range e.containers {
		items = append(items, containertypes.Summary{ID: container.id, Labels: cloneLabels(container.labels), State: containertypes.ContainerState(container.state), Created: container.created})
	}
	return client.ContainerListResult{Items: items}, nil
}

func (e *fakeEngine) ContainerCreate(_ context.Context, options client.ContainerCreateOptions) (client.ContainerCreateResult, error) {
	e.mu.Lock()
	defer e.mu.Unlock()
	e.created = options
	id := "created-container"
	e.containers[id] = &fakeContainer{
		id: id, labels: cloneLabels(options.Config.Labels), state: "created", hookState: "idle", created: time.Now().Unix(),
		memoryLimit: options.HostConfig.Memory,
		waitResult:  make(chan containertypes.WaitResponse, 1), waitError: make(chan error, 1),
	}
	return client.ContainerCreateResult{ID: id}, nil
}

func (e *fakeEngine) ContainerAttach(context.Context, string, client.ContainerAttachOptions) (client.ContainerAttachResult, error) {
	e.mu.Lock()
	defer e.mu.Unlock()
	connection := &recordingConnection{engine: e}
	return client.ContainerAttachResult{HijackedResponse: client.NewHijackedResponse(connection, "")}, nil
}

func (e *fakeEngine) ContainerInspect(_ context.Context, id string, _ client.ContainerInspectOptions) (client.ContainerInspectResult, error) {
	e.mu.Lock()
	defer e.mu.Unlock()
	container, ok := e.containers[id]
	if !ok {
		return client.ContainerInspectResult{}, cerrdefs.ErrNotFound.WithMessage("container missing")
	}
	if container.inspectErr != nil {
		return client.ContainerInspectResult{}, container.inspectErr
	}
	response := containertypes.InspectResponse{
		ID:     id,
		State:  &containertypes.State{Running: container.state == "running", ExitCode: container.exitCode},
		Config: &containertypes.Config{Labels: cloneLabels(container.labels)},
	}
	if !container.omitHostConfig {
		response.HostConfig = &containertypes.HostConfig{
			Resources: containertypes.Resources{Memory: container.memoryLimit},
		}
	}
	return client.ContainerInspectResult{Container: response}, nil
}

func (e *fakeEngine) ContainerStart(_ context.Context, id string, _ client.ContainerStartOptions) (client.ContainerStartResult, error) {
	e.mu.Lock()
	defer e.mu.Unlock()
	e.containers[id].state = "running"
	e.calls = append(e.calls, "start:"+id)
	return client.ContainerStartResult{}, nil
}

func (e *fakeEngine) ContainerWait(_ context.Context, id string, _ client.ContainerWaitOptions) client.ContainerWaitResult {
	e.mu.Lock()
	defer e.mu.Unlock()
	container := e.containers[id]
	return client.ContainerWaitResult{Result: container.waitResult, Error: container.waitError}
}

func (e *fakeEngine) ContainerLogs(_ context.Context, id string, _ client.ContainerLogsOptions) (client.ContainerLogsResult, error) {
	e.mu.Lock()
	if _, ok := e.containers[id]; !ok {
		e.mu.Unlock()
		return nil, cerrdefs.ErrNotFound.WithMessage("container missing")
	}
	if e.blockLogs {
		e.activeLogs++
		if e.activeLogs > e.maximumLogs {
			e.maximumLogs = e.activeLogs
		}
		e.mu.Unlock()
		return &blockingLogReader{closed: make(chan struct{}), onClose: func() {
			e.mu.Lock()
			e.activeLogs--
			e.mu.Unlock()
		}}, nil
	}
	frames := append([]fakeLogFrame(nil), e.logFrames...)
	e.mu.Unlock()
	var buffer bytes.Buffer
	if len(frames) == 0 {
		frames = []fakeLogFrame{{stream: 1, payload: "runner output\n"}}
	}
	for _, frame := range frames {
		payload := []byte(frame.payload)
		header := make([]byte, 8)
		header[0] = frame.stream
		binary.BigEndian.PutUint32(header[4:], uint32(len(payload)))
		_, _ = buffer.Write(header)
		_, _ = buffer.Write(payload)
	}
	return io.NopCloser(bytes.NewReader(buffer.Bytes())), nil
}

func (e *fakeEngine) CopyFromContainer(_ context.Context, id string, options client.CopyFromContainerOptions) (client.CopyFromContainerResult, error) {
	e.mu.Lock()
	defer e.mu.Unlock()
	container, ok := e.containers[id]
	if !ok {
		return client.CopyFromContainerResult{}, cerrdefs.ErrNotFound.WithMessage("container missing")
	}
	e.calls = append(e.calls, "copy:"+options.SourcePath)
	if options.SourcePath == defaultStatePath {
		container.stateReads++
		if container.stateCopyErr != nil {
			return client.CopyFromContainerResult{}, container.stateCopyErr
		}
		state := container.hookState
		if container.changeAfter > 0 && container.stateReads > container.changeAfter {
			state = container.changeTo
			container.hookState = state
		}
		return client.CopyFromContainerResult{Content: io.NopCloser(bytes.NewReader(tarFile("state", []byte(state))))}, nil
	}
	if options.SourcePath == defaultResourceEvidencePath {
		e.resourceCopies++
		if e.resourceCopyErr != nil {
			return client.CopyFromContainerResult{}, e.resourceCopyErr
		}
		return client.CopyFromContainerResult{Content: io.NopCloser(bytes.NewReader(tarFile("cgroup-terminal.json", []byte(completeResourceEvidence))))}, nil
	}
	return client.CopyFromContainerResult{Content: io.NopCloser(bytes.NewReader(tarFile("_diag/Runner_test.log", []byte("diagnostics"))))}, nil
}

func (e *fakeEngine) ContainerStop(_ context.Context, id string, options client.ContainerStopOptions) (client.ContainerStopResult, error) {
	e.mu.Lock()
	container, ok := e.containers[id]
	if !ok {
		e.mu.Unlock()
		return client.ContainerStopResult{}, cerrdefs.ErrNotFound.WithMessage("container missing")
	}
	e.stops++
	if options.Timeout != nil {
		value := *options.Timeout
		e.stopTimeout = &value
	}
	container.state = "exited"
	e.calls = append(e.calls, "stop:"+id)
	e.mu.Unlock()
	container.waitResult <- containertypes.WaitResponse{StatusCode: 0}
	return client.ContainerStopResult{}, nil
}

func (e *fakeEngine) ContainerKill(_ context.Context, id string, _ client.ContainerKillOptions) (client.ContainerKillResult, error) {
	e.mu.Lock()
	container, ok := e.containers[id]
	if !ok {
		e.mu.Unlock()
		return client.ContainerKillResult{}, cerrdefs.ErrNotFound.WithMessage("container missing")
	}
	e.kills++
	container.state = "exited"
	e.calls = append(e.calls, "kill:"+id)
	e.mu.Unlock()
	container.waitResult <- containertypes.WaitResponse{StatusCode: 137}
	return client.ContainerKillResult{}, nil
}

func (e *fakeEngine) ContainerRemove(_ context.Context, id string, _ client.ContainerRemoveOptions) (client.ContainerRemoveResult, error) {
	e.mu.Lock()
	defer e.mu.Unlock()
	e.calls = append(e.calls, "remove:"+id)
	delete(e.containers, id)
	return client.ContainerRemoveResult{}, nil
}

func (e *fakeEngine) failStateCopy(id string, err error) {
	e.mu.Lock()
	defer e.mu.Unlock()
	e.containers[id].stateCopyErr = err
}

func (e *fakeEngine) addContainer(id, hookState, state string) {
	e.mu.Lock()
	defer e.mu.Unlock()
	e.containers[id] = &fakeContainer{
		id: id, state: state, hookState: hookState, created: time.Now().Unix(),
		labels:     map[string]string{managedLabel: "true", hostLabel: "melo-desk-001", poolLabel: "org", workerNameLabel: id, startedAtLabel: time.Now().UTC().Format(time.RFC3339Nano)},
		waitResult: make(chan containertypes.WaitResponse, 1), waitError: make(chan error, 1),
	}
}

func (e *fakeEngine) setMemoryLimit(id string, limit int64) {
	e.mu.Lock()
	defer e.mu.Unlock()
	e.containers[id].memoryLimit = limit
}

func (e *fakeEngine) omitHostConfig(id string) {
	e.mu.Lock()
	defer e.mu.Unlock()
	e.containers[id].omitHostConfig = true
}

func (e *fakeEngine) failInspect(id string, err error) {
	e.mu.Lock()
	defer e.mu.Unlock()
	e.containers[id].inspectErr = err
}

func (e *fakeEngine) changeStateAfterReads(id string, reads int, state string) {
	e.mu.Lock()
	defer e.mu.Unlock()
	e.containers[id].changeAfter = reads
	e.containers[id].changeTo = state
}

func (e *fakeEngine) signalExit(id string) {
	e.mu.Lock()
	result := e.containers[id].waitResult
	e.mu.Unlock()
	result <- containertypes.WaitResponse{StatusCode: 0}
}

func (e *fakeEngine) signalWaitError(id string, err error) {
	e.mu.Lock()
	result := e.containers[id].waitError
	e.mu.Unlock()
	result <- err
}

func (e *fakeEngine) signalMissingWait(id string) {
	e.mu.Lock()
	result := e.containers[id].waitError
	delete(e.containers, id)
	e.mu.Unlock()
	result <- cerrdefs.ErrNotFound.WithMessage("No such container")
}

func (e *fakeEngine) setExitCode(id string, exitCode int) {
	e.mu.Lock()
	defer e.mu.Unlock()
	e.containers[id].exitCode = exitCode
}

func (e *fakeEngine) hasContainer(id string) bool {
	e.mu.Lock()
	defer e.mu.Unlock()
	_, ok := e.containers[id]
	return ok
}

func (e *fakeEngine) setPlatform(osType, architecture string) {
	e.mu.Lock()
	defer e.mu.Unlock()
	e.platform.OSType = osType
	e.platform.Architecture = architecture
}

func (e *fakeEngine) createOptions() client.ContainerCreateOptions {
	e.mu.Lock()
	defer e.mu.Unlock()
	return e.created
}
func (e *fakeEngine) pullCount() int      { e.mu.Lock(); defer e.mu.Unlock(); return e.pulls }
func (e *fakeEngine) pulledImage() string { e.mu.Lock(); defer e.mu.Unlock(); return e.pullImage }
func (e *fakeEngine) stopCount() int      { e.mu.Lock(); defer e.mu.Unlock(); return e.stops }
func (e *fakeEngine) killCount() int      { e.mu.Lock(); defer e.mu.Unlock(); return e.kills }
func (e *fakeEngine) lastStopTimeout() *int {
	e.mu.Lock()
	defer e.mu.Unlock()
	if e.stopTimeout == nil {
		return nil
	}
	value := *e.stopTimeout
	return &value
}
func (e *fakeEngine) callsSnapshot() []string {
	e.mu.Lock()
	defer e.mu.Unlock()
	return append([]string(nil), e.calls...)
}
func (e *fakeEngine) attachedInput() string {
	e.mu.Lock()
	defer e.mu.Unlock()
	return e.attached.String()
}
func (e *fakeEngine) logStreamCounts() (int, int) {
	e.mu.Lock()
	defer e.mu.Unlock()
	return e.activeLogs, e.maximumLogs
}
func (e *fakeEngine) setBlockLogs(block bool) {
	e.mu.Lock()
	defer e.mu.Unlock()
	e.blockLogs = block
}

func (e *fakeEngine) setLogFrames(frames ...fakeLogFrame) {
	e.mu.Lock()
	defer e.mu.Unlock()
	e.logFrames = append([]fakeLogFrame(nil), frames...)
}

func (e *fakeEngine) resourceCopyCount() int {
	e.mu.Lock()
	defer e.mu.Unlock()
	return e.resourceCopies
}

type recordingConnection struct {
	engine *fakeEngine
}

type blockingLogReader struct {
	closed  chan struct{}
	onClose func()
	once    sync.Once
}

func (r *blockingLogReader) Read([]byte) (int, error) {
	<-r.closed
	return 0, io.EOF
}
func (r *blockingLogReader) Close() error {
	r.once.Do(func() {
		close(r.closed)
		if r.onClose != nil {
			r.onClose()
		}
	})
	return nil
}

func (*recordingConnection) Read([]byte) (int, error) { return 0, io.EOF }
func (c *recordingConnection) Write(value []byte) (int, error) {
	c.engine.mu.Lock()
	defer c.engine.mu.Unlock()
	c.engine.attachWrites++
	written, err := c.engine.attached.Write(value)
	if c.engine.attachWriteErrorAt == c.engine.attachWrites {
		return written, errors.New("write response lost after bytes were delivered")
	}
	return written, err
}
func (c *recordingConnection) CloseWrite() error {
	c.engine.mu.Lock()
	defer c.engine.mu.Unlock()
	return c.engine.attachCloseWriteErr
}
func (*recordingConnection) Close() error                     { return nil }
func (*recordingConnection) LocalAddr() net.Addr              { return testAddress("local") }
func (*recordingConnection) RemoteAddr() net.Addr             { return testAddress("remote") }
func (*recordingConnection) SetDeadline(time.Time) error      { return nil }
func (*recordingConnection) SetReadDeadline(time.Time) error  { return nil }
func (*recordingConnection) SetWriteDeadline(time.Time) error { return nil }

type testAddress string

func (a testAddress) Network() string { return string(a) }
func (a testAddress) String() string  { return string(a) }

func containsCall(calls []string, expected string) bool {
	return slices.Contains(calls, expected)
}

func waitForSignal(t *testing.T, signal <-chan struct{}, message string) {
	t.Helper()
	select {
	case <-signal:
	case <-time.After(time.Second):
		t.Fatal(message)
	}
}

type fakePull struct {
	closeErr  error
	blockWait bool
}

func (*fakePull) Read([]byte) (int, error) { return 0, io.EOF }
func (p *fakePull) Close() error           { return p.closeErr }
func (p *fakePull) Wait(ctx context.Context) error {
	if p.blockWait {
		<-ctx.Done()
		return ctx.Err()
	}
	return nil
}
func (*fakePull) JSONMessages(context.Context) iter.Seq2[jsonstream.Message, error] {
	return func(func(jsonstream.Message, error) bool) {}
}

type memoryArtifacts struct {
	mu              sync.Mutex
	logs            []*bufferWriteCloser
	diagnostics     [][]byte
	adopted         [][]ArtifactMetadata
	events          []string
	finalizeErr     error
	diagnosticErr   error
	resourceErr     error
	adoptErr        error
	resources       []ResourceEvidence
	resourceWritten bool
}

type recordedWorkerStart struct {
	poolID  string
	outcome telemetry.WorkerStartOutcome
}

type recordedWorkerFinalization struct {
	poolID string
	value  telemetry.WorkerFinalization
}

type recordingTelemetry struct {
	mu            sync.Mutex
	starts        []recordedWorkerStart
	finalizations []recordedWorkerFinalization
}

type blockingFinalizationTelemetry struct {
	*recordingTelemetry
	entered chan struct{}
	release chan struct{}
	once    sync.Once
}

func newBlockingFinalizationTelemetry() *blockingFinalizationTelemetry {
	return &blockingFinalizationTelemetry{
		recordingTelemetry: &recordingTelemetry{}, entered: make(chan struct{}), release: make(chan struct{}),
	}
}

func (r *blockingFinalizationTelemetry) WorkerFinalized(ctx context.Context, poolID string, value telemetry.WorkerFinalization) {
	r.once.Do(func() { close(r.entered) })
	<-r.release
	r.recordingTelemetry.WorkerFinalized(ctx, poolID, value)
}

type drainSignalingArtifacts struct {
	ArtifactSink
	mu      sync.Mutex
	armed   bool
	drained chan struct{}
	once    sync.Once
}

func newDrainSignalingArtifacts(inner ArtifactSink) *drainSignalingArtifacts {
	return &drainSignalingArtifacts{ArtifactSink: inner, drained: make(chan struct{})}
}

func (s *drainSignalingArtifacts) arm() {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.armed = true
}

func (s *drainSignalingArtifacts) OpenLog(ctx context.Context, metadata ArtifactMetadata) (io.WriteCloser, error) {
	writer, err := s.ArtifactSink.OpenLog(ctx, metadata)
	if err != nil {
		return nil, err
	}
	return &signalingWriteCloser{WriteCloser: writer, closed: s.signalDrained}, nil
}

func (s *drainSignalingArtifacts) signalDrained() {
	s.mu.Lock()
	armed := s.armed
	s.mu.Unlock()
	if armed {
		s.once.Do(func() { close(s.drained) })
	}
}

type signalingWriteCloser struct {
	io.WriteCloser
	closed func()
}

func (w *signalingWriteCloser) Close() error {
	err := w.WriteCloser.Close()
	w.closed()
	return err
}

type shutdownPhaseEngine struct {
	Engine
	phase   string
	entered chan struct{}
	once    sync.Once
}

func (e *shutdownPhaseEngine) signalEntered() { e.once.Do(func() { close(e.entered) }) }

func (e *shutdownPhaseEngine) ContainerLogs(ctx context.Context, id string, options client.ContainerLogsOptions) (client.ContainerLogsResult, error) {
	if e.phase != "log" {
		return e.Engine.ContainerLogs(ctx, id, options)
	}
	e.signalEntered()
	return &contextBlockingReadCloser{ctx: ctx}, nil
}

func (e *shutdownPhaseEngine) CopyFromContainer(ctx context.Context, id string, options client.CopyFromContainerOptions) (client.CopyFromContainerResult, error) {
	blocked := e.phase == "diagnostics-copy" && options.SourcePath == defaultDiagPath ||
		e.phase == "evidence-copy" && options.SourcePath == defaultResourceEvidencePath
	if !blocked {
		return e.Engine.CopyFromContainer(ctx, id, options)
	}
	e.signalEntered()
	<-ctx.Done()
	return client.CopyFromContainerResult{}, ctx.Err()
}

func (e *shutdownPhaseEngine) ContainerRemove(ctx context.Context, id string, options client.ContainerRemoveOptions) (client.ContainerRemoveResult, error) {
	if e.phase != "removal" {
		return e.Engine.ContainerRemove(ctx, id, options)
	}
	e.signalEntered()
	<-ctx.Done()
	return client.ContainerRemoveResult{}, ctx.Err()
}

type shutdownPhaseArtifacts struct {
	ArtifactSink
	phase   string
	entered chan struct{}
	once    sync.Once
}

func (s *shutdownPhaseArtifacts) signalEntered() { s.once.Do(func() { close(s.entered) }) }

func (s *shutdownPhaseArtifacts) WriteDiagnostics(ctx context.Context, metadata ArtifactMetadata, source io.Reader) error {
	if s.phase != "diagnostics-persist" {
		return s.ArtifactSink.WriteDiagnostics(ctx, metadata, source)
	}
	s.signalEntered()
	<-ctx.Done()
	return ctx.Err()
}

func (s *shutdownPhaseArtifacts) WriteResourceEvidence(ctx context.Context, metadata ArtifactMetadata, evidence ResourceEvidence) (bool, error) {
	if s.phase != "evidence-persist" {
		return s.ArtifactSink.WriteResourceEvidence(ctx, metadata, evidence)
	}
	s.signalEntered()
	<-ctx.Done()
	return false, ctx.Err()
}

func (s *shutdownPhaseArtifacts) Finalize(ctx context.Context, metadata ArtifactMetadata) error {
	if s.phase != "index" && s.phase != "index-with-artifact-failure" {
		return s.ArtifactSink.Finalize(ctx, metadata)
	}
	s.signalEntered()
	<-ctx.Done()
	if s.phase == "index-with-artifact-failure" {
		return errors.Join(ctx.Err(), errors.New("durable index failed"))
	}
	return ctx.Err()
}

type contextBlockingReadCloser struct {
	ctx context.Context
}

func (r *contextBlockingReadCloser) Read([]byte) (int, error) {
	<-r.ctx.Done()
	return 0, r.ctx.Err()
}
func (*contextBlockingReadCloser) Close() error { return nil }

func (r *recordingTelemetry) BeginReconcile(ctx context.Context) (context.Context, func(telemetry.ReconcileSnapshot, error)) {
	return ctx, func(telemetry.ReconcileSnapshot, error) {}
}
func (*recordingTelemetry) RecordCapacityCheckpoint(context.Context, time.Time, []telemetry.CapacityCheckpointPool) {
}
func (*recordingTelemetry) WorkerRegistered(context.Context, string, string, time.Duration, telemetry.WorkerStartOutcome) {
}
func (r *recordingTelemetry) WorkerStarted(_ context.Context, poolID, _ string, _ time.Duration, outcome telemetry.WorkerStartOutcome) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.starts = append(r.starts, recordedWorkerStart{poolID: poolID, outcome: outcome})
}
func (r *recordingTelemetry) WorkerFinalized(_ context.Context, poolID string, value telemetry.WorkerFinalization) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.finalizations = append(r.finalizations, recordedWorkerFinalization{poolID: poolID, value: value})
}
func (*recordingTelemetry) ObserveJobStarted(context.Context, string, time.Duration)  {}
func (*recordingTelemetry) ObserveJobCompleted(context.Context, string, string, bool) {}
func (r *recordingTelemetry) snapshot() ([]recordedWorkerStart, []recordedWorkerFinalization) {
	r.mu.Lock()
	defer r.mu.Unlock()
	return append([]recordedWorkerStart(nil), r.starts...), append([]recordedWorkerFinalization(nil), r.finalizations...)
}

func (s *memoryArtifacts) OpenLog(context.Context, ArtifactMetadata) (io.WriteCloser, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.events = append(s.events, "open-log")
	writer := &bufferWriteCloser{}
	s.logs = append(s.logs, writer)
	return writer, nil
}
func (s *memoryArtifacts) WriteDiagnostics(_ context.Context, _ ArtifactMetadata, source io.Reader) error {
	content, err := io.ReadAll(source)
	s.mu.Lock()
	defer s.mu.Unlock()
	s.events = append(s.events, "diagnostics")
	s.diagnostics = append(s.diagnostics, content)
	return errors.Join(err, s.diagnosticErr)
}
func (s *memoryArtifacts) WriteResourceEvidence(_ context.Context, _ ArtifactMetadata, evidence ResourceEvidence) (bool, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.events = append(s.events, "resources")
	s.resources = append(s.resources, evidence)
	if s.resourceErr != nil {
		return false, s.resourceErr
	}
	newlyPersisted := !s.resourceWritten
	s.resourceWritten = true
	return newlyPersisted, nil
}
func (s *memoryArtifacts) Finalize(context.Context, ArtifactMetadata) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.events = append(s.events, "finalize")
	return s.finalizeErr
}
func (s *memoryArtifacts) AdoptAndCleanup(_ context.Context, metadata []ArtifactMetadata) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.events = append(s.events, "adopt")
	s.adopted = append(s.adopted, append([]ArtifactMetadata(nil), metadata...))
	return s.adoptErr
}

func (r *Runtime) watchForTest(id string) *containerWatch {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.watches[id]
}

type testJobLocker struct{ mu sync.Mutex }

func (l *testJobLocker) Lock(context.Context) (func() error, error) {
	l.mu.Lock()
	return func() error { l.mu.Unlock(); return nil }, nil
}

type testJobACL struct{}

func (testJobACL) Harden(string) error { return nil }
func (testJobACL) Verify(string) error { return nil }

func newTestJobStore(t *testing.T, directory string) jobindex.Store {
	t.Helper()
	store, err := jobindex.NewFileStore(directory, &testJobLocker{}, testJobACL{})
	if err != nil {
		t.Fatal(err)
	}
	return store
}

type bufferWriteCloser struct{ bytes.Buffer }

func (*bufferWriteCloser) Close() error { return nil }

func tarFile(name string, content []byte) []byte {
	var buffer bytes.Buffer
	w := tar.NewWriter(&buffer)
	_ = w.WriteHeader(&tar.Header{Name: name, Mode: 0o600, Size: int64(len(content))})
	_, _ = w.Write(content)
	_ = w.Close()
	return buffer.Bytes()
}

func cloneLabels(labels map[string]string) map[string]string {
	copy := make(map[string]string, len(labels))
	for key, value := range labels {
		copy[key] = value
	}
	return copy
}

func assertCallBefore(t *testing.T, calls []string, first, second string) {
	t.Helper()
	firstIndex, secondIndex := -1, -1
	for index, call := range calls {
		if call == first && firstIndex < 0 {
			firstIndex = index
		}
		if call == second && secondIndex < 0 {
			secondIndex = index
		}
	}
	if firstIndex < 0 || secondIndex < 0 || firstIndex > secondIndex {
		t.Fatalf("calls = %v; want %q before %q", calls, first, second)
	}
}

type archiveLockEngine struct {
	*fakeEngine
	lockMu   sync.Mutex
	unlocked chan struct{}
}

func (e *archiveLockEngine) CopyFromContainer(ctx context.Context, id string, options client.CopyFromContainerOptions) (client.CopyFromContainerResult, error) {
	result, err := e.fakeEngine.CopyFromContainer(ctx, id, options)
	if err != nil || options.SourcePath != defaultDiagPath {
		return result, err
	}
	unlocked := make(chan struct{})
	e.lockMu.Lock()
	e.unlocked = unlocked
	e.lockMu.Unlock()
	result.Content = &lockedArchive{ctx: ctx, source: result.Content, unlocked: unlocked}
	return result, nil
}

func (e *archiveLockEngine) ContainerInspect(ctx context.Context, id string, options client.ContainerInspectOptions) (client.ContainerInspectResult, error) {
	e.lockMu.Lock()
	unlocked := e.unlocked
	e.lockMu.Unlock()
	if unlocked != nil {
		select {
		case <-unlocked:
		case <-ctx.Done():
			return client.ContainerInspectResult{}, ctx.Err()
		}
	}
	return e.fakeEngine.ContainerInspect(ctx, id, options)
}

type lockedArchive struct {
	ctx      context.Context
	source   io.ReadCloser
	unlocked chan struct{}
	once     sync.Once
}

func (a *lockedArchive) Read(value []byte) (int, error) {
	if err := a.ctx.Err(); err != nil {
		return 0, err
	}
	n, err := a.source.Read(value)
	if errors.Is(err, io.EOF) {
		a.once.Do(func() { close(a.unlocked) })
	}
	return n, err
}

func (a *lockedArchive) Close() error {
	a.once.Do(func() { close(a.unlocked) })
	return a.source.Close()
}

func TestDiagnosticsCaptureDoesNotInspectWhileArchiveStreamIsOpen(t *testing.T) {
	t.Parallel()
	engine := &archiveLockEngine{fakeEngine: newFakeEngine()}
	sink := &memoryArtifacts{}
	runtime, err := New(engine, testOptions(sink))
	if err != nil {
		t.Fatal(err)
	}
	defer closeRuntime(t, runtime)
	worker, err := runtime.Start(context.Background(), controller.StartWorkerRequest{
		PoolID: "org", Name: "worker", ResourceTier: "target_override",
		JITConfig: scaleset.NewRunnerJITConfig([]byte("jit"), 99),
		Limits:    config.Worker{CPUs: 1, Memory: 1 << 30, MemorySwap: 1 << 30, PIDs: 128},
	})
	if err != nil {
		t.Fatal(err)
	}
	watch := runtime.watchForTest(worker.ID)
	engine.signalExit(worker.ID)
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	if err := waitForWatch(ctx, watch); err != nil {
		t.Fatalf("diagnostics capture deadlocked on the open archive stream: %v", err)
	}
	if engine.hasContainer(worker.ID) {
		t.Fatal("worker was retained although its diagnostics could be captured")
	}
	sink.mu.Lock()
	defer sink.mu.Unlock()
	if len(sink.diagnostics) != 1 || len(sink.diagnostics[0]) == 0 {
		t.Fatalf("diagnostics = %d archives, want one nonempty archive", len(sink.diagnostics))
	}
}

func TestListSnapshotListsContainersWithoutArtifactAdoptionOrWatch(t *testing.T) {
	t.Parallel()
	engine := newFakeEngine()
	engine.addContainer("busy-worker", "busy", "running")
	engine.addContainer("exited-worker", "completed", "exited")
	sink := &memoryArtifacts{}
	runtime := newTestRuntime(t, engine, sink)
	defer closeRuntime(t, runtime)

	workers, err := runtime.ListSnapshot(context.Background())
	if err != nil {
		t.Fatalf("ListSnapshot error = %v", err)
	}
	if len(workers) != 2 {
		t.Fatalf("ListSnapshot returned %d workers, want 2", len(workers))
	}
	sink.mu.Lock()
	events := append([]string(nil), sink.events...)
	sink.mu.Unlock()
	if len(events) != 0 {
		t.Fatalf("ListSnapshot triggered artifact events %v, want none", events)
	}
	if watch := runtime.watchForTest("exited-worker"); watch != nil {
		t.Fatal("ListSnapshot started a finalizer watch; only List may adopt and watch")
	}
}

func TestListSuppressesOnErrorWhenCallerContextCanceled(t *testing.T) {
	t.Parallel()
	var reported []error
	options := testOptions(&memoryArtifacts{adoptErr: context.Canceled})
	options.OnError = func(err error) { reported = append(reported, err) }
	runtime, err := New(newFakeEngine(), options)
	if err != nil {
		t.Fatal(err)
	}
	defer closeRuntime(t, runtime)

	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if _, err := runtime.List(ctx); !errors.Is(err, context.Canceled) {
		t.Fatalf("List error = %v, want context.Canceled", err)
	}
	if len(reported) != 0 {
		t.Fatalf("OnError reported %v on canceled context, want none", reported)
	}
}

var _ Engine = (*fakeEngine)(nil)
var _ client.ImagePullResponse = (*fakePull)(nil)
