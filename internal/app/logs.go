package app

import (
	"cmp"
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"time"

	"github.com/melodic-software/ci-runner/internal/clock"
	"github.com/melodic-software/ci-runner/internal/jobindex"
	dockerruntime "github.com/melodic-software/ci-runner/internal/runtime/docker"
)

var safeJobID = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._-]{0,127}$`)

func (a *Application) logs(ctx context.Context, args []string) int {
	flags := flag.NewFlagSet("host logs", flag.ContinueOnError)
	flags.SetOutput(a.errOut)
	follow := flags.Bool("follow", false, "follow controller logs")
	jobID := flags.String("job", "", "show diagnostic artifacts for one job")
	cleanup := flags.Bool("cleanup", false, "run finalized worker-artifact retention now")
	audit := flags.Bool("audit", false, "report disk-vs-catalog worker artifact accounting")
	purge := flags.Bool("purge", false, "remove unreferenced worker artifacts")
	confirm := flags.Bool("confirm", false, "apply reference-based purge deletions")
	jsonOutput := flags.Bool("json", false, "write machine-readable audit or purge output")
	parseErr := flags.Parse(args)
	conflicting := modeCount(*follow, *jobID != "", *cleanup, *audit, *purge) > 1
	if parseErr != nil || flags.NArg() != 0 || conflicting {
		if conflicting {
			writeln(a.errOut, "--follow, --job, --cleanup, --audit, and --purge are mutually exclusive")
		}
		return ExitUsage
	}
	if *jsonOutput && !*audit && !*purge {
		writeln(a.errOut, "--json requires --audit or --purge")
		return ExitUsage
	}
	if *confirm && !*purge {
		writeln(a.errOut, "--confirm requires --purge")
		return ExitUsage
	}
	if a.dependencies.Logs == nil {
		writeln(a.errOut, "log reader is unavailable")
		return ExitInvalidConfig
	}
	if *cleanup {
		if err := a.dependencies.Logs.Cleanup(ctx); err != nil {
			writef(a.errOut, "clean up worker artifacts: %v\n", err)
			return ExitRuntime
		}
		writeln(a.out, "Finalized worker-artifact retention cleanup completed.")
		return ExitOK
	}
	if *audit {
		report, err := a.dependencies.Logs.Audit(ctx)
		if err != nil {
			writef(a.errOut, "audit worker artifacts: %v\n", err)
			return ExitRuntime
		}
		if *jsonOutput {
			if err := encodeJSON(a.out, report); err != nil {
				writef(a.errOut, "encode audit report: %v\n", err)
				return ExitRuntime
			}
			return ExitOK
		}
		writeArtifactAudit(a.out, report)
		return ExitOK
	}
	if *purge {
		result, err := a.dependencies.Logs.Purge(ctx, !*confirm)
		if err != nil {
			writef(a.errOut, "purge unreferenced worker artifacts: %v\n", err)
			return ExitRuntime
		}
		if *jsonOutput {
			if err := encodeJSON(a.out, result); err != nil {
				writef(a.errOut, "encode purge result: %v\n", err)
				return ExitRuntime
			}
			return ExitOK
		}
		writeArtifactPurge(a.out, result)
		return ExitOK
	}
	if err := a.dependencies.Logs.Write(ctx, a.out, *follow, *jobID); err != nil {
		writef(a.errOut, "read logs: %v\n", err)
		return ExitRuntime
	}
	return ExitOK
}

type FileLogs struct {
	ControllerDirectory string
	WorkerLogDirectory  string
	DiagnosticDirectory string
	Jobs                jobindex.Store
	Cleaner             LogCleaner
	PollInterval        time.Duration
}

type LogCleaner interface {
	Cleanup(context.Context) error
}

type LogCleanupFunc func(context.Context) error

func (f LogCleanupFunc) Cleanup(ctx context.Context) error { return f(ctx) }

func modeCount(values ...bool) int {
	count := 0
	for _, value := range values {
		if value {
			count++
		}
	}
	return count
}

func (f FileLogs) Write(ctx context.Context, destination io.Writer, follow bool, jobID string) error {
	if jobID != "" {
		return f.writeJobArtifacts(ctx, destination, jobID)
	}
	interval := f.PollInterval
	if interval <= 0 {
		interval = time.Second
	}
	reader := controllerLogReader{directory: f.ControllerDirectory}
	for {
		if err := reader.copyNew(destination); err != nil {
			return err
		}
		if !follow || clock.Sleep(ctx, interval) != nil {
			return nil
		}
	}
}

type controllerLogReader struct {
	directory string
	current   string
	copied    map[string]int64
	skipped   map[string]int64
}

func (r *controllerLogReader) copyNew(destination io.Writer) error {
	paths, err := regularFilesByAge(r.directory)
	if err != nil {
		return err
	}
	if r.current == "" {
		if err := r.start(paths); err != nil {
			return err
		}
	}
	if slices.Contains(paths, r.current) {
		if err := r.copyCurrent(destination); err != nil {
			return err
		}
	}
	for _, path := range paths {
		size, err := logSize(path)
		if err != nil {
			return err
		}
		if size <= max(r.copied[path], r.skipped[path]) {
			continue
		}
		r.current = path
		if err := r.copyCurrent(destination); err != nil {
			return err
		}
	}
	return nil
}

func (r *controllerLogReader) start(paths []string) error {
	newest := len(paths) - 1
	r.current = paths[newest]
	r.copied = make(map[string]int64)
	r.skipped = make(map[string]int64, newest)
	for _, older := range paths[:newest] {
		size, err := logSize(older)
		if err != nil {
			return err
		}
		r.skipped[older] = size
	}
	return nil
}

func (r *controllerLogReader) copyCurrent(destination io.Writer) error {
	file, err := os.Open(r.current)
	if err != nil {
		return err
	}
	if _, err := file.Seek(r.copied[r.current], io.SeekStart); err != nil {
		_ = file.Close()
		return err
	}
	written, copyErr := io.Copy(destination, file)
	r.copied[r.current] += written
	return errors.Join(copyErr, file.Close())
}

func logSize(path string) (int64, error) {
	info, err := os.Lstat(path)
	if errors.Is(err, os.ErrNotExist) {
		return 0, nil
	}
	if err != nil {
		return 0, err
	}
	return info.Size(), nil
}

func (f FileLogs) Cleanup(ctx context.Context) error {
	if f.Cleaner == nil {
		return errors.New("artifact cleanup is unavailable")
	}
	return f.Cleaner.Cleanup(ctx)
}

func (f FileLogs) Audit(ctx context.Context) (dockerruntime.ArtifactAuditReport, error) {
	maintainer, ok := f.Cleaner.(artifactMaintainer)
	if !ok {
		return dockerruntime.ArtifactAuditReport{}, errors.New("worker artifact audit is unavailable")
	}
	return maintainer.Audit(ctx)
}

func (f FileLogs) Purge(ctx context.Context, dryRun bool) (dockerruntime.ArtifactPurgeResult, error) {
	maintainer, ok := f.Cleaner.(artifactMaintainer)
	if !ok {
		return dockerruntime.ArtifactPurgeResult{}, errors.New("worker artifact purge is unavailable")
	}
	return maintainer.Purge(ctx, dryRun)
}

func (f FileLogs) writeJobArtifacts(ctx context.Context, destination io.Writer, jobID string) error {
	if !safeJobID.MatchString(jobID) {
		return errors.New("job ID contains unsupported characters")
	}
	if f.Jobs == nil {
		return errors.New("job index is unavailable")
	}
	record, err := f.Jobs.FindByJobID(ctx, jobID)
	if errors.Is(err, jobindex.ErrNotFound) {
		return fmt.Errorf("no diagnostic artifact found for job %q", jobID)
	}
	if err != nil {
		return err
	}
	resourcePath, err := jobindex.ResourceEvidencePath(record)
	if err != nil {
		return err
	}
	paths := []struct {
		root string
		path string
	}{
		{root: f.WorkerLogDirectory, path: record.LogPath},
		{root: f.DiagnosticDirectory, path: record.DiagnosticPath},
		{root: f.DiagnosticDirectory, path: resourcePath},
	}
	written := 0
	for _, artifact := range paths {
		if artifact.path == "" {
			continue
		}
		if err := validateArtifactReadPath(artifact.root, artifact.path); err != nil {
			return err
		}
		info, statErr := os.Lstat(artifact.path)
		if errors.Is(statErr, os.ErrNotExist) {
			continue
		}
		if statErr != nil {
			return statErr
		}
		if info.Mode().IsRegular() {
			writeln(destination, artifact.path)
			written++
		}
	}
	if written == 0 {
		return fmt.Errorf("no diagnostic artifact found for job %q", jobID)
	}
	return nil
}

func validateArtifactReadPath(root, path string) error {
	if !filepath.IsAbs(root) || !filepath.IsAbs(path) {
		return errors.New("artifact root and indexed path must be absolute")
	}
	root = filepath.Clean(root)
	path = filepath.Clean(path)
	relative, err := filepath.Rel(root, path)
	if err != nil || relative == ".." || filepath.IsAbs(relative) || strings.HasPrefix(relative, ".."+string(filepath.Separator)) {
		return fmt.Errorf("indexed artifact path %q escapes configured root %q", path, root)
	}
	if err := ensureNoReparsePoints(path); err != nil {
		return fmt.Errorf("indexed artifact path %q is unsafe: %w", path, err)
	}
	info, err := os.Lstat(path)
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if err != nil {
		return err
	}
	if !info.Mode().IsRegular() {
		return fmt.Errorf("indexed artifact path %q is not a regular file", path)
	}
	return nil
}

func regularFilesByAge(directory string) ([]string, error) {
	entries, err := os.ReadDir(directory)
	if err != nil {
		return nil, err
	}
	var files []os.FileInfo
	for _, entry := range entries {
		if !entry.Type().IsRegular() {
			continue
		}
		info, err := entry.Info()
		if err != nil {
			return nil, err
		}
		files = append(files, info)
	}
	if len(files) == 0 {
		return nil, fmt.Errorf("no controller log files in %q", directory)
	}
	slices.SortFunc(files, func(left, right os.FileInfo) int {
		return cmp.Or(left.ModTime().Compare(right.ModTime()), strings.Compare(left.Name(), right.Name()))
	})
	paths := make([]string, 0, len(files))
	for _, file := range files {
		paths = append(paths, filepath.Join(directory, file.Name()))
	}
	return paths, nil
}
