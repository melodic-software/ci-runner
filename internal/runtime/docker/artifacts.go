package docker

import (
	"compress/gzip"
	"context"
	"errors"
	"fmt"
	"io"
	"math"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/melodic-software/ci-runner/internal/jobindex"
	statefs "github.com/melodic-software/ci-runner/internal/state/fs"
)

var ErrArtifactTooLarge = errors.New("worker artifact exceeds configured size limit")

const (
	truncationMarker        = "\n[ci-runner: worker output truncated at configured diagnostics.maxFileSize]\n"
	failedCleanupRetryDelay = 15 * time.Minute
	tombstoneRetention      = 24 * time.Hour
)

type ArtifactMetadata struct {
	ContainerID  string
	WorkerName   string
	PoolID       string
	ResourceTier string
	StartedAt    time.Time
}

type ArtifactPolicy struct {
	MaxFileSizeBytes           uint64
	RawDiagnosticMaxInputBytes uint64
	Retention                  time.Duration
	TotalCapBytes              uint64
	CleanupEvery               time.Duration
}

// ArtifactSink receives streams copied out of the worker. Implementations must
// not be exposed to the worker through a bind mount.
type ArtifactSink interface {
	OpenLog(context.Context, ArtifactMetadata) (io.WriteCloser, error)
	WriteDiagnostics(context.Context, ArtifactMetadata, io.Reader) error
	WriteResourceEvidence(context.Context, ArtifactMetadata, ResourceEvidence) (bool, error)
	Finalize(context.Context, ArtifactMetadata) error
	AdoptAndCleanup(context.Context, []ArtifactMetadata) error
}

// FileArtifactSink stores controller-owned worker stdout, compressed _diag
// archives, and validated terminal resource evidence. One diagnostics policy
// governs all classes and the durable job catalog is updated atomically as
// either GitHub events or artifacts arrive.
type FileArtifactSink struct {
	logDirectory        string
	diagnosticDirectory string
	jobs                jobindex.Store
	acl                 jobindex.AccessController
	policy              ArtifactPolicy
	now                 func() time.Time

	mu            sync.Mutex
	nextCleanupAt time.Time
}

func NewFileArtifactSink(logDirectory, diagnosticDirectory string, jobs jobindex.Store, acl jobindex.AccessController, policy ArtifactPolicy) (*FileArtifactSink, error) {
	if !filepath.IsAbs(logDirectory) || !filepath.IsAbs(diagnosticDirectory) || jobs == nil || acl == nil {
		return nil, errors.New("artifact directories must be absolute and the durable job index and access controller are required")
	}
	if policy.MaxFileSizeBytes == 0 || policy.RawDiagnosticMaxInputBytes == 0 || policy.Retention <= 0 || policy.TotalCapBytes < policy.MaxFileSizeBytes || policy.CleanupEvery <= 0 {
		return nil, errors.New("artifact size, retention, total-cap, and cleanup policies must be positive and consistent")
	}
	if policy.MaxFileSizeBytes > math.MaxInt || policy.RawDiagnosticMaxInputBytes >= math.MaxInt64 {
		return nil, errors.New("artifact input and output bounds exceed platform-safe integer limits")
	}
	logDirectory = filepath.Clean(logDirectory)
	diagnosticDirectory = filepath.Clean(diagnosticDirectory)
	if samePath(logDirectory, diagnosticDirectory) {
		return nil, errors.New("worker log and diagnostic directories must be distinct")
	}
	for name, directory := range map[string]string{"worker log": logDirectory, "worker diagnostic": diagnosticDirectory} {
		if err := os.MkdirAll(directory, 0o700); err != nil {
			return nil, fmt.Errorf("create %s directory: %w", name, err)
		}
		if err := hardenAndVerify(acl, directory); err != nil {
			return nil, fmt.Errorf("secure %s directory: %w", name, err)
		}
	}
	return &FileArtifactSink{
		logDirectory: logDirectory, diagnosticDirectory: diagnosticDirectory,
		jobs: jobs, acl: acl, policy: policy,
		now: func() time.Time { return time.Now().UTC() },
	}, nil
}

func (s *FileArtifactSink) OpenLog(ctx context.Context, metadata ArtifactMetadata) (io.WriteCloser, error) {
	path := filepath.Join(s.logDirectory, artifactBaseName(metadata)+".log")
	if err := ensureRegularOrMissing(path); err != nil {
		return nil, fmt.Errorf("inspect worker log destination: %w", err)
	}
	open := true
	if _, err := s.jobs.Upsert(ctx, jobindex.Patch{
		PoolID: metadata.PoolID, RunnerName: metadata.WorkerName, ContainerID: metadata.ContainerID,
		ArtifactStartedAt: metadata.StartedAt, LogPath: path, Open: &open,
	}); err != nil {
		return nil, fmt.Errorf("index worker log: %w", err)
	}
	writer, err := statefs.DurableWrite{
		Directory:        s.logDirectory,
		Target:           path,
		TemporaryPattern: ".ci-runner-log-*.tmp",
		Mode:             0o600,
		HardenBeforeWrite: func(temporaryPath string) error {
			if err := hardenAndVerify(s.acl, temporaryPath); err != nil {
				return fmt.Errorf("secure worker log: %w", err)
			}
			return nil
		},
		HardenBeforeReplace: func(temporaryPath string) error {
			if err := hardenAndVerify(s.acl, temporaryPath); err != nil {
				return fmt.Errorf("verify temporary worker log: %w", err)
			}
			return nil
		},
		BeforeReplace: func() error {
			if err := ensureRegularOrMissing(path); err != nil {
				return fmt.Errorf("recheck worker log destination: %w", err)
			}
			return nil
		},
		HardenAfterReplace: func(finalPath string) error {
			if err := hardenAndVerify(s.acl, finalPath); err != nil {
				return fmt.Errorf("verify published worker log: %w", err)
			}
			return nil
		},
		Labels: statefs.DurableWriteLabels{
			CreateTemporary: "create temporary worker log",
			SetMode:         "secure temporary worker log mode",
			Flush:           "flush temporary worker log",
			Close:           "close temporary worker log",
			Replace:         "publish worker log atomically",
			FlushDirectory:  "flush worker log directory",
		},
	}.Begin()
	if err != nil {
		return nil, err
	}
	atomic := &atomicLogFile{writer: writer}
	return &truncatingWriteCloser{destination: atomic, limit: s.policy.MaxFileSizeBytes}, nil
}

func (s *FileArtifactSink) WriteDiagnostics(ctx context.Context, metadata ArtifactMetadata, source io.Reader) error {
	finalPath := filepath.Join(s.diagnosticDirectory, artifactBaseName(metadata)+"-diag.tar.gz")
	if info, err := os.Lstat(finalPath); err == nil && info.Mode().IsRegular() && info.Size() > 0 && uint64(info.Size()) <= s.policy.MaxFileSizeBytes {
		if err := hardenAndVerify(s.acl, finalPath); err != nil {
			return fmt.Errorf("secure existing diagnostic archive: %w", err)
		}
		_, upsertErr := s.jobs.Upsert(ctx, jobindex.Patch{
			PoolID: metadata.PoolID, RunnerName: metadata.WorkerName, ContainerID: metadata.ContainerID,
			ArtifactStartedAt: metadata.StartedAt, DiagnosticPath: finalPath,
		})
		return upsertErr
	} else if err == nil && !info.Mode().IsRegular() {
		return errors.New("existing diagnostic destination is not a regular file")
	} else if err != nil && !errors.Is(err, os.ErrNotExist) {
		return fmt.Errorf("inspect existing diagnostic archive: %w", err)
	}
	writer, err := statefs.DurableWrite{
		Directory:        s.diagnosticDirectory,
		Target:           finalPath,
		TemporaryPattern: ".ci-runner-diag-*.tmp",
		Mode:             0o600,
		HardenBeforeWrite: func(temporaryPath string) error {
			if err := hardenAndVerify(s.acl, temporaryPath); err != nil {
				return fmt.Errorf("secure temporary diagnostic archive: %w", err)
			}
			return nil
		},
		HardenAfterReplace: func(committedPath string) error {
			if err := hardenAndVerify(s.acl, committedPath); err != nil {
				_ = os.Remove(committedPath)
				return fmt.Errorf("secure diagnostic archive: %w", err)
			}
			return nil
		},
		Labels: statefs.DurableWriteLabels{
			CreateTemporary: "create temporary diagnostic archive",
			SetMode:         "secure temporary diagnostic archive",
			Flush:           "flush diagnostic archive",
			Close:           "close diagnostic archive",
			Replace:         "publish diagnostic archive",
			FlushDirectory:  "flush diagnostic directory",
		},
	}.Begin()
	if err != nil {
		return err
	}
	defer writer.Discard()
	boundedOutput := &boundedWriter{destination: writer.File(), limit: s.policy.MaxFileSizeBytes}
	gzipWriter := gzip.NewWriter(boundedOutput)
	boundedInput := &io.LimitedReader{R: source, N: int64(s.policy.RawDiagnosticMaxInputBytes) + 1}
	_, copyErr := io.Copy(gzipWriter, boundedInput)
	closeGzipErr := gzipWriter.Close()
	if copyErr != nil || closeGzipErr != nil {
		return fmt.Errorf("write diagnostic archive: %w", errors.Join(copyErr, closeGzipErr))
	}
	if boundedInput.N <= 0 {
		return fmt.Errorf("raw diagnostic input: %w", ErrArtifactTooLarge)
	}
	if err := writer.Commit(); err != nil {
		return err
	}
	if _, err := s.jobs.Upsert(ctx, jobindex.Patch{
		PoolID: metadata.PoolID, RunnerName: metadata.WorkerName, ContainerID: metadata.ContainerID,
		ArtifactStartedAt: metadata.StartedAt, DiagnosticPath: finalPath,
	}); err != nil {
		return fmt.Errorf("index worker diagnostics: %w", err)
	}
	return nil
}

func (s *FileArtifactSink) WriteResourceEvidence(_ context.Context, metadata ArtifactMetadata, evidence ResourceEvidence) (bool, error) {
	content, err := marshalResourceEvidence(evidence)
	if err != nil {
		return false, fmt.Errorf("validate worker resource evidence: %w", err)
	}
	finalPath := filepath.Join(s.diagnosticDirectory, artifactBaseName(metadata)+"-resources.json")
	if info, statErr := os.Lstat(finalPath); statErr == nil {
		if !info.Mode().IsRegular() || info.Size() <= 0 || info.Size() > maximumResourceEvidenceBytes {
			return false, errors.New("existing worker resource evidence is not a bounded regular file")
		}
		if err := hardenAndVerify(s.acl, finalPath); err != nil {
			return false, fmt.Errorf("secure existing worker resource evidence: %w", err)
		}
		existing, readErr := os.Open(finalPath)
		if readErr != nil {
			return false, fmt.Errorf("open existing worker resource evidence: %w", readErr)
		}
		_, parseErr := ParseResourceEvidence(existing)
		closeErr := existing.Close()
		if err := errors.Join(parseErr, closeErr); err != nil {
			return false, fmt.Errorf("verify existing worker resource evidence: %w", err)
		}
		return false, nil
	} else if !errors.Is(statErr, os.ErrNotExist) {
		return false, fmt.Errorf("inspect existing worker resource evidence: %w", statErr)
	}

	if err := (statefs.DurableWrite{
		Directory:        s.diagnosticDirectory,
		Target:           finalPath,
		TemporaryPattern: ".ci-runner-resources-*.tmp",
		Mode:             0o600,
		HardenBeforeWrite: func(temporaryPath string) error {
			if err := hardenAndVerify(s.acl, temporaryPath); err != nil {
				return fmt.Errorf("secure temporary worker resource evidence: %w", err)
			}
			return nil
		},
		HardenAfterReplace: func(committedPath string) error {
			if err := hardenAndVerify(s.acl, committedPath); err != nil {
				return fmt.Errorf("verify worker resource evidence: %w", err)
			}
			return nil
		},
		OnCommitFailure: func(committedPath string) { _ = os.Remove(committedPath) },
		Labels: statefs.DurableWriteLabels{
			CreateTemporary: "create temporary worker resource evidence",
			SetMode:         "secure temporary worker resource evidence mode",
			Write:           "write worker resource evidence",
			Flush:           "flush worker resource evidence",
			Close:           "close worker resource evidence",
			Replace:         "publish worker resource evidence",
			FlushDirectory:  "flush worker resource evidence directory",
		},
	}).WriteBytes(content); err != nil {
		return false, err
	}
	return true, nil
}

func (s *FileArtifactSink) Finalize(ctx context.Context, metadata ArtifactMetadata) error {
	record, err := s.jobs.FindByRunner(ctx, metadata.PoolID, metadata.WorkerName)
	if err != nil {
		return fmt.Errorf("load worker artifact index before finalization: %w", err)
	}
	resourcePath, resourcePathErr := jobindex.ResourceEvidencePath(record)
	if resourcePathErr != nil {
		return fmt.Errorf("derive worker resource evidence path: %w", resourcePathErr)
	}
	if record.ContainerID != metadata.ContainerID || record.LogPath == "" || record.DiagnosticPath == "" || resourcePath == "" {
		return errors.New("worker artifacts are incomplete; container is retained for retry")
	}
	if err := errors.Join(
		verifyFinalArtifact(s.acl, s.logDirectory, record.LogPath, true),
		verifyFinalArtifact(s.acl, s.diagnosticDirectory, record.DiagnosticPath, false),
		verifyFinalArtifact(s.acl, s.diagnosticDirectory, resourcePath, false),
	); err != nil {
		return fmt.Errorf("verify worker artifacts before finalization: %w", err)
	}
	open := false
	_, err = s.jobs.Upsert(ctx, jobindex.Patch{
		PoolID: metadata.PoolID, RunnerName: metadata.WorkerName, ContainerID: metadata.ContainerID,
		ArtifactStartedAt: metadata.StartedAt, FinalizedAt: time.Now().UTC(), Open: &open,
	})
	if err != nil {
		return fmt.Errorf("finalize job artifact index: %w", err)
	}
	return nil
}

func (s *FileArtifactSink) currentTime() time.Time {
	if s.now != nil {
		return s.now().UTC()
	}
	return time.Now().UTC()
}

func (s *FileArtifactSink) recordCleanupAttempt(ctx context.Context, now time.Time, err error) {
	if err != nil && isContextTermination(ctx, err) {
		return
	}
	delay := s.policy.CleanupEvery
	if err != nil {
		delay = min(delay, failedCleanupRetryDelay)
	}
	s.mu.Lock()
	s.nextCleanupAt = now.Add(delay)
	s.mu.Unlock()
}

func isContextTermination(ctx context.Context, err error) bool {
	return ctx.Err() != nil || errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded)
}

func (s *FileArtifactSink) AdoptAndCleanup(ctx context.Context, adopted []ArtifactMetadata) error {
	adoptedIDs, catalog, err := s.indexAdopted(ctx, adopted)
	if err != nil {
		return err
	}
	now := s.currentTime()
	if err := s.reconcileStaleOpen(ctx, catalog, adoptedIDs, now); err != nil {
		return err
	}
	s.mu.Lock()
	due := s.nextCleanupAt.IsZero() || !now.Before(s.nextCleanupAt)
	s.mu.Unlock()
	if !due {
		return nil
	}
	err = s.cleanup(ctx, adopted, now)
	s.recordCleanupAttempt(ctx, now, err)
	return err
}

// CleanupNow is the explicit operator retention escape hatch. Callers must
// provide a fresh fixed-endpoint Docker inventory; all listed containers are
// durably marked open and excluded before cleanup begins.
func (s *FileArtifactSink) CleanupNow(ctx context.Context, adopted []ArtifactMetadata) error {
	adoptedIDs, catalog, err := s.indexAdopted(ctx, adopted)
	if err != nil {
		return err
	}
	now := s.currentTime()
	if err := s.reconcileStaleOpen(ctx, catalog, adoptedIDs, now); err != nil {
		return err
	}
	if err := s.cleanup(ctx, adopted, now); err != nil {
		return err
	}
	s.recordCleanupAttempt(ctx, now, nil)
	return nil
}

func (s *FileArtifactSink) indexAdopted(ctx context.Context, adopted []ArtifactMetadata) (map[string]struct{}, jobindex.Catalog, error) {
	catalog, err := s.jobs.Load(ctx)
	if err != nil && !errors.Is(err, jobindex.ErrNotFound) {
		return nil, jobindex.Catalog{}, err
	}
	indexes := make(map[string]int, len(catalog.Records))
	for index, record := range catalog.Records {
		indexes[record.PoolID+"\x00"+record.RunnerName] = index
	}
	now := s.currentTime()
	adoptedIDs := make(map[string]struct{}, len(adopted))
	for _, metadata := range adopted {
		adoptedIDs[metadata.ContainerID] = struct{}{}
		open := true
		patch := jobindex.Patch{
			PoolID: metadata.PoolID, RunnerName: metadata.WorkerName, ContainerID: metadata.ContainerID,
			ArtifactStartedAt: metadata.StartedAt, Open: &open,
		}
		key := patch.PoolID + "\x00" + patch.RunnerName
		index, found := indexes[key]
		if found {
			current := catalog.Records[index]
			if merged, err := jobindex.Merge(current, patch, now); err == nil && merged == current {
				continue
			}
		}
		record, err := s.jobs.Upsert(ctx, patch)
		if err != nil {
			return nil, jobindex.Catalog{}, fmt.Errorf("adopt worker artifact record: %w", err)
		}
		if found {
			catalog.Records[index] = record
		} else {
			indexes[key] = len(catalog.Records)
			catalog.Records = append(catalog.Records, record)
		}
	}
	return adoptedIDs, catalog, nil
}

func (s *FileArtifactSink) reconcileStaleOpen(ctx context.Context, catalog jobindex.Catalog, adopted map[string]struct{}, now time.Time) error {
	closed := false
	for _, record := range catalog.Records {
		if !record.Open || record.ContainerID == "" || record.TombstonedAt != nil {
			continue
		}
		if _, active := adopted[record.ContainerID]; active {
			continue
		}
		if _, err := s.jobs.Upsert(ctx, jobindex.Patch{
			PoolID: record.PoolID, RunnerName: record.RunnerName, ContainerID: record.ContainerID,
			FinalizedAt: now, Open: &closed,
		}); err != nil {
			return fmt.Errorf("close stale worker artifact record: %w", err)
		}
	}
	return nil
}

var readArtifactDirectory = os.ReadDir

type artifactCleanupCandidate struct {
	record       jobindex.Record
	resourcePath string
	size         uint64
}

func cleanupCandidateTier(record jobindex.Record, now time.Time, retention time.Duration) int {
	if now.Sub(record.FinalizedAt) >= retention {
		return 0
	}
	if record.Succeeded() {
		return 1
	}
	return 2
}

func compareCleanupCandidates(a, b artifactCleanupCandidate, now time.Time, retention time.Duration) int {
	if tierA, tierB := cleanupCandidateTier(a.record, now, retention), cleanupCandidateTier(b.record, now, retention); tierA != tierB {
		return tierA - tierB
	}
	if !a.record.FinalizedAt.Equal(b.record.FinalizedAt) {
		return a.record.FinalizedAt.Compare(b.record.FinalizedAt)
	}
	return a.record.UpdatedAt.Compare(b.record.UpdatedAt)
}

func (s *FileArtifactSink) cleanup(ctx context.Context, adopted []ArtifactMetadata, now time.Time) error {
	adoptedIDs := make(map[string]struct{}, len(adopted))
	for _, metadata := range adopted {
		adoptedIDs[metadata.ContainerID] = struct{}{}
	}

	catalog, err := s.jobs.Load(ctx)
	if errors.Is(err, jobindex.ErrNotFound) {
		referenced := buildReferencedFromInventory(s.logDirectory, s.diagnosticDirectory, adopted)
		return s.runArtifactSweeps(ctx, referenced, nil, now)
	}
	if err != nil {
		return err
	}

	referenced, _ := buildReferencedFromCatalog(s.logDirectory, s.diagnosticDirectory, catalog)
	mergeReferenced(referenced, buildReferencedFromInventory(s.logDirectory, s.diagnosticDirectory, adopted))

	var candidates []artifactCleanupCandidate
	var cleanupErrors []error
	for _, record := range catalog.Records {
		if record.TombstonedAt != nil {
			continue
		}
		logSize, logErr := artifactSizeWithin(s.logDirectory, record.LogPath)
		diagnosticSize, diagnosticErr := artifactSizeWithin(s.diagnosticDirectory, record.DiagnosticPath)
		resourcePath, resourcePathErr := jobindex.ResourceEvidencePath(record)
		resourceSize, resourceErr := artifactSizeWithin(s.diagnosticDirectory, resourcePath)
		if err := errors.Join(logErr, diagnosticErr, resourcePathErr, resourceErr); err != nil {
			cleanupErrors = append(cleanupErrors, fmt.Errorf("validate artifact paths for %s/%s: %w", record.PoolID, record.RunnerName, err))
			continue
		}
		size := saturatingAdd(saturatingAdd(logSize, diagnosticSize), resourceSize)
		_, isAdopted := adoptedIDs[record.ContainerID]
		if !record.Open && !isAdopted && !record.FinalizedAt.IsZero() {
			candidates = append(candidates, artifactCleanupCandidate{record: record, resourcePath: resourcePath, size: size})
		}
	}
	slices.SortFunc(candidates, func(a, b artifactCleanupCandidate) int {
		return compareCleanupCandidates(a, b, now, s.policy.Retention)
	})

	cleanupErrors = append(cleanupErrors, s.runArtifactSweeps(ctx, referenced, candidates, now))
	if _, err := s.jobs.PruneTombstones(ctx, now.Add(-min(s.policy.Retention, tombstoneRetention))); err != nil {
		cleanupErrors = append(cleanupErrors, fmt.Errorf("compact expired artifact tombstones: %w", err))
	}
	return errors.Join(cleanupErrors...)
}

func (s *FileArtifactSink) runArtifactSweeps(ctx context.Context, referenced map[string]struct{}, candidates []artifactCleanupCandidate, now time.Time) error {
	candidatePaths := candidateArtifactPaths(candidates)
	var cleanupErrors []error

	total, err := artifactDiskTotal(s.logDirectory, s.diagnosticDirectory)
	if err != nil {
		return err
	}
	removalFailures := make(map[string]struct{})
	cleanupErrors = append(cleanupErrors, s.sweepCapUnreferenced(referenced, removalFailures, &total))
	total, err = artifactDiskTotal(s.logDirectory, s.diagnosticDirectory)
	if err != nil {
		return err
	}

	protected, err := protectedCountedBytes(s.logDirectory, s.diagnosticDirectory, referenced, candidatePaths, removalFailures)
	if err != nil {
		return err
	}

	var tombstones []jobindex.Patch
	for _, candidate := range candidates {
		if err := ctx.Err(); err != nil {
			return errors.Join(append(cleanupErrors, err)...)
		}
		expired := now.Sub(candidate.record.FinalizedAt) >= s.policy.Retention
		if !expired && !capDeletionPressure(total, protected, s.policy.TotalCapBytes) {
			break
		}
		var removeErrors []error
		for _, artifact := range [][2]string{
			{s.logDirectory, candidate.record.LogPath},
			{s.diagnosticDirectory, candidate.record.DiagnosticPath},
			{s.diagnosticDirectory, candidate.resourcePath},
		} {
			removed, err := removeIfPresentWithin(artifact[0], artifact[1])
			total = saturatingSub(total, removed)
			removeErrors = append(removeErrors, err)
		}
		if removeErr := errors.Join(removeErrors...); removeErr != nil {
			cleanupErrors = append(cleanupErrors, removeErr)
			continue
		}
		tombstones = append(tombstones, jobindex.Patch{
			PoolID: candidate.record.PoolID, RunnerName: candidate.record.RunnerName,
			ContainerID: candidate.record.ContainerID, JobID: candidate.record.JobID, TombstonedAt: &now,
		})
	}
	if len(tombstones) > 0 {
		if _, err := s.jobs.UpsertMany(ctx, tombstones); err != nil {
			cleanupErrors = append(cleanupErrors, err)
		}
	}

	cleanupErrors = append(cleanupErrors, s.sweepOrphans(referenced, now))
	return errors.Join(cleanupErrors...)
}

func candidateArtifactPaths(candidates []artifactCleanupCandidate) map[string]struct{} {
	paths := make(map[string]struct{}, len(candidates)*3)
	for _, candidate := range candidates {
		for _, path := range []string{candidate.record.LogPath, candidate.record.DiagnosticPath, candidate.resourcePath} {
			if path != "" {
				paths[canonicalPath(path)] = struct{}{}
			}
		}
	}
	return paths
}

func capDeletionPressure(total, protected, cap uint64) bool {
	if total <= cap {
		return false
	}
	return saturatingSub(total, protected) > cap
}

func artifactDiskTotal(logDirectory, diagnosticDirectory string) (uint64, error) {
	var total uint64
	for _, root := range []string{logDirectory, diagnosticDirectory} {
		entries, err := readArtifactDirectory(root)
		if err != nil {
			return 0, fmt.Errorf("scan artifact directory %q: %w", root, err)
		}
		for _, entry := range entries {
			if !entry.Type().IsRegular() {
				continue
			}
			info, err := entry.Info()
			if err != nil {
				return 0, err
			}
			if info.Size() < 0 {
				return 0, fmt.Errorf("artifact %q has a negative size", filepath.Join(root, entry.Name()))
			}
			total = saturatingAdd(total, uint64(info.Size()))
		}
	}
	return total, nil
}

func protectedCountedBytes(
	logDirectory, diagnosticDirectory string,
	referenced map[string]struct{},
	candidatePaths map[string]struct{},
	removalFailures map[string]struct{},
) (uint64, error) {
	var protected uint64
	for _, root := range []string{logDirectory, diagnosticDirectory} {
		entries, err := readArtifactDirectory(root)
		if err != nil {
			return 0, fmt.Errorf("scan artifact directory %q: %w", root, err)
		}
		for _, entry := range entries {
			if !entry.Type().IsRegular() {
				continue
			}
			info, err := entry.Info()
			if err != nil {
				return 0, err
			}
			if info.Size() < 0 {
				return 0, fmt.Errorf("artifact %q has a negative size", filepath.Join(root, entry.Name()))
			}
			path := filepath.Join(root, entry.Name())
			canonical := canonicalPath(path)
			if isInFlightTemporary(entry.Name()) {
				protected = saturatingAdd(protected, uint64(info.Size()))
				continue
			}
			if _, failed := removalFailures[canonical]; failed {
				protected = saturatingAdd(protected, uint64(info.Size()))
				continue
			}
			if _, known := referenced[canonical]; !known {
				continue
			}
			if _, evictable := candidatePaths[canonical]; evictable {
				continue
			}
			protected = saturatingAdd(protected, uint64(info.Size()))
		}
	}
	return protected, nil
}

type capUnreferencedEntry struct {
	path    string
	size    uint64
	modTime time.Time
}

func (s *FileArtifactSink) sweepCapUnreferenced(referenced map[string]struct{}, removalFailures map[string]struct{}, total *uint64) error {
	if *total <= s.policy.TotalCapBytes {
		return nil
	}
	var entries []capUnreferencedEntry
	for _, root := range []string{s.logDirectory, s.diagnosticDirectory} {
		dirEntries, err := readArtifactDirectory(root)
		if err != nil {
			return fmt.Errorf("scan artifact directory %q: %w", root, err)
		}
		for _, entry := range dirEntries {
			if !entry.Type().IsRegular() {
				continue
			}
			if isInFlightTemporary(entry.Name()) {
				continue
			}
			path := filepath.Join(root, entry.Name())
			if _, known := referenced[canonicalPath(path)]; known {
				continue
			}
			info, err := entry.Info()
			if err != nil {
				return err
			}
			if info.Size() < 0 {
				return fmt.Errorf("artifact %q has a negative size", path)
			}
			entries = append(entries, capUnreferencedEntry{
				path: path, size: uint64(info.Size()), modTime: info.ModTime(),
			})
		}
	}
	slices.SortFunc(entries, func(a, b capUnreferencedEntry) int {
		if !a.modTime.Equal(b.modTime) {
			return a.modTime.Compare(b.modTime)
		}
		return strings.Compare(a.path, b.path)
	})

	var cleanupErrors []error
	for _, entry := range entries {
		if *total <= s.policy.TotalCapBytes {
			break
		}
		if err := os.Remove(entry.path); err != nil && !errors.Is(err, os.ErrNotExist) {
			cleanupErrors = append(cleanupErrors, fmt.Errorf("remove unreferenced artifact %q: %w", entry.path, err))
			removalFailures[canonicalPath(entry.path)] = struct{}{}
			continue
		}
		*total = saturatingSub(*total, entry.size)
	}
	return errors.Join(cleanupErrors...)
}

func saturatingSub(left, right uint64) uint64 {
	if left <= right {
		return 0
	}
	return left - right
}

func (s *FileArtifactSink) sweepOrphans(referenced map[string]struct{}, now time.Time) error {
	cutoff := now.Add(-s.policy.Retention)
	return errors.Join(
		cleanupOrphans(s.logDirectory, referenced, cutoff),
		cleanupOrphans(s.diagnosticDirectory, referenced, cutoff),
	)
}

type truncatingWriteCloser struct {
	destination io.WriteCloser
	limit       uint64
	written     uint64
	truncated   bool
}

func (w *truncatingWriteCloser) Write(value []byte) (int, error) {
	accepted := len(value)
	if w.truncated {
		return accepted, nil
	}
	marker := []byte(truncationMarker)
	contentLimit := w.limit
	if uint64(len(marker)) < contentLimit {
		contentLimit -= uint64(len(marker))
	} else {
		contentLimit = 0
	}
	remaining := uint64(0)
	if w.written < contentLimit {
		remaining = contentLimit - w.written
	}
	writeCount := len(value)
	if uint64(writeCount) > remaining {
		writeCount = int(remaining)
	}
	if writeCount > 0 {
		n, err := w.destination.Write(value[:writeCount])
		w.written += uint64(n)
		if err != nil || n != writeCount {
			if err == nil {
				err = io.ErrShortWrite
			}
			return n, err
		}
	}
	if writeCount < len(value) {
		marker = marker[:min(len(marker), int(w.limit-w.written))]
		if len(marker) > 0 {
			n, err := w.destination.Write(marker)
			w.written += uint64(n)
			if err != nil || n != len(marker) {
				if err == nil {
					err = io.ErrShortWrite
				}
				return writeCount, err
			}
		}
		w.truncated = true
	}
	return accepted, nil
}

func (w *truncatingWriteCloser) Close() error { return w.destination.Close() }

type atomicLogFile struct {
	writer *statefs.DurableWriter
	once   sync.Once
	err    error
}

func (w *atomicLogFile) Write(value []byte) (int, error) {
	return w.writer.File().Write(value)
}

func (w *atomicLogFile) Close() error {
	w.once.Do(func() {
		w.err = w.writer.Commit()
		if w.err != nil {
			w.writer.Discard()
		}
	})
	return w.err
}

type boundedWriter struct {
	destination io.Writer
	limit       uint64
	written     uint64
}

func (w *boundedWriter) Write(value []byte) (int, error) {
	if w.written >= w.limit {
		return 0, ErrArtifactTooLarge
	}
	remaining := w.limit - w.written
	if uint64(len(value)) > remaining {
		n, err := w.destination.Write(value[:remaining])
		w.written += uint64(n)
		if err != nil {
			return n, err
		}
		return n, ErrArtifactTooLarge
	}
	n, err := w.destination.Write(value)
	w.written += uint64(n)
	return n, err
}

func artifactSizeWithin(root, path string) (uint64, error) {
	if path == "" {
		return 0, nil
	}
	if err := validateArtifactPath(root, path); err != nil {
		return 0, err
	}
	info, err := os.Lstat(path)
	if errors.Is(err, os.ErrNotExist) {
		return 0, nil
	}
	if err != nil {
		return 0, err
	}
	if !info.Mode().IsRegular() || info.Size() < 0 {
		return 0, fmt.Errorf("artifact %q is not a regular file", path)
	}
	return uint64(info.Size()), nil
}

func saturatingAdd(left, right uint64) uint64 {
	if ^uint64(0)-left < right {
		return ^uint64(0)
	}
	return left + right
}

func removeIfPresentWithin(root, path string) (uint64, error) {
	if path == "" {
		return 0, nil
	}
	if err := validateArtifactPath(root, path); err != nil {
		return 0, err
	}
	info, err := os.Lstat(path)
	if errors.Is(err, os.ErrNotExist) {
		return 0, nil
	}
	if err != nil {
		return 0, err
	}
	if !info.Mode().IsRegular() {
		return 0, fmt.Errorf("refuse to remove non-regular artifact %q", path)
	}
	if err := os.Remove(path); err != nil && !errors.Is(err, os.ErrNotExist) {
		return 0, fmt.Errorf("remove finalized artifact %q: %w", path, err)
	}
	return uint64(info.Size()), nil
}

func cleanupOrphans(root string, referenced map[string]struct{}, cutoff time.Time) error {
	entries, err := readArtifactDirectory(root)
	if err != nil {
		return fmt.Errorf("scan artifact directory %q: %w", root, err)
	}
	var cleanupErrors []error
	for _, entry := range entries {
		path := filepath.Join(root, entry.Name())
		if _, known := referenced[canonicalPath(path)]; known {
			continue
		}
		info, err := entry.Info()
		if err != nil {
			cleanupErrors = append(cleanupErrors, err)
			continue
		}
		if !info.Mode().IsRegular() {
			cleanupErrors = append(cleanupErrors, fmt.Errorf("refuse to remove non-regular orphan %q", path))
			continue
		}
		if info.ModTime().After(cutoff) {
			continue
		}
		if err := os.Remove(path); err != nil && !errors.Is(err, os.ErrNotExist) {
			cleanupErrors = append(cleanupErrors, fmt.Errorf("remove orphan artifact %q: %w", path, err))
		}
	}
	return errors.Join(cleanupErrors...)
}

func validateArtifactPath(root, path string) error {
	if !filepath.IsAbs(root) || !filepath.IsAbs(path) {
		return errors.New("artifact root and path must be absolute")
	}
	relative, err := filepath.Rel(filepath.Clean(root), filepath.Clean(path))
	if err != nil {
		return err
	}
	if relative == "." || relative == ".." || strings.HasPrefix(relative, ".."+string(filepath.Separator)) || filepath.IsAbs(relative) {
		return fmt.Errorf("artifact path %q escapes configured root %q", path, root)
	}
	return nil
}

func ensureRegularOrMissing(path string) error {
	info, err := os.Lstat(path)
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if err != nil {
		return err
	}
	if !info.Mode().IsRegular() {
		return fmt.Errorf("path %q is not a regular file", path)
	}
	return nil
}

func verifyFinalArtifact(acl jobindex.AccessController, root, path string, allowEmpty bool) error {
	if err := validateArtifactPath(root, path); err != nil {
		return err
	}
	info, err := os.Lstat(path)
	if err != nil {
		return err
	}
	if !info.Mode().IsRegular() || (!allowEmpty && info.Size() <= 0) {
		return fmt.Errorf("artifact %q is not a valid regular evidence file", path)
	}
	return acl.Verify(path)
}

func canonicalPath(path string) string { return strings.ToLower(filepath.Clean(path)) }

var unsafeArtifactCharacter = regexp.MustCompile(`[^A-Za-z0-9._-]+`)

func artifactBaseName(metadata ArtifactMetadata) string {
	timestamp := metadata.StartedAt.UTC()
	if timestamp.IsZero() {
		timestamp = time.Unix(0, 0).UTC()
	}
	name := unsafeArtifactCharacter.ReplaceAllString(metadata.WorkerName, "-")
	name = strings.Trim(name, ".-")
	if name == "" {
		name = "worker"
	}
	id := unsafeArtifactCharacter.ReplaceAllString(metadata.ContainerID, "-")
	id = strings.Trim(id, ".-")
	if id == "" {
		id = "container"
	}
	if len(id) > 12 {
		id = id[:12]
	}
	return timestamp.Format("20060102T150405.000000000Z") + "_" + name + "_" + id
}

func hardenAndVerify(acl jobindex.AccessController, path string) error {
	if err := acl.Harden(path); err != nil {
		return err
	}
	return acl.Verify(path)
}

func samePath(left, right string) bool {
	return strings.EqualFold(filepath.Clean(left), filepath.Clean(right))
}
