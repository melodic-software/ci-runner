package jobindex

import (
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"
)

func TestDropEntryArtifactPathsIncludesDerivedResourceSidecar(t *testing.T) {
	t.Parallel()
	diagnosticPath := filepath.Join(t.TempDir(), "worker-diag.tar.gz")
	entry := DropEntry{DiagnosticPath: diagnosticPath}
	paths := entry.ArtifactPaths()
	if len(paths) != 2 {
		t.Fatalf("artifact paths = %#v, want diagnostic and resource sidecar", paths)
	}
	wantSidecar := strings.TrimSuffix(diagnosticPath, "-diag.tar.gz") + "-resources.json"
	if paths[1] != wantSidecar {
		t.Fatalf("resource sidecar = %q, want %q", paths[1], wantSidecar)
	}
}

func TestSaveRecordsEveryTier2DropInTheDropJournal(t *testing.T) {
	t.Parallel()
	directory := t.TempDir()
	store := newFileStoreForTest(t, directory)
	now := time.Unix(800, 0).UTC()
	store.now = func() time.Time { return now }
	logDirectory := filepath.Join(directory, "logs")
	diagnosticDirectory := filepath.Join(directory, "diag")
	if err := os.MkdirAll(logDirectory, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(diagnosticDirectory, 0o700); err != nil {
		t.Fatal(err)
	}

	catalog := oversizedCatalog(now, 704, 64, func(record *Record, at time.Time) {
		fillCompleted(record, at)
		record.ContainerID = strings.Replace(record.RunnerName, "runner", "container", 1)
		record.LogPath = filepath.Join(logDirectory, record.RunnerName+".log")
		record.DiagnosticPath = filepath.Join(diagnosticDirectory, record.RunnerName+"-diag.tar.gz")
	})
	completed := slices.Clone(catalog.Records)
	catalog.Records = append(catalog.Records, protectedRecords(now)...)
	survivors := saveOversizedCatalog(t, store, catalog)

	journal, err := LoadDropJournal(directory)
	if err != nil {
		t.Fatal(err)
	}
	if len(journal.Entries) == 0 {
		t.Fatal("expected tier-2 drops in the journal")
	}

	expectedDrops := make(map[string]Record, len(completed))
	for _, record := range completed {
		if _, ok := survivors[record.RunnerName]; !ok {
			expectedDrops[record.RunnerName] = record
		}
	}
	if len(expectedDrops) == 0 {
		t.Fatal("fixture did not drop any completed records")
	}

	journaledPaths := make(map[string]struct{})
	for _, entry := range journal.Entries {
		if entry.DroppedAt != now {
			t.Fatalf("entry droppedAt = %v, want %v", entry.DroppedAt, now)
		}
		if _, ok := survivors[entry.RunnerName]; ok {
			t.Fatalf("surviving record %q was also journaled as dropped", entry.RunnerName)
		}
		original, ok := expectedDrops[entry.RunnerName]
		if !ok {
			t.Fatalf("unexpected journaled runner %q", entry.RunnerName)
		}
		if entry.PoolID != original.PoolID || entry.JobID != original.JobID || entry.ContainerID != original.ContainerID ||
			entry.LogPath != original.LogPath || entry.DiagnosticPath != original.DiagnosticPath {
			t.Fatalf("journaled entry for %q has unexpected fields", entry.RunnerName)
		}
		for _, path := range entry.ArtifactPaths() {
			journaledPaths[path] = struct{}{}
		}
		delete(expectedDrops, entry.RunnerName)
	}
	if len(expectedDrops) != 0 {
		t.Fatalf("journal missed %d dropped runners", len(expectedDrops))
	}
	if len(journaledPaths) == 0 {
		t.Fatal("expected artifact paths in journaled drops")
	}

	referenced := make(map[string]struct{})
	for _, record := range survivors {
		if record.LogPath != "" {
			referenced[record.LogPath] = struct{}{}
		}
		if record.DiagnosticPath != "" {
			referenced[record.DiagnosticPath] = struct{}{}
		}
		if sidecar, err := ResourceEvidencePath(record); err == nil && sidecar != "" {
			referenced[sidecar] = struct{}{}
		}
	}
	for path := range journaledPaths {
		if _, ok := referenced[path]; ok {
			t.Fatalf("journaled artifact path %q is still referenced by the catalog", path)
		}
	}
}

func TestSaveSucceedsWhenTheDropJournalIsUnreadable(t *testing.T) {
	t.Parallel()
	directory := t.TempDir()
	store := newFileStoreForTest(t, directory)
	now := time.Unix(810, 0).UTC()
	store.now = func() time.Time { return now }
	journalPath := filepath.Join(directory, dropJournalFilename)
	unreadable := []byte("{")
	if err := os.WriteFile(journalPath, unreadable, 0o600); err != nil {
		t.Fatal(err)
	}

	catalog := oversizedCatalog(now, 704, 64, fillCompleted)
	survivors := saveOversizedCatalog(t, store, catalog)
	if len(survivors) >= len(catalog.Records) {
		t.Fatal("fixture did not drop any completed records")
	}
	journal, err := os.ReadFile(journalPath)
	if err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(journal, unreadable) {
		t.Fatalf("journal = %d bytes, want the unreadable journal unchanged", len(journal))
	}
}

func TestSaveDoesNotJournalTier1TombstoneDrops(t *testing.T) {
	t.Parallel()
	directory := t.TempDir()
	store := newFileStoreForTest(t, directory)
	now := time.Unix(810, 0).UTC()
	store.now = func() time.Time { return now }

	catalog := oversizedCatalog(now, 512, 64, fillTombstone)
	catalog.Records = append(catalog.Records, Record{PoolID: "org", RunnerName: "runner-live", JobID: "job-live", JobStartedAt: now, UpdatedAt: now})
	saveOversizedCatalog(t, store, catalog)
	journal, err := LoadDropJournal(directory)
	if err != nil {
		t.Fatal(err)
	}
	if len(journal.Entries) != 0 {
		t.Fatalf("tier-1 tombstone compaction must not write the drop journal, got %#v", journal.Entries)
	}
	if _, err := os.Stat(filepath.Join(directory, dropJournalFilename)); !os.IsNotExist(err) {
		t.Fatalf("unexpected drop journal file after tier-1-only compaction: %v", err)
	}
}

func TestDropJournalIsBoundedByMaximumJobState(t *testing.T) {
	t.Parallel()
	directory := t.TempDir()
	now := time.Unix(820, 0).UTC()
	padding := strings.Repeat("p", 2048)
	var records []Record
	for index := range 4096 {
		completed := now.Add(-time.Duration(index) * time.Minute)
		runner := fmt.Sprintf("runner-%07d", index)
		records = append(records, Record{
			PoolID: "org", RunnerName: runner,
			JobID: fmt.Sprintf("job-%07d-%s", index, padding), Result: "succeeded",
			LogPath:        filepath.Join(directory, runner+".log"),
			DiagnosticPath: filepath.Join(directory, runner+"-diag.tar.gz"),
			JobStartedAt:   completed.Add(-time.Minute), CompletedAt: completed, FinalizedAt: completed, UpdatedAt: now,
		})
	}
	appendDropJournal(directory, testACL{}, records, now)
	info, err := os.Stat(filepath.Join(directory, dropJournalFilename))
	if err != nil {
		t.Fatal(err)
	}
	if info.Size() > maximumJobState {
		t.Fatalf("drop journal is %d bytes, above the %d-byte cap", info.Size(), maximumJobState)
	}
	journal, err := LoadDropJournal(directory)
	if err != nil {
		t.Fatal(err)
	}
	if len(journal.Entries) == 0 || len(journal.Entries) >= len(records) {
		t.Fatalf("expected partial retention, got %d entries from %d drops", len(journal.Entries), len(records))
	}
	oldest := journal.Entries[0].RunnerName
	newest := journal.Entries[len(journal.Entries)-1].RunnerName
	if oldest >= newest {
		t.Fatalf("journal must drop oldest entries first, got oldest=%q newest=%q", oldest, newest)
	}
}
