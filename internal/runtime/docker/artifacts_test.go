package docker

import (
	"bytes"
	"context"
	"crypto/rand"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/melodic-software/ci-runner/internal/jobindex"
)

func TestWorkerStdoutTruncatesOnceWhileAcceptingTheEntireStream(t *testing.T) {
	t.Parallel()
	root := t.TempDir()
	store := newTestJobStore(t, filepath.Join(root, "state"))
	limit := uint64(len(truncationMarker) + 8)
	sink := newArtifactSinkForTest(t, root, store, ArtifactPolicy{
		MaxFileSizeBytes: limit, RawDiagnosticMaxInputBytes: 1 << 20,
		Retention: time.Hour, TotalCapBytes: 1 << 20, CleanupEvery: time.Minute,
	})
	metadata := testArtifactMetadata("container-truncate", "runner-truncate")
	writer, err := sink.OpenLog(context.Background(), metadata)
	if err != nil {
		t.Fatal(err)
	}
	for _, value := range [][]byte{[]byte("1234567890"), bytes.Repeat([]byte("discarded"), 100)} {
		written, err := writer.Write(value)
		if err != nil || written != len(value) {
			t.Fatalf("Write returned %d/%d, %v", written, len(value), err)
		}
	}
	if err := writer.Close(); err != nil {
		t.Fatal(err)
	}
	record, err := store.FindByRunner(context.Background(), metadata.PoolID, metadata.WorkerName)
	if err != nil {
		t.Fatal(err)
	}
	content, err := os.ReadFile(record.LogPath)
	if err != nil {
		t.Fatal(err)
	}
	if uint64(len(content)) > limit || strings.Count(string(content), truncationMarker) != 1 {
		t.Fatalf("truncated log length=%d marker-count=%d content=%q", len(content), strings.Count(string(content), truncationMarker), content)
	}
}

func TestDiagnosticsRejectRawAndCompressedOverflowWithoutPublishingPartialFiles(t *testing.T) {
	t.Parallel()
	for _, test := range []struct {
		name       string
		maxFile    uint64
		maxInput   uint64
		inputBytes int
	}{
		{name: "raw-input", maxFile: 1 << 20, maxInput: 32, inputBytes: 33},
		{name: "compressed-output", maxFile: 64, maxInput: 4096, inputBytes: 2048},
	} {
		t.Run(test.name, func(t *testing.T) {
			t.Parallel()
			root := t.TempDir()
			store := newTestJobStore(t, filepath.Join(root, "state"))
			sink := newArtifactSinkForTest(t, root, store, ArtifactPolicy{
				MaxFileSizeBytes: test.maxFile, RawDiagnosticMaxInputBytes: test.maxInput,
				Retention: time.Hour, TotalCapBytes: 1 << 20, CleanupEvery: time.Minute,
			})
			input := make([]byte, test.inputBytes)
			if _, err := rand.Read(input); err != nil {
				t.Fatal(err)
			}
			err := sink.WriteDiagnostics(context.Background(), testArtifactMetadata("container-overflow", "runner-overflow"), bytes.NewReader(input))
			if !errors.Is(err, ErrArtifactTooLarge) {
				t.Fatalf("overflow error = %v", err)
			}
			entries, readErr := os.ReadDir(filepath.Join(root, "diag"))
			if readErr != nil {
				t.Fatal(readErr)
			}
			if len(entries) != 0 {
				t.Fatalf("partial diagnostics were published: %v", entries)
			}
		})
	}
}

func TestFinalizeRequiresBothArtifactsWithoutClosingTheRecord(t *testing.T) {
	t.Parallel()
	root := t.TempDir()
	store := newTestJobStore(t, filepath.Join(root, "state"))
	sink := newArtifactSinkForTest(t, root, store, defaultArtifactPolicy())
	metadata := testArtifactMetadata("container-incomplete", "runner-incomplete")
	writer, err := sink.OpenLog(context.Background(), metadata)
	if err != nil {
		t.Fatal(err)
	}
	if err := writer.Close(); err != nil {
		t.Fatal(err)
	}
	if err := sink.Finalize(context.Background(), metadata); err == nil {
		t.Fatal("incomplete artifacts finalized")
	}
	record, err := store.FindByRunner(context.Background(), metadata.PoolID, metadata.WorkerName)
	if err != nil {
		t.Fatal(err)
	}
	if !record.Open || !record.FinalizedAt.IsZero() {
		t.Fatalf("incomplete record was made cleanup-eligible: %#v", record)
	}
}

func TestCleanupSkipsOpenAndAdoptedRecordsAndTombstonesExpiredMissingFiles(t *testing.T) {
	t.Parallel()
	root := t.TempDir()
	store := newTestJobStore(t, filepath.Join(root, "state"))
	sink := newArtifactSinkForTest(t, root, store, ArtifactPolicy{
		MaxFileSizeBytes: 1024, RawDiagnosticMaxInputBytes: 2048,
		Retention: time.Hour, TotalCapBytes: 1 << 20, CleanupEvery: time.Nanosecond,
	})
	now := time.Now().UTC()
	old := now.Add(-2 * time.Hour)
	open := true
	closed := false
	logDirectory := filepath.Join(root, "logs")
	openPath := filepath.Join(logDirectory, "open.log")
	adoptedPath := filepath.Join(logDirectory, "adopted.log")
	for _, path := range []string{openPath, adoptedPath} {
		if err := os.WriteFile(path, []byte("evidence"), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	patches := []jobindex.Patch{
		{PoolID: "org", RunnerName: "open", ContainerID: "container-open", LogPath: openPath, FinalizedAt: old, Open: &open},
		{PoolID: "org", RunnerName: "adopted", ContainerID: "container-adopted", LogPath: adoptedPath, FinalizedAt: old, Open: &closed},
		{PoolID: "org", RunnerName: "missing", ContainerID: "container-missing", LogPath: filepath.Join(logDirectory, "already-gone.log"), FinalizedAt: old, Open: &closed},
	}
	for _, patch := range patches {
		if _, err := store.Upsert(context.Background(), patch); err != nil {
			t.Fatal(err)
		}
	}
	if err := sink.AdoptAndCleanup(context.Background(), []ArtifactMetadata{
		testArtifactMetadata("container-open", "open"),
		testArtifactMetadata("container-adopted", "adopted"),
	}); err != nil {
		t.Fatal(err)
	}
	for _, path := range []string{openPath, adoptedPath} {
		if _, err := os.Stat(path); err != nil {
			t.Fatalf("protected artifact %q was removed: %v", path, err)
		}
	}
	if _, err := store.FindByRunner(context.Background(), "org", "missing"); !errors.Is(err, jobindex.ErrNotFound) {
		t.Fatalf("expired missing artifact was not tombstoned: %v", err)
	}
}

func TestTotalCapDeletesOldestFinalizedArtifactsFirst(t *testing.T) {
	t.Parallel()
	root := t.TempDir()
	store := newTestJobStore(t, filepath.Join(root, "state"))
	sink := newArtifactSinkForTest(t, root, store, ArtifactPolicy{
		MaxFileSizeBytes: 10, RawDiagnosticMaxInputBytes: 20,
		Retention: 24 * time.Hour, TotalCapBytes: 15, CleanupEvery: time.Nanosecond,
	})
	closed := false
	now := time.Now().UTC()
	paths := map[string]string{}
	for index, name := range []string{"oldest", "newest"} {
		path := filepath.Join(root, "logs", name+".log")
		if err := os.WriteFile(path, bytes.Repeat([]byte{byte('a' + index)}, 10), 0o600); err != nil {
			t.Fatal(err)
		}
		paths[name] = path
		if _, err := store.Upsert(context.Background(), jobindex.Patch{
			PoolID: "org", RunnerName: name, ContainerID: "container-" + name, LogPath: path,
			FinalizedAt: now.Add(time.Duration(index-2) * time.Minute), Open: &closed,
		}); err != nil {
			t.Fatal(err)
		}
	}
	if err := sink.AdoptAndCleanup(context.Background(), nil); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(paths["oldest"]); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("oldest artifact still exists: %v", err)
	}
	if _, err := os.Stat(paths["newest"]); err != nil {
		t.Fatalf("newest artifact was removed: %v", err)
	}
}

func TestCleanupRefusesIndexedPathsOutsideConfiguredRoots(t *testing.T) {
	t.Parallel()
	root := t.TempDir()
	outsideRoot := t.TempDir()
	outside := filepath.Join(outsideRoot, "must-not-delete.log")
	if err := os.WriteFile(outside, []byte("evidence"), 0o600); err != nil {
		t.Fatal(err)
	}
	store := newTestJobStore(t, filepath.Join(root, "state"))
	closed := false
	if _, err := store.Upsert(context.Background(), jobindex.Patch{
		PoolID: "org", RunnerName: "escaped", ContainerID: "container-escaped",
		LogPath: outside, FinalizedAt: time.Now().Add(-2 * time.Hour), Open: &closed,
	}); err != nil {
		t.Fatal(err)
	}
	sink := newArtifactSinkForTest(t, root, store, defaultArtifactPolicy())
	if err := sink.CleanupNow(context.Background(), nil); err == nil || !strings.Contains(err.Error(), "escapes configured root") {
		t.Fatalf("unsafe cleanup error = %v", err)
	}
	if _, err := os.Stat(outside); err != nil {
		t.Fatalf("outside evidence was touched: %v", err)
	}
}

func TestFailedCleanupRetriesAtCleanupEveryNotEveryTick(t *testing.T) {
	t.Parallel()
	root := t.TempDir()
	store := &countingJobStore{Store: newTestJobStore(t, filepath.Join(root, "state"))}
	closed := false
	if _, err := store.Upsert(context.Background(), jobindex.Patch{
		PoolID: "org", RunnerName: "escaped", ContainerID: "container-escaped",
		LogPath: filepath.Join(t.TempDir(), "outside.log"), FinalizedAt: time.Now().Add(-2 * time.Hour), Open: &closed,
	}); err != nil {
		t.Fatal(err)
	}
	sink := newArtifactSinkForTest(t, root, store, defaultArtifactPolicy())
	store.loads = 0
	if err := sink.AdoptAndCleanup(context.Background(), nil); err == nil || !strings.Contains(err.Error(), "escapes configured root") {
		t.Fatalf("first sweep error = %v, want the path-escape error", err)
	}
	if store.loads != 2 {
		t.Fatalf("first tick loads = %d, want adoption and cleanup (2)", store.loads)
	}
	store.loads = 0
	if err := sink.AdoptAndCleanup(context.Background(), nil); err != nil {
		t.Fatalf("second tick within cleanupEvery = %v, want no sweep", err)
	}
	if store.loads != 1 {
		t.Fatalf("second tick loads = %d, want adoption only (1)", store.loads)
	}
}

func TestCleanupReconcilesStaleOpenRecordsAndRemovesOldOrphans(t *testing.T) {
	t.Parallel()
	root := t.TempDir()
	store := newTestJobStore(t, filepath.Join(root, "state"))
	sink := newArtifactSinkForTest(t, root, store, defaultArtifactPolicy())
	open := true
	indexed := filepath.Join(root, "logs", "indexed.log")
	orphan := filepath.Join(root, "logs", ".abandoned.tmp")
	for _, path := range []string{indexed, orphan} {
		if err := os.WriteFile(path, []byte("evidence"), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	old := time.Now().Add(-2 * time.Hour)
	if err := os.Chtimes(orphan, old, old); err != nil {
		t.Fatal(err)
	}
	if _, err := store.Upsert(context.Background(), jobindex.Patch{
		PoolID: "org", RunnerName: "stale", ContainerID: "container-stale", LogPath: indexed, Open: &open,
	}); err != nil {
		t.Fatal(err)
	}
	if err := sink.CleanupNow(context.Background(), nil); err != nil {
		t.Fatal(err)
	}
	record, err := store.FindByRunner(context.Background(), "org", "stale")
	if err != nil {
		t.Fatal(err)
	}
	if record.Open || record.FinalizedAt.IsZero() {
		t.Fatalf("stale open record was not reconciled: %#v", record)
	}
	if _, err := os.Stat(indexed); err != nil {
		t.Fatalf("newly reconciled evidence was removed: %v", err)
	}
	if _, err := os.Stat(orphan); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("old orphan remains: %v", err)
	}
}

func TestDiagnosticsAtomicallyReplaceZeroAndOversizedRetryFiles(t *testing.T) {
	t.Parallel()
	root := t.TempDir()
	store := newTestJobStore(t, filepath.Join(root, "state"))
	policy := ArtifactPolicy{
		MaxFileSizeBytes: 128, RawDiagnosticMaxInputBytes: 1024,
		Retention: time.Hour, TotalCapBytes: 1024, CleanupEvery: time.Minute,
	}
	sink := newArtifactSinkForTest(t, root, store, policy)
	for index, initialSize := range []int{0, 129} {
		metadata := testArtifactMetadata("container-replace-"+string(rune('a'+index)), "runner-replace-"+string(rune('a'+index)))
		path := filepath.Join(root, "diag", artifactBaseName(metadata)+"-diag.tar.gz")
		if err := os.WriteFile(path, bytes.Repeat([]byte("x"), initialSize), 0o600); err != nil {
			t.Fatal(err)
		}
		if err := sink.WriteDiagnostics(context.Background(), metadata, strings.NewReader("fresh diagnostics")); err != nil {
			t.Fatal(err)
		}
		info, err := os.Stat(path)
		if err != nil || info.Size() <= 0 || info.Size() > int64(policy.MaxFileSizeBytes) {
			t.Fatalf("replacement size=%v error=%v", info, err)
		}
	}
}

func TestArtifactSinkHardensAndVerifiesEveryPublishedPath(t *testing.T) {
	t.Parallel()
	root := t.TempDir()
	store := newTestJobStore(t, filepath.Join(root, "state"))
	acl := &recordingArtifactACL{}
	sink, err := NewFileArtifactSink(filepath.Join(root, "logs"), filepath.Join(root, "diag"), store, acl, defaultArtifactPolicy())
	if err != nil {
		t.Fatal(err)
	}
	metadata := testArtifactMetadata("container-acl", "runner-acl")
	writer, err := sink.OpenLog(context.Background(), metadata)
	if err != nil {
		t.Fatal(err)
	}
	if err := writer.Close(); err != nil {
		t.Fatal(err)
	}
	if err := sink.WriteDiagnostics(context.Background(), metadata, strings.NewReader("diagnostics")); err != nil {
		t.Fatal(err)
	}
	evidence, err := ParseResourceEvidence(strings.NewReader(completeResourceEvidence))
	if err != nil {
		t.Fatal(err)
	}
	if newlyPersisted, err := sink.WriteResourceEvidence(context.Background(), metadata, evidence); err != nil || !newlyPersisted {
		t.Fatalf("resource evidence newlyPersisted=%t error=%v", newlyPersisted, err)
	}
	record, err := store.FindByRunner(context.Background(), metadata.PoolID, metadata.WorkerName)
	if err != nil {
		t.Fatal(err)
	}
	resourcePath, err := jobindex.ResourceEvidencePath(record)
	if err != nil {
		t.Fatal(err)
	}
	for _, path := range []string{filepath.Join(root, "logs"), filepath.Join(root, "diag"), record.LogPath, record.DiagnosticPath, resourcePath} {
		if !acl.wasHardened(path) || !acl.wasVerified(path) {
			t.Fatalf("path %q ACL calls: hardened=%t verified=%t", path, acl.wasHardened(path), acl.wasVerified(path))
		}
	}
}

func TestResourceEvidenceIsDurableAndRequiredBeforeFinalization(t *testing.T) {
	t.Parallel()
	root := t.TempDir()
	store := newTestJobStore(t, filepath.Join(root, "state"))
	sink := newArtifactSinkForTest(t, root, store, defaultArtifactPolicy())
	metadata := testArtifactMetadata("container-resources", "runner-resources")
	writer, err := sink.OpenLog(context.Background(), metadata)
	if err != nil {
		t.Fatal(err)
	}
	if err := writer.Close(); err != nil {
		t.Fatal(err)
	}
	if err := sink.WriteDiagnostics(context.Background(), metadata, strings.NewReader("diagnostics")); err != nil {
		t.Fatal(err)
	}
	if err := sink.Finalize(context.Background(), metadata); err == nil {
		t.Fatal("worker finalized without terminal resource evidence")
	}
	evidence, err := ParseResourceEvidence(strings.NewReader(completeResourceEvidence))
	if err != nil {
		t.Fatal(err)
	}
	newlyPersisted, err := sink.WriteResourceEvidence(context.Background(), metadata, evidence)
	if err != nil || !newlyPersisted {
		t.Fatalf("resource evidence newlyPersisted=%t error=%v", newlyPersisted, err)
	}
	if newlyPersisted, err = sink.WriteResourceEvidence(context.Background(), metadata, evidence); err != nil || newlyPersisted {
		t.Fatalf("resource evidence retry newlyPersisted=%t error=%v", newlyPersisted, err)
	}
	if err := sink.Finalize(context.Background(), metadata); err != nil {
		t.Fatal(err)
	}
	record, err := store.FindByRunner(context.Background(), metadata.PoolID, metadata.WorkerName)
	if err != nil {
		t.Fatal(err)
	}
	resourcePath, err := jobindex.ResourceEvidencePath(record)
	if err != nil {
		t.Fatal(err)
	}
	content, err := os.ReadFile(resourcePath)
	if err != nil {
		t.Fatal(err)
	}
	parsed, err := ParseResourceEvidence(bytes.NewReader(content))
	if err != nil || parsed.Memory.PeakBytes != evidence.Memory.PeakBytes || record.Open || record.FinalizedAt.IsZero() {
		t.Fatalf("record=%#v evidence=%#v error=%v", record, parsed, err)
	}
}

func TestCleanupDerivesAndRemovesResourceSidecarWithoutIndexField(t *testing.T) {
	t.Parallel()
	root := t.TempDir()
	store := newTestJobStore(t, filepath.Join(root, "state"))
	policy := defaultArtifactPolicy()
	policy.Retention = time.Nanosecond
	sink := newArtifactSinkForTest(t, root, store, policy)
	metadata := testArtifactMetadata("container-clean-resources", "runner-clean-resources")
	writer, err := sink.OpenLog(context.Background(), metadata)
	if err != nil {
		t.Fatal(err)
	}
	if err := writer.Close(); err != nil {
		t.Fatal(err)
	}
	if err := sink.WriteDiagnostics(context.Background(), metadata, strings.NewReader("diagnostics")); err != nil {
		t.Fatal(err)
	}
	evidence, err := ParseResourceEvidence(strings.NewReader(completeResourceEvidence))
	if err != nil {
		t.Fatal(err)
	}
	if newlyPersisted, err := sink.WriteResourceEvidence(context.Background(), metadata, evidence); err != nil || !newlyPersisted {
		t.Fatalf("resource evidence newlyPersisted=%t error=%v", newlyPersisted, err)
	}
	if err := sink.Finalize(context.Background(), metadata); err != nil {
		t.Fatal(err)
	}
	record, err := store.FindByRunner(context.Background(), metadata.PoolID, metadata.WorkerName)
	if err != nil {
		t.Fatal(err)
	}
	resourcePath, err := jobindex.ResourceEvidencePath(record)
	if err != nil {
		t.Fatal(err)
	}
	if err := sink.CleanupNow(context.Background(), nil); err != nil {
		t.Fatal(err)
	}
	for _, path := range []string{record.LogPath, record.DiagnosticPath, resourcePath} {
		if _, err := os.Stat(path); !errors.Is(err, os.ErrNotExist) {
			t.Fatalf("cleaned artifact %q stat error = %v", path, err)
		}
	}
}

// An absent catalog is the state that strands the most orphans, so it is the
// worst state in which to skip the only lane that can reclaim them.
func TestCleanupSweepsOrphansWhenTheCatalogIsAbsent(t *testing.T) {
	t.Parallel()
	root := t.TempDir()
	store := newTestJobStore(t, filepath.Join(root, "state"))
	sink := newArtifactSinkForTest(t, root, store, defaultArtifactPolicy())
	orphan := filepath.Join(root, "logs", "stranded.log")
	if err := os.WriteFile(orphan, []byte("stranded"), 0o600); err != nil {
		t.Fatal(err)
	}
	old := time.Now().Add(-24 * time.Hour)
	if err := os.Chtimes(orphan, old, old); err != nil {
		t.Fatal(err)
	}

	if err := sink.CleanupNow(context.Background(), nil); err != nil {
		t.Fatal(err)
	}

	if _, err := os.Stat(orphan); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("an orphan must be swept with no catalog present, stat error = %v", err)
	}
}

// The mtime floor is the only thing protecting a live worker's in-flight bytes
// in the orphan lane, and it must still apply when no catalog is present.
func TestCleanupWithoutACatalogStillHonorsTheRetentionFloor(t *testing.T) {
	t.Parallel()
	root := t.TempDir()
	store := newTestJobStore(t, filepath.Join(root, "state"))
	sink := newArtifactSinkForTest(t, root, store, defaultArtifactPolicy())
	recent := filepath.Join(root, "logs", ".ci-runner-log-live.tmp")
	if err := os.WriteFile(recent, []byte("in flight"), 0o600); err != nil {
		t.Fatal(err)
	}

	if err := sink.CleanupNow(context.Background(), nil); err != nil {
		t.Fatal(err)
	}

	if _, err := os.Stat(recent); err != nil {
		t.Fatalf("a file inside the retention window must survive, stat error = %v", err)
	}
}

// A load that failed for any reason other than absence proves nothing about
// what is referenced, so no deletion is safe.
func TestCleanupDeletesNothingWhenTheCatalogCannotBeRead(t *testing.T) {
	t.Parallel()
	root := t.TempDir()
	sink := newArtifactSinkForTest(t, root, failingJobStore{}, defaultArtifactPolicy())
	orphan := filepath.Join(root, "logs", "unknown.log")
	if err := os.WriteFile(orphan, []byte("unknown"), 0o600); err != nil {
		t.Fatal(err)
	}
	old := time.Now().Add(-24 * time.Hour)
	if err := os.Chtimes(orphan, old, old); err != nil {
		t.Fatal(err)
	}

	if err := sink.CleanupNow(context.Background(), nil); err == nil {
		t.Fatal("an unreadable catalog must surface as an error")
	}
	if _, err := os.Stat(orphan); err != nil {
		t.Fatalf("nothing may be deleted on an unreadable catalog, stat error = %v", err)
	}
}

func TestCapSweepProtectsOpenRecordsAndInFlightTemporaries(t *testing.T) {
	t.Parallel()
	root := t.TempDir()
	store := newTestJobStore(t, filepath.Join(root, "state"))
	sink := newArtifactSinkForTest(t, root, store, ArtifactPolicy{
		MaxFileSizeBytes: 64, RawDiagnosticMaxInputBytes: 128,
		Retention: 24 * time.Hour, TotalCapBytes: 64, CleanupEvery: time.Nanosecond,
	})
	now := time.Now().UTC()
	open := true
	closed := false
	openPath := filepath.Join(root, "logs", "open.log")
	inFlightPath := filepath.Join(root, "logs", ".ci-runner-log-live.tmp")
	orphanPath := filepath.Join(root, "logs", "orphan.log")
	for _, spec := range []struct {
		path  string
		bytes []byte
	}{
		{path: openPath, bytes: bytes.Repeat([]byte("o"), 20)},
		{path: inFlightPath, bytes: bytes.Repeat([]byte("t"), 20)},
		{path: orphanPath, bytes: bytes.Repeat([]byte("x"), 20)},
	} {
		if err := os.WriteFile(spec.path, spec.bytes, 0o600); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := store.Upsert(context.Background(), jobindex.Patch{
		PoolID: "org", RunnerName: "open", ContainerID: "container-open",
		LogPath: openPath, FinalizedAt: now.Add(-time.Hour), Open: &open,
	}); err != nil {
		t.Fatal(err)
	}
	if _, err := store.Upsert(context.Background(), jobindex.Patch{
		PoolID: "org", RunnerName: "finalized", ContainerID: "container-finalized",
		LogPath: filepath.Join(root, "logs", "keep.log"), FinalizedAt: now.Add(-time.Hour), Open: &closed,
	}); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(root, "logs", "keep.log"), bytes.Repeat([]byte("k"), 5), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := sink.AdoptAndCleanup(context.Background(), []ArtifactMetadata{
		testArtifactMetadata("container-open", "open"),
	}); err != nil {
		t.Fatal(err)
	}
	for _, path := range []string{openPath, inFlightPath, filepath.Join(root, "logs", "keep.log")} {
		if _, err := os.Stat(path); err != nil {
			t.Fatalf("protected artifact %q was removed: %v", path, err)
		}
	}
	if _, err := os.Stat(orphanPath); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("unreferenced orphan must be reclaimed before catalog candidates, stat error = %v", err)
	}
}

func TestProtectedCountedBytesDoNotForceHealthyArtifactDeletion(t *testing.T) {
	t.Parallel()
	root := t.TempDir()
	store := newTestJobStore(t, filepath.Join(root, "state"))
	sink := newArtifactSinkForTest(t, root, store, ArtifactPolicy{
		MaxFileSizeBytes: 32, RawDiagnosticMaxInputBytes: 128,
		Retention: 24 * time.Hour, TotalCapBytes: 32, CleanupEvery: time.Nanosecond,
	})
	now := time.Now().UTC()
	closed := false
	healthyPath := filepath.Join(root, "logs", "healthy.log")
	inFlightPath := filepath.Join(root, "logs", ".ci-runner-log-live.tmp")
	if err := os.WriteFile(healthyPath, bytes.Repeat([]byte("h"), 10), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(inFlightPath, bytes.Repeat([]byte("t"), 25), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := store.Upsert(context.Background(), jobindex.Patch{
		PoolID: "org", RunnerName: "healthy", ContainerID: "container-healthy",
		LogPath: healthyPath, FinalizedAt: now.Add(-time.Minute), Open: &closed,
	}); err != nil {
		t.Fatal(err)
	}
	if err := sink.AdoptAndCleanup(context.Background(), nil); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(healthyPath); err != nil {
		t.Fatalf("healthy in-window artifact was removed to pay for protected temp bytes: %v", err)
	}
	if _, err := os.Stat(inFlightPath); err != nil {
		t.Fatalf("in-flight temporary was removed: %v", err)
	}
}

func TestCapSweepProtectsDegradedMetadataPathsForAdoptedContainer(t *testing.T) {
	t.Parallel()
	root := t.TempDir()
	store := newTestJobStore(t, filepath.Join(root, "state"))
	sink := newArtifactSinkForTest(t, root, store, ArtifactPolicy{
		MaxFileSizeBytes: 32, RawDiagnosticMaxInputBytes: 128,
		Retention: 24 * time.Hour, TotalCapBytes: 32, CleanupEvery: time.Nanosecond,
	})
	containerID := "abcdef0123456789"
	adopted := testArtifactMetadata(containerID, "runner-live")
	degradedDiag := filepath.Join(root, "diag", artifactBaseName(degradedArtifactMetadata(containerID))+"-diag.tar.gz")
	if err := os.WriteFile(degradedDiag, bytes.Repeat([]byte("d"), 20), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := sink.AdoptAndCleanup(context.Background(), []ArtifactMetadata{adopted}); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(degradedDiag); err != nil {
		t.Fatalf("degraded-metadata diagnostic for adopted container was cap-evicted: %v", err)
	}
}

func TestCapSweepEvictsUnreferencedOrphansOldestFirst(t *testing.T) {
	t.Parallel()
	root := t.TempDir()
	store := newTestJobStore(t, filepath.Join(root, "state"))
	sink := newArtifactSinkForTest(t, root, store, ArtifactPolicy{
		MaxFileSizeBytes: 32, RawDiagnosticMaxInputBytes: 128,
		Retention: 24 * time.Hour, TotalCapBytes: 32, CleanupEvery: time.Nanosecond,
	})
	now := time.Now().UTC()
	paths := map[string]string{}
	for index, name := range []string{"oldest-orphan", "newest-orphan"} {
		path := filepath.Join(root, "logs", name+".log")
		if err := os.WriteFile(path, bytes.Repeat([]byte{byte('a' + index)}, 20), 0o600); err != nil {
			t.Fatal(err)
		}
		modTime := now.Add(time.Duration(index-1) * time.Hour)
		if err := os.Chtimes(path, modTime, modTime); err != nil {
			t.Fatal(err)
		}
		paths[name] = path
	}
	if err := sink.AdoptAndCleanup(context.Background(), nil); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(paths["oldest-orphan"]); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("oldest unreferenced orphan still exists: %v", err)
	}
	if _, err := os.Stat(paths["newest-orphan"]); err != nil {
		t.Fatalf("newest unreferenced orphan was removed while still under cap: %v", err)
	}
}

func TestCleanupPerPathReferenceSurvivesSiblingPathStatError(t *testing.T) {
	t.Parallel()
	root := t.TempDir()
	store := newTestJobStore(t, filepath.Join(root, "state"))
	sink := newArtifactSinkForTest(t, root, store, ArtifactPolicy{
		MaxFileSizeBytes: 32, RawDiagnosticMaxInputBytes: 128,
		Retention: 24 * time.Hour, TotalCapBytes: 32, CleanupEvery: time.Nanosecond,
	})
	now := time.Now().UTC()
	closed := false
	logPath := filepath.Join(root, "logs", "valid.log")
	badDiagnosticPath := filepath.Join(root, "diag", "not-a-diag.txt")
	if err := os.WriteFile(logPath, bytes.Repeat([]byte("l"), 20), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(badDiagnosticPath, []byte("bad"), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := store.Upsert(context.Background(), jobindex.Patch{
		PoolID: "org", RunnerName: "partial", ContainerID: "container-partial",
		LogPath: logPath, DiagnosticPath: badDiagnosticPath,
		FinalizedAt: now.Add(-time.Minute), Open: &closed,
	}); err != nil {
		t.Fatal(err)
	}
	if err := sink.AdoptAndCleanup(context.Background(), nil); err == nil || !strings.Contains(err.Error(), "resource sidecar") {
		t.Fatalf("partial path validation must surface without deleting protected files: %v", err)
	}
	if _, err := os.Stat(logPath); err != nil {
		t.Fatalf("valid referenced log was removed after sibling path validation failed: %v", err)
	}
}

func TestAdoptAndCleanupLoadsTheCatalogOnceIndependentOfContainerCount(t *testing.T) {
	t.Parallel()
	for _, count := range []int{1, 8} {
		root := t.TempDir()
		store := &countingJobStore{Store: newTestJobStore(t, filepath.Join(root, "state"))}
		sink := newArtifactSinkForTest(t, root, store, defaultArtifactPolicy())
		adopted := make([]ArtifactMetadata, 0, count)
		for index := range count {
			adopted = append(adopted, testArtifactMetadata(fmt.Sprintf("container-%d", index), fmt.Sprintf("runner-%d", index)))
		}
		if err := sink.AdoptAndCleanup(context.Background(), adopted); err != nil {
			t.Fatal(err)
		}
		store.loads, store.upserts = 0, 0
		if err := sink.AdoptAndCleanup(context.Background(), adopted); err != nil {
			t.Fatal(err)
		}
		if store.loads != 1 || store.upserts != 0 {
			t.Fatalf("%d containers, unchanged: loads=%d upserts=%d, want 1 and 0", count, store.loads, store.upserts)
		}
		store.loads, store.upserts = 0, 0
		adopted = append(adopted, testArtifactMetadata("container-new", "runner-new"))
		if err := sink.AdoptAndCleanup(context.Background(), adopted); err != nil {
			t.Fatal(err)
		}
		if store.loads != 1 || store.upserts != 1 {
			t.Fatalf("%d containers, one new: loads=%d upserts=%d, want 1 and 1", count, store.loads, store.upserts)
		}
		if record, err := store.FindByRunner(context.Background(), "org", "runner-new"); err != nil || !record.Open {
			t.Fatalf("new adopted record = %#v, %v; want open", record, err)
		}
	}
}

func TestFailedAdoptionWriteIsTriedOnceAndDefersCleanup(t *testing.T) {
	t.Parallel()
	root := t.TempDir()
	base := newTestJobStore(t, filepath.Join(root, "state"))
	expiredPath := filepath.Join(root, "logs", "expired.log")
	writeErr := errors.New("jobs.json is open in another process")
	store := &writeFailingJobStore{Store: base, err: writeErr}
	sink := newArtifactSinkForTest(t, root, store, defaultArtifactPolicy())
	if err := os.WriteFile(expiredPath, []byte("expired"), 0o600); err != nil {
		t.Fatal(err)
	}
	open, closed := true, false
	for _, patch := range []jobindex.Patch{
		{PoolID: "org", RunnerName: "expired", ContainerID: "container-expired", LogPath: expiredPath, FinalizedAt: time.Now().Add(-48 * time.Hour), Open: &closed},
		{PoolID: "org", RunnerName: "gone", ContainerID: "container-gone", Open: &open},
	} {
		if _, err := base.Upsert(context.Background(), patch); err != nil {
			t.Fatal(err)
		}
	}
	adopted := []ArtifactMetadata{testArtifactMetadata("container-1", "runner-1"), testArtifactMetadata("container-2", "runner-2")}

	if err := sink.AdoptAndCleanup(context.Background(), adopted); !errors.Is(err, writeErr) {
		t.Fatalf("adoption error = %v, want the write failure", err)
	}
	if store.writes != 1 {
		t.Fatalf("write attempts = %d, want 1 because every blocked write waits out its own retries", store.writes)
	}
	if _, err := os.Stat(expiredPath); err != nil {
		t.Fatalf("cleanup ran although the inventory was not recorded: %v", err)
	}

	store.setErr(nil)
	if err := sink.AdoptAndCleanup(context.Background(), adopted); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(expiredPath); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("deferred cleanup did not run after the write recovered: %v", err)
	}
	if record, err := base.FindByRunner(context.Background(), "org", "gone"); err != nil || record.Open {
		t.Fatalf("record of a missing container = %#v, %v; want closed", record, err)
	}
}

func TestOneConflictingRecordDoesNotBlockAdoptingOthers(t *testing.T) {
	t.Parallel()
	root := t.TempDir()
	store := newTestJobStore(t, filepath.Join(root, "state"))
	sink := newArtifactSinkForTest(t, root, store, defaultArtifactPolicy())
	open := true
	if _, err := store.Upsert(context.Background(), jobindex.Patch{
		PoolID: "org", RunnerName: "conflict", ContainerID: "container-original", Open: &open,
	}); err != nil {
		t.Fatal(err)
	}

	err := sink.AdoptAndCleanup(context.Background(), []ArtifactMetadata{
		testArtifactMetadata("container-other", "conflict"),
		testArtifactMetadata("container-healthy", "healthy"),
	})
	if !errors.Is(err, jobindex.ErrConflict) {
		t.Fatalf("adoption error = %v, want the conflict reported", err)
	}
	if record, err := store.FindByRunner(context.Background(), "org", "healthy"); err != nil || !record.Open || record.ContainerID != "container-healthy" {
		t.Fatalf("healthy worker record = %#v, %v; want it adopted", record, err)
	}
}

func TestRetentionSweepDirectoryScansDoNotScaleWithRecordCount(t *testing.T) {
	scans := 0
	t.Cleanup(func() { readArtifactDirectory = os.ReadDir })
	readArtifactDirectory = func(name string) ([]os.DirEntry, error) {
		scans++
		return os.ReadDir(name)
	}
	counts := map[int][2]int{}
	for _, records := range []int{20, 80} {
		root := t.TempDir()
		store := &countingJobStore{Store: newTestJobStore(t, filepath.Join(root, "state"))}
		policy := defaultArtifactPolicy()
		sink := newArtifactSinkForTest(t, root, store, policy)
		seedArtifactSweep(t, artifactSweepSeed{
			root: root, records: records, expired: records / 2, retention: policy.Retention,
		})
		scans = 0
		if err := sink.AdoptAndCleanup(context.Background(), nil); err != nil {
			t.Fatal(err)
		}
		counts[records] = [2]int{scans, store.upserts}
		remaining, err := os.ReadDir(filepath.Join(root, "logs"))
		if err != nil {
			t.Fatal(err)
		}
		if len(remaining) != records-records/2 {
			t.Fatalf("%d records: %d logs remain, want %d", records, len(remaining), records-records/2)
		}
	}
	if counts[20] != counts[80] {
		t.Fatalf("[directory scans, catalog upserts] grew with record count: %v", counts)
	}
}

func TestRetentionSweepStopsWhenTheContextIsCancelled(t *testing.T) {
	t.Parallel()
	root := t.TempDir()
	store := newTestJobStore(t, filepath.Join(root, "state"))
	policy := defaultArtifactPolicy()
	sink := newArtifactSinkForTest(t, root, store, policy)
	seedArtifactSweep(t, artifactSweepSeed{
		root: root, records: 3, expired: 3, retention: policy.Retention,
	})
	catalog, err := store.Load(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	candidates := make([]artifactCleanupCandidate, 0, len(catalog.Records))
	for _, record := range catalog.Records {
		candidates = append(candidates, artifactCleanupCandidate{record: record})
	}
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if err := sink.runArtifactSweeps(ctx, map[string]struct{}{}, candidates, time.Now().UTC()); !errors.Is(err, context.Canceled) {
		t.Fatalf("cancelled sweep error = %v, want context.Canceled", err)
	}
	for _, record := range catalog.Records {
		if _, err := os.Stat(record.LogPath); err != nil {
			t.Fatalf("cancelled sweep removed %q: %v", record.LogPath, err)
		}
	}
}

type countingJobStore struct {
	jobindex.Store
	loads, upserts int
}

func (s *countingJobStore) Load(ctx context.Context) (jobindex.Catalog, error) {
	s.loads++
	return s.Store.Load(ctx)
}

func (s *countingJobStore) Upsert(ctx context.Context, patch jobindex.Patch) (jobindex.Record, error) {
	s.upserts++
	return s.Store.Upsert(ctx, patch)
}

func (s *countingJobStore) UpsertMany(ctx context.Context, patches []jobindex.Patch) ([]jobindex.Record, error) {
	s.upserts++
	return s.Store.UpsertMany(ctx, patches)
}

type writeFailingJobStore struct {
	jobindex.Store
	mu     sync.Mutex
	err    error
	writes int
}

func (s *writeFailingJobStore) setErr(err error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.err = err
}

func (s *writeFailingJobStore) attempt() error {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.writes++
	return s.err
}

func (s *writeFailingJobStore) Upsert(ctx context.Context, patch jobindex.Patch) (jobindex.Record, error) {
	if err := s.attempt(); err != nil {
		return jobindex.Record{}, err
	}
	return s.Store.Upsert(ctx, patch)
}

func (s *writeFailingJobStore) UpsertMany(ctx context.Context, patches []jobindex.Patch) ([]jobindex.Record, error) {
	if err := s.attempt(); err != nil {
		return nil, err
	}
	return s.Store.UpsertMany(ctx, patches)
}

type failingJobStore struct{ jobindex.Store }

func (failingJobStore) Load(context.Context) (jobindex.Catalog, error) {
	return jobindex.Catalog{}, errors.New("jobs.json exceeds the load safety limit")
}

func (failingJobStore) Upsert(context.Context, jobindex.Patch) (jobindex.Record, error) {
	return jobindex.Record{}, nil
}

func newArtifactSinkForTest(t *testing.T, root string, store jobindex.Store, policy ArtifactPolicy) *FileArtifactSink {
	t.Helper()
	sink, err := NewFileArtifactSink(filepath.Join(root, "logs"), filepath.Join(root, "diag"), store, testJobACL{}, policy)
	if err != nil {
		t.Fatal(err)
	}
	return sink
}

func defaultArtifactPolicy() ArtifactPolicy {
	return ArtifactPolicy{
		MaxFileSizeBytes: 1 << 20, RawDiagnosticMaxInputBytes: 2 << 20,
		Retention: time.Hour, TotalCapBytes: 4 << 20, CleanupEvery: time.Minute,
	}
}

func testArtifactMetadata(containerID, runnerName string) ArtifactMetadata {
	return ArtifactMetadata{
		ContainerID: containerID, PoolID: "org", WorkerName: runnerName,
		StartedAt: time.Unix(1, 0).UTC(),
	}
}

type recordingArtifactACL struct {
	mu       sync.Mutex
	hardened map[string]bool
	verified map[string]bool
}

func (a *recordingArtifactACL) Harden(path string) error {
	a.mu.Lock()
	defer a.mu.Unlock()
	if a.hardened == nil {
		a.hardened = map[string]bool{}
	}
	a.hardened[filepath.Clean(path)] = true
	return nil
}

func (a *recordingArtifactACL) Verify(path string) error {
	a.mu.Lock()
	defer a.mu.Unlock()
	if a.verified == nil {
		a.verified = map[string]bool{}
	}
	a.verified[filepath.Clean(path)] = true
	return nil
}

func (a *recordingArtifactACL) wasHardened(path string) bool {
	a.mu.Lock()
	defer a.mu.Unlock()
	return a.hardened[filepath.Clean(path)]
}

type scriptedLoadJobStore struct {
	jobindex.Store
	loads     int
	failLoads map[int]error
}

func (s *scriptedLoadJobStore) Load(ctx context.Context) (jobindex.Catalog, error) {
	s.loads++
	if err, ok := s.failLoads[s.loads]; ok {
		return jobindex.Catalog{}, err
	}
	return s.Store.Load(ctx)
}

func TestCanceledCleanupDoesNotAdvanceScheduleAndRetriesImmediately(t *testing.T) {
	t.Parallel()
	root := t.TempDir()
	baseStore := newTestJobStore(t, filepath.Join(root, "state"))
	now := time.Date(2026, 12, 15, 12, 0, 0, 0, time.UTC)
	store := &scriptedLoadJobStore{
		Store:     baseStore,
		failLoads: map[int]error{2: context.Canceled},
	}
	sink := newArtifactSinkForTest(t, root, store, ArtifactPolicy{
		MaxFileSizeBytes: 1 << 20, RawDiagnosticMaxInputBytes: 2 << 20,
		Retention: 24 * time.Hour, TotalCapBytes: 4 << 20, CleanupEvery: 24 * time.Hour,
	})
	sink.now = func() time.Time { return now }
	expiredPath := filepath.Join(root, "logs", "expired.log")
	if err := os.WriteFile(expiredPath, []byte("expired"), 0o600); err != nil {
		t.Fatal(err)
	}
	closed := false
	if _, err := baseStore.Upsert(context.Background(), jobindex.Patch{
		PoolID: "org", RunnerName: "expired", ContainerID: "container-expired",
		LogPath: expiredPath, FinalizedAt: now.Add(-48 * time.Hour), Open: &closed,
	}); err != nil {
		t.Fatal(err)
	}

	if err := sink.AdoptAndCleanup(context.Background(), nil); !errors.Is(err, context.Canceled) {
		t.Fatalf("first sweep error = %v, want context.Canceled", err)
	}
	if _, err := os.Stat(expiredPath); err != nil {
		t.Fatalf("expired artifact disappeared despite canceled cleanup: %v", err)
	}

	if err := sink.AdoptAndCleanup(context.Background(), nil); err != nil {
		t.Fatalf("immediate retry after cancellation = %v", err)
	}
	if _, err := os.Stat(expiredPath); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("expired artifact still exists after immediate retry: %v", err)
	}
}

func TestFailedCleanupRetriesAfterBoundedBackoffInsteadOfFullCleanupEvery(t *testing.T) {
	t.Parallel()
	root := t.TempDir()
	baseStore := newTestJobStore(t, filepath.Join(root, "state"))
	now := time.Date(2026, 12, 15, 12, 0, 0, 0, time.UTC)
	transientErr := errors.New("temporary disk error")
	store := &scriptedLoadJobStore{
		Store:     baseStore,
		failLoads: map[int]error{2: transientErr},
	}
	sink := newArtifactSinkForTest(t, root, store, ArtifactPolicy{
		MaxFileSizeBytes: 1 << 20, RawDiagnosticMaxInputBytes: 2 << 20,
		Retention: 24 * time.Hour, TotalCapBytes: 4 << 20, CleanupEvery: 24 * time.Hour,
	})
	sink.now = func() time.Time { return now }
	expiredPath := filepath.Join(root, "logs", "expired.log")
	if err := os.WriteFile(expiredPath, []byte("expired"), 0o600); err != nil {
		t.Fatal(err)
	}
	closed := false
	if _, err := baseStore.Upsert(context.Background(), jobindex.Patch{
		PoolID: "org", RunnerName: "expired", ContainerID: "container-expired",
		LogPath: expiredPath, FinalizedAt: now.Add(-48 * time.Hour), Open: &closed,
	}); err != nil {
		t.Fatal(err)
	}

	if err := sink.AdoptAndCleanup(context.Background(), nil); !errors.Is(err, transientErr) {
		t.Fatalf("first sweep error = %v, want transient error", err)
	}

	now = now.Add(failedCleanupRetryDelay - time.Minute)
	beforeBackoffLoads := store.loads
	if err := sink.AdoptAndCleanup(context.Background(), nil); err != nil {
		t.Fatalf("tick inside retry backoff = %v", err)
	}
	if store.loads-beforeBackoffLoads != 1 {
		t.Fatalf("loads inside backoff = %d, want adoption only (1)", store.loads-beforeBackoffLoads)
	}

	now = now.Add(time.Minute)
	if err := sink.AdoptAndCleanup(context.Background(), nil); err != nil {
		t.Fatalf("retry at backoff boundary = %v", err)
	}
	if _, err := os.Stat(expiredPath); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("expired artifact was not cleaned up after backoff retry: %v", err)
	}

	now = now.Add(failedCleanupRetryDelay)
	afterSuccessLoads := store.loads
	if err := sink.AdoptAndCleanup(context.Background(), nil); err != nil {
		t.Fatalf("tick after successful sweep = %v", err)
	}
	if store.loads-afterSuccessLoads != 1 {
		t.Fatalf("loads after successful sweep = %d, want adoption only (1)", store.loads-afterSuccessLoads)
	}
}

func TestTotalCapEvictsSucceededArtifactsBeforeNonSucceeded(t *testing.T) {
	t.Parallel()
	root := t.TempDir()
	store := newTestJobStore(t, filepath.Join(root, "state"))
	now := time.Date(2026, 12, 15, 12, 0, 0, 0, time.UTC)
	sink := newArtifactSinkForTest(t, root, store, ArtifactPolicy{
		MaxFileSizeBytes: 10, RawDiagnosticMaxInputBytes: 20,
		Retention: 24 * time.Hour, TotalCapBytes: 25, CleanupEvery: time.Nanosecond,
	})
	sink.now = func() time.Time { return now }

	closed := false
	entries := []struct {
		name   string
		result string
		age    time.Duration
	}{
		{name: "old-failed", result: "failed", age: 4 * time.Hour},
		{name: "old-canceled", result: "canceled", age: 3 * time.Hour},
		{name: "newer-succeeded", result: "Succeeded", age: 2 * time.Hour},
		{name: "newest-success", result: "success", age: 1 * time.Hour},
	}
	paths := make(map[string]string, len(entries))
	for index, entry := range entries {
		path := filepath.Join(root, "logs", entry.name+".log")
		if err := os.WriteFile(path, bytes.Repeat([]byte{byte('a' + index)}, 10), 0o600); err != nil {
			t.Fatal(err)
		}
		paths[entry.name] = path
		if _, err := store.Upsert(context.Background(), jobindex.Patch{
			PoolID: "org", RunnerName: entry.name, ContainerID: "container-" + entry.name,
			Result: entry.result, LogPath: path, FinalizedAt: now.Add(-entry.age), Open: &closed,
		}); err != nil {
			t.Fatal(err)
		}
	}

	if err := sink.AdoptAndCleanup(context.Background(), nil); err != nil {
		t.Fatal(err)
	}
	for _, evicted := range []string{"newer-succeeded", "newest-success"} {
		if _, err := os.Stat(paths[evicted]); !errors.Is(err, os.ErrNotExist) {
			t.Fatalf("succeeded artifact %q was not evicted under cap pressure: %v", evicted, err)
		}
	}
	for _, kept := range []string{"old-failed", "old-canceled"} {
		if _, err := os.Stat(paths[kept]); err != nil {
			t.Fatalf("non-succeeded artifact %q was evicted before succeeded artifacts: %v", kept, err)
		}
	}
}

func TestTotalCapStillEvictsExpiredFailuresAndFallsBackToNonSucceededOverCap(t *testing.T) {
	t.Parallel()
	root := t.TempDir()
	store := newTestJobStore(t, filepath.Join(root, "state"))
	now := time.Date(2026, 12, 15, 12, 0, 0, 0, time.UTC)
	sink := newArtifactSinkForTest(t, root, store, ArtifactPolicy{
		MaxFileSizeBytes: 10, RawDiagnosticMaxInputBytes: 20,
		Retention: 24 * time.Hour, TotalCapBytes: 15, CleanupEvery: time.Nanosecond,
	})
	sink.now = func() time.Time { return now }

	closed := false
	entries := []struct {
		name   string
		result string
		age    time.Duration
	}{
		{name: "expired-failed", result: "failed", age: 30 * time.Hour},
		{name: "older-failed", result: "failed", age: 3 * time.Hour},
		{name: "middle-unknown", result: "", age: 2 * time.Hour},
		{name: "newer-failed", result: "failed", age: 1 * time.Hour},
		{name: "recent-succeeded", result: "succeeded", age: 30 * time.Minute},
	}
	paths := make(map[string]string, len(entries))
	for index, entry := range entries {
		path := filepath.Join(root, "logs", entry.name+".log")
		if err := os.WriteFile(path, bytes.Repeat([]byte{byte('a' + index)}, 10), 0o600); err != nil {
			t.Fatal(err)
		}
		paths[entry.name] = path
		if _, err := store.Upsert(context.Background(), jobindex.Patch{
			PoolID: "org", RunnerName: entry.name, ContainerID: "container-" + entry.name,
			Result: entry.result, LogPath: path, FinalizedAt: now.Add(-entry.age), Open: &closed,
		}); err != nil {
			t.Fatal(err)
		}
	}

	if err := sink.AdoptAndCleanup(context.Background(), nil); err != nil {
		t.Fatal(err)
	}
	for _, evicted := range []string{"expired-failed", "recent-succeeded", "older-failed", "middle-unknown"} {
		if _, err := os.Stat(paths[evicted]); !errors.Is(err, os.ErrNotExist) {
			t.Fatalf("artifact %q should have been evicted: %v", evicted, err)
		}
	}
	if _, err := os.Stat(paths["newer-failed"]); err != nil {
		t.Fatalf("newest non-expired failure was evicted past cap floor: %v", err)
	}
}

func (a *recordingArtifactACL) wasVerified(path string) bool {
	a.mu.Lock()
	defer a.mu.Unlock()
	return a.verified[filepath.Clean(path)]
}
