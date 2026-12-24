package docker

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/melodic-software/ci-runner/internal/jobindex"
)

type pathRecordingACL struct{ hardened []string }

func (a *pathRecordingACL) Harden(path string) error {
	a.hardened = append(a.hardened, path)
	return nil
}

func (*pathRecordingACL) Verify(string) error { return nil }

func TestEveryArtifactWriterUsesATemporaryThatRetentionKeeps(t *testing.T) {
	t.Parallel()
	for name, write := range map[string]func(*FileArtifactSink, ArtifactMetadata) error{
		"log": writeLogArtifact, "diagnostics": writeDiagnosticArtifact, "resources": writeResourceArtifact,
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			root := t.TempDir()
			acl := &pathRecordingACL{}
			sink, err := NewFileArtifactSink(filepath.Join(root, "logs"), filepath.Join(root, "diag"), newTestJobStore(t, filepath.Join(root, "state")), acl, defaultArtifactPolicy())
			if err != nil {
				t.Fatal(err)
			}
			acl.hardened = nil
			if err := write(sink, testArtifactMetadata("container-1", "runner-1")); err != nil {
				t.Fatal(err)
			}
			if len(acl.hardened) == 0 {
				t.Fatal("the writer secured no temporary file")
			}
			temporary := filepath.Base(acl.hardened[0])
			if !isInFlightTemporary(temporary) {
				t.Fatalf("retention can delete temporary %q while it is written; "+
					"give the writer a TemporaryPattern that is listed in artifactTemporaryPatterns; "+
					"dropping the writer from this test is not a fix", temporary)
			}
		})
	}
}

func TestAuditClassifiesReferencedPresentMissingAndUnreferencedFiles(t *testing.T) {
	t.Parallel()
	root := t.TempDir()
	store := newTestJobStore(t, filepath.Join(root, "state"))
	sink := newArtifactSinkForTest(t, root, store, defaultArtifactPolicy())
	now := time.Now().UTC()
	old := now.Add(-48 * time.Hour)
	recent := now.Add(-time.Hour)

	presentLog := filepath.Join(root, "logs", "present.log")
	missingLog := filepath.Join(root, "logs", "missing.log")
	oldOrphan := filepath.Join(root, "logs", "old-orphan.log")
	recentOrphan := filepath.Join(root, "logs", "recent-orphan.log")
	inFlight := filepath.Join(root, "logs", ".ci-runner-log-live.tmp")
	for _, spec := range []struct {
		path string
		when time.Time
	}{
		{path: presentLog, when: recent},
		{path: oldOrphan, when: old},
		{path: recentOrphan, when: now.Add(-30 * time.Minute)},
		{path: inFlight, when: now.Add(-30 * time.Minute)},
	} {
		writeAgedFile(t, spec.path, []byte("evidence"), spec.when)
	}
	if _, err := store.Upsert(context.Background(), jobindex.Patch{
		PoolID: "org", RunnerName: "present", ContainerID: "container-present",
		LogPath: presentLog, DiagnosticPath: "", ArtifactStartedAt: now,
	}); err != nil {
		t.Fatal(err)
	}
	if _, err := store.Upsert(context.Background(), jobindex.Patch{
		PoolID: "org", RunnerName: "missing", ContainerID: "container-missing",
		LogPath: missingLog, DiagnosticPath: "", ArtifactStartedAt: now,
	}); err != nil {
		t.Fatal(err)
	}

	report, err := sink.Audit(context.Background(), nil, false, "docker engine unavailable")
	if err != nil {
		t.Fatal(err)
	}
	if !report.CatalogAvailable || report.CatalogError != "" {
		t.Fatalf("catalog availability = %t error=%q", report.CatalogAvailable, report.CatalogError)
	}
	if report.InventoryAvailable || report.InventoryError != "docker engine unavailable" {
		t.Fatalf("inventory availability = %t error=%q", report.InventoryAvailable, report.InventoryError)
	}

	logDirectory := findAuditDirectory(t, report, filepath.Join(root, "logs"))
	assertAuditFile(t, logDirectory, presentLog, ArtifactReferencedPresent, false)
	assertAuditFile(t, logDirectory, oldOrphan, ArtifactUnreferencedPastCutoff, false)
	assertAuditFile(t, logDirectory, recentOrphan, ArtifactUnreferencedWithinCutoff, false)
	assertAuditFile(t, logDirectory, inFlight, ArtifactUnreferencedWithinCutoff, true)

	if len(report.ReferencedMissing) != 1 || report.ReferencedMissing[0].Path != missingLog {
		t.Fatalf("referenced missing = %#v, want %q", report.ReferencedMissing, missingLog)
	}
}

func TestAuditWorksWhenTheCatalogIsAbsent(t *testing.T) {
	t.Parallel()
	root := t.TempDir()
	store := newTestJobStore(t, filepath.Join(root, "state"))
	sink := newArtifactSinkForTest(t, root, store, defaultArtifactPolicy())
	orphan := filepath.Join(root, "logs", "catalog-absent.log")
	old := time.Now().Add(-48 * time.Hour)
	writeAgedFile(t, orphan, []byte("orphan"), old)

	report, err := sink.Audit(context.Background(), nil, false, "")
	if err != nil {
		t.Fatal(err)
	}
	logDirectory := findAuditDirectory(t, report, filepath.Join(root, "logs"))
	assertAuditFile(t, logDirectory, orphan, ArtifactUnreferencedPastCutoff, false)
}

func TestAuditReportsTombstonedAdoptedContainersWhenInventoryIsAvailable(t *testing.T) {
	t.Parallel()
	root := t.TempDir()
	store := newTestJobStore(t, filepath.Join(root, "state"))
	sink := newArtifactSinkForTest(t, root, store, defaultArtifactPolicy())
	tombstone := time.Now().UTC()
	if _, err := store.Upsert(context.Background(), jobindex.Patch{
		PoolID: "org", RunnerName: "frozen", ContainerID: "container-old",
		TombstonedAt: &tombstone,
	}); err != nil {
		t.Fatal(err)
	}
	adopted := []ArtifactMetadata{{
		ContainerID: "container-live", PoolID: "org", WorkerName: "frozen",
		StartedAt: time.Unix(1, 0).UTC(),
	}}

	report, err := sink.Audit(context.Background(), adopted, true, "")
	if err != nil {
		t.Fatal(err)
	}
	if len(report.TombstonedAdopted) != 1 {
		t.Fatalf("tombstoned adopted = %#v", report.TombstonedAdopted)
	}
	if report.TombstonedAdopted[0].ContainerID != "container-live" {
		t.Fatalf("tombstoned adopted container = %#v", report.TombstonedAdopted[0])
	}
}

func TestAuditSurfacesDropJournalEntries(t *testing.T) {
	t.Parallel()
	root := t.TempDir()
	stateDirectory := filepath.Join(root, "state")
	store := newTestJobStore(t, stateDirectory)
	sink := newArtifactSinkForTest(t, root, store, defaultArtifactPolicy())
	now := time.Unix(830, 0).UTC()
	droppedLog := filepath.Join(root, "logs", "dropped.log")
	if err := os.WriteFile(droppedLog, []byte("evidence"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(stateDirectory, 0o700); err != nil {
		t.Fatal(err)
	}
	journal := jobindex.DropJournal{
		SchemaVersion: 1,
		Entries: []jobindex.DropEntry{{
			DroppedAt: now, PoolID: "org", RunnerName: "dropped", JobID: "job-dropped", LogPath: droppedLog,
		}},
	}
	encoded, err := json.Marshal(journal)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(stateDirectory, "jobs-drop.json"), append(encoded, '\n'), 0o600); err != nil {
		t.Fatal(err)
	}

	report, err := sink.Audit(context.Background(), nil, false, "")
	if err != nil {
		t.Fatal(err)
	}
	if len(report.CompactionsDropped) != 1 || report.CompactionsDropped[0].RunnerName != "dropped" {
		t.Fatalf("compactions dropped = %#v", report.CompactionsDropped)
	}
	logDirectory := findAuditDirectory(t, report, filepath.Join(root, "logs"))
	assertAuditFile(t, logDirectory, droppedLog, ArtifactReferencedPresent, false)
}

func TestPurgeDryRunSkipsInFlightTemporaryFiles(t *testing.T) {
	t.Parallel()
	root := t.TempDir()
	store := newTestJobStore(t, filepath.Join(root, "state"))
	sink := newArtifactSinkForTest(t, root, store, defaultArtifactPolicy())
	old := time.Now().Add(-48 * time.Hour)
	orphan := filepath.Join(root, "logs", "purge-me.log")
	inFlight := filepath.Join(root, "logs", ".ci-runner-diag-live.tmp")
	for _, path := range []string{orphan, inFlight} {
		writeAgedFile(t, path, []byte("evidence"), old)
	}

	result, err := sink.PurgeUnreferenced(context.Background(), true)
	if err != nil {
		t.Fatal(err)
	}
	if result.DeleteCount != 1 || len(result.Deleted) != 1 || result.Deleted[0].Path != orphan {
		t.Fatalf("purge dry-run deleted = %#v", result.Deleted)
	}
	if len(result.Skipped) != 1 || result.Skipped[0].Path != inFlight {
		t.Fatalf("purge dry-run skipped = %#v", result.Skipped)
	}
	if _, err := os.Stat(orphan); err != nil {
		t.Fatalf("dry-run removed orphan: %v", err)
	}
}

func TestPurgeConfirmRemovesUnreferencedNonTemporaryFiles(t *testing.T) {
	t.Parallel()
	root := t.TempDir()
	store := newTestJobStore(t, filepath.Join(root, "state"))
	sink := newArtifactSinkForTest(t, root, store, defaultArtifactPolicy())
	orphan := filepath.Join(root, "logs", "purge-me.log")
	old := time.Now().Add(-48 * time.Hour)
	writeAgedFile(t, orphan, []byte("evidence"), old)

	result, err := sink.PurgeUnreferenced(context.Background(), false)
	if err != nil {
		t.Fatal(err)
	}
	if result.DeleteCount != 1 {
		t.Fatalf("purge delete count = %d", result.DeleteCount)
	}
	if _, err := os.Stat(orphan); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("orphan still exists: %v", err)
	}
}

func TestAuditProtectsInventoryDerivedPathsWhenCatalogRecordIsTombstoned(t *testing.T) {
	t.Parallel()
	root := t.TempDir()
	store := newTestJobStore(t, filepath.Join(root, "state"))
	sink := newArtifactSinkForTest(t, root, store, defaultArtifactPolicy())
	metadata := testArtifactMetadata("container-live", "frozen")
	logPath := filepath.Join(root, "logs", artifactBaseName(metadata)+".log")
	diagnosticPath := filepath.Join(root, "diag", artifactBaseName(metadata)+"-diag.tar.gz")
	old := time.Now().Add(-48 * time.Hour)
	for _, path := range []string{logPath, diagnosticPath} {
		writeAgedFile(t, path, []byte("evidence"), old)
	}
	tombstone := time.Now().UTC()
	if _, err := store.Upsert(context.Background(), jobindex.Patch{
		PoolID: metadata.PoolID, RunnerName: metadata.WorkerName, ContainerID: "container-old",
		TombstonedAt: &tombstone,
	}); err != nil {
		t.Fatal(err)
	}

	report, err := sink.Audit(context.Background(), []ArtifactMetadata{metadata}, true, "")
	if err != nil {
		t.Fatal(err)
	}
	logDirectory := findAuditDirectory(t, report, filepath.Join(root, "logs"))
	diagnosticDirectory := findAuditDirectory(t, report, filepath.Join(root, "diag"))
	assertAuditFile(t, logDirectory, logPath, ArtifactReferencedPresent, false)
	assertAuditFile(t, diagnosticDirectory, diagnosticPath, ArtifactReferencedPresent, false)
}

func TestPurgeProtectsInventoryDerivedPathsWhenCatalogRecordIsTombstoned(t *testing.T) {
	t.Parallel()
	root := t.TempDir()
	store := newTestJobStore(t, filepath.Join(root, "state"))
	sink := newArtifactSinkForTest(t, root, store, defaultArtifactPolicy())
	metadata := testArtifactMetadata("container-live", "frozen")
	logPath := filepath.Join(root, "logs", artifactBaseName(metadata)+".log")
	old := time.Now().Add(-48 * time.Hour)
	writeAgedFile(t, logPath, []byte("evidence"), old)
	tombstone := time.Now().UTC()
	if _, err := store.Upsert(context.Background(), jobindex.Patch{
		PoolID: metadata.PoolID, RunnerName: metadata.WorkerName, ContainerID: "container-old",
		TombstonedAt: &tombstone,
	}); err != nil {
		t.Fatal(err)
	}

	result, err := sink.PurgeUnreferencedNow(context.Background(), []ArtifactMetadata{metadata}, false)
	if err != nil {
		t.Fatal(err)
	}
	if result.DeleteCount != 0 {
		t.Fatalf("purge deleted inventory-derived artifacts: %#v", result.Deleted)
	}
	if _, err := os.Stat(logPath); err != nil {
		t.Fatalf("inventory-derived artifact was removed: %v", err)
	}
}

func TestPurgeFailsWhenTheCatalogCannotBeRead(t *testing.T) {
	t.Parallel()
	root := t.TempDir()
	sink := newArtifactSinkForTest(t, root, failingJobStore{}, defaultArtifactPolicy())
	orphan := filepath.Join(root, "logs", "unknown.log")
	old := time.Now().Add(-48 * time.Hour)
	writeAgedFile(t, orphan, []byte("unknown"), old)

	if _, err := sink.PurgeUnreferenced(context.Background(), true); err == nil {
		t.Fatal("purge must fail when the catalog cannot be read")
	}
	if _, err := os.Stat(orphan); err != nil {
		t.Fatalf("purge deleted artifacts after an unreadable catalog load: %v", err)
	}
}

func writeAgedFile(t *testing.T, path string, content []byte, modTime time.Time) {
	t.Helper()
	if err := os.WriteFile(path, content, 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Chtimes(path, modTime, modTime); err != nil {
		t.Fatal(err)
	}
}

func findAuditDirectory(t *testing.T, report ArtifactAuditReport, want string) ArtifactAuditDirectory {
	t.Helper()
	for _, directory := range report.Directories {
		if directory.Directory == want {
			return directory
		}
	}
	t.Fatalf("audit directories = %#v, want %q", report.Directories, want)
	return ArtifactAuditDirectory{}
}

func assertAuditFile(t *testing.T, directory ArtifactAuditDirectory, path string, class ArtifactFileClass, inFlight bool) {
	t.Helper()
	for _, file := range directory.Files {
		if file.Path != path {
			continue
		}
		if file.Classification != class || file.InFlightTemporary != inFlight {
			t.Fatalf("file %q classification = %q inFlight=%t, want %q inFlight=%t", path, file.Classification, file.InFlightTemporary, class, inFlight)
		}
		return
	}
	t.Fatalf("file %q not found in %#v", path, directory.Files)
}
