package app

import (
	"fmt"
	"os"
	"path/filepath"

	"github.com/melodic-software/ci-runner/internal/buildinfo"
	"github.com/melodic-software/ci-runner/internal/config"
	"github.com/melodic-software/ci-runner/internal/jobindex"
	dockerruntime "github.com/melodic-software/ci-runner/internal/runtime/docker"
	"github.com/melodic-software/ci-runner/internal/telemetry"
)

type runtimeAccessController interface {
	Harden(string) error
	Verify(string) error
}

type workerRuntimeOptions struct {
	cfg               config.Config
	manifest          CompatibilityManifest
	acl               runtimeAccessController
	jobs              jobindex.Store
	telemetryRecorder telemetry.Recorder
	onError           func(error)
}

func newWorkerRuntime(opts workerRuntimeOptions) (*dockerruntime.Runtime, error) {
	artifacts, err := newWorkerArtifactSink(opts.cfg, opts.acl, opts.jobs)
	if err != nil {
		return nil, err
	}
	return dockerruntime.NewLocal(dockerruntime.Options{
		HostID: opts.cfg.Host.ID, ControllerVersion: buildinfo.Version, Image: opts.manifest.WorkerReference(),
		DockerLogMaxSizeBytes: uint64(opts.cfg.Logs.Docker.MaxSize), DockerLogMaxFiles: opts.cfg.Logs.Docker.MaxFiles,
		IdleConfirmationWindow: opts.cfg.Drain.IdleConfirmationWindow.Duration,
		FinalizationTimeout:    opts.cfg.Logs.WorkerFinalizationTimeout.Duration,
		ImagePullTimeout:       opts.cfg.WorkerImage.PullTimeout.Duration,
		Artifacts:              artifacts, OnError: opts.onError, Telemetry: opts.telemetryRecorder,
	})
}

func controllerLogDirectory(cfg config.Config) string {
	return filepath.Join(cfg.Paths.Logs, "controller")
}

func workerLogDirectory(cfg config.Config) string {
	return filepath.Join(cfg.Paths.Logs, "workers")
}

func newWorkerArtifactSink(cfg config.Config, acl runtimeAccessController, jobs jobindex.Store) (*dockerruntime.FileArtifactSink, error) {
	workerLogs := workerLogDirectory(cfg)
	for _, directory := range []string{workerLogs, cfg.Paths.Diagnostics} {
		if err := ensureNoReparsePoints(directory); err != nil {
			return nil, fmt.Errorf("inspect worker artifact directory %q: %w", directory, err)
		}
		if err := os.MkdirAll(directory, 0o700); err != nil {
			return nil, fmt.Errorf("create worker artifact directory %q: %w", directory, err)
		}
		if err := ensureNoReparsePoints(directory); err != nil {
			return nil, fmt.Errorf("inspect worker artifact directory %q: %w", directory, err)
		}
		if err := acl.Harden(directory); err != nil {
			return nil, fmt.Errorf("secure worker artifact directory %q: %w", directory, err)
		}
	}
	return dockerruntime.NewFileArtifactSink(workerLogs, cfg.Paths.Diagnostics, jobs, acl, dockerruntime.ArtifactPolicy{
		MaxFileSizeBytes:           uint64(cfg.Logs.Diagnostics.MaxFileSize),
		RawDiagnosticMaxInputBytes: uint64(cfg.Logs.RawDiagnosticMaxInput),
		Retention:                  cfg.Logs.Diagnostics.Retention.Duration,
		TotalCapBytes:              uint64(cfg.Logs.Diagnostics.TotalCap),
		CleanupEvery:               cfg.Logs.CleanupEvery.Duration,
	})
}
