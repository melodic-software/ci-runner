package docker

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/melodic-software/ci-runner/internal/jobindex"
	"github.com/melodic-software/ci-runner/internal/scaleset"
)

const productionRetention = 336 * time.Hour

func TestTombstonesLiveOneDayOrTheShorterArtifactRetention(t *testing.T) {
	t.Parallel()
	for _, test := range []struct {
		name      string
		retention time.Duration
		age       time.Duration
		kept      bool
	}{
		{name: "just inside one day", retention: productionRetention, age: 24*time.Hour - time.Second, kept: true},
		{name: "one day", retention: productionRetention, age: 24 * time.Hour},
		{name: "just inside a shorter retention", retention: 6 * time.Hour, age: 6*time.Hour - time.Second, kept: true},
		{name: "a shorter retention", retention: 6 * time.Hour, age: 6 * time.Hour},
	} {
		t.Run(test.name, func(t *testing.T) {
			t.Parallel()
			root := t.TempDir()
			store := newTestJobStore(t, filepath.Join(root, "state"))
			now := time.Date(2026, 12, 15, 12, 0, 0, 0, time.UTC)
			sink := newTombstoneSink(t, root, store, test.retention, &now)
			upsertJobs(t, store, tombstonePatch("finished", now.Add(-test.age)))

			if err := sink.AdoptAndCleanup(context.Background(), nil); err != nil {
				t.Fatal(err)
			}
			if _, kept := loadJobs(t, store)["finished"]; kept != test.kept {
				t.Fatalf("tombstone kept = %t after %s with %s retention, want %t", kept, test.age, test.retention, test.kept)
			}
		})
	}
}

func TestTombstoneLifetimeDoesNotShortenArtifactRetention(t *testing.T) {
	t.Parallel()
	root := t.TempDir()
	store := newTestJobStore(t, filepath.Join(root, "state"))
	now := time.Date(2026, 12, 15, 12, 0, 0, 0, time.UTC)
	sink := newTombstoneSink(t, root, store, productionRetention, &now)
	retained := finalizedPatch(root, "retained", now.Add(-productionRetention+time.Second))
	expired := finalizedPatch(root, "expired", now.Add(-productionRetention))
	for _, patch := range []jobindex.Patch{retained, expired} {
		if err := os.WriteFile(patch.LogPath, []byte("evidence"), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	upsertJobs(t, store, retained, expired)

	if err := sink.AdoptAndCleanup(context.Background(), nil); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(retained.LogPath); err != nil {
		t.Fatalf("log inside artifact retention was removed: %v", err)
	}
	if _, err := os.Stat(expired.LogPath); !os.IsNotExist(err) {
		t.Fatalf("log past artifact retention still exists: %v", err)
	}
	records := loadJobs(t, store)
	if record := records["retained"]; record.LogPath == "" || record.TombstonedAt != nil {
		t.Fatalf("record inside artifact retention = %#v, want live", record)
	}
	if record := records["expired"]; record.TombstonedAt == nil {
		t.Fatalf("record past artifact retention = %#v, want a tombstone", record)
	}
}

func TestHourlyCleanupIgnoresRepeatedJobEventsForOneDayThenPrunes(t *testing.T) {
	t.Parallel()
	root := t.TempDir()
	store := newTestJobStore(t, filepath.Join(root, "state"))
	evictedAt := time.Date(2026, 12, 15, 12, 0, 0, 0, time.UTC)
	now := evictedAt
	sink := newTombstoneSink(t, root, store, productionRetention, &now)
	upsertJobs(t, store, finalizedPatch(root, "finished", now.Add(-productionRetention)))
	if err := sink.AdoptAndCleanup(context.Background(), nil); err != nil {
		t.Fatal(err)
	}
	tombstone := loadJobs(t, store)["finished"]
	if tombstone.TombstonedAt == nil {
		t.Fatalf("evicted record = %#v, want a tombstone", tombstone)
	}

	events := jobindex.EventSink{Store: store, Now: func() time.Time { return now }}
	for hour := 1; hour < 24; hour++ {
		now = evictedAt.Add(time.Duration(hour) * time.Hour)
		if err := sink.AdoptAndCleanup(context.Background(), nil); err != nil {
			t.Fatal(err)
		}
		if err := events.RecordBatch(context.Background(), repeatedEvents("finished")); err != nil {
			t.Fatal(err)
		}
		if record := loadJobs(t, store)["finished"]; !reflect.DeepEqual(record, tombstone) {
			t.Fatalf("repeated events after %d h changed the tombstone:\n got %#v\nwant %#v", hour, record, tombstone)
		}
	}

	now = evictedAt.Add(24 * time.Hour)
	if err := sink.AdoptAndCleanup(context.Background(), nil); err != nil {
		t.Fatal(err)
	}
	if record, kept := loadJobs(t, store)["finished"]; kept {
		t.Fatalf("tombstone survived the hourly cleanup at 24 h: %#v", record)
	}
}

func TestJobEventsAfterTombstonePruneNeverChangeAnotherWorker(t *testing.T) {
	t.Parallel()
	both := repeatedEvents("finished")
	for _, test := range []struct {
		name  string
		batch scaleset.JobEventBatch
	}{
		{name: "start", batch: scaleset.JobEventBatch{Started: both.Started}},
		{name: "completion", batch: scaleset.JobEventBatch{Completed: both.Completed}},
		{name: "start and completion", batch: both},
	} {
		t.Run(test.name, func(t *testing.T) {
			t.Parallel()
			root := t.TempDir()
			store := newTestJobStore(t, filepath.Join(root, "state"))
			now := time.Date(2026, 12, 15, 12, 0, 0, 0, time.UTC)
			sink := newTombstoneSink(t, root, store, productionRetention, &now)
			idle := testArtifactMetadata("container-idle", "idle")
			busy := testArtifactMetadata("container-busy", "busy")
			upsertJobs(t, store,
				tombstonePatch("finished", now.Add(-25*time.Hour)),
				openPatch(idle, "", time.Time{}),
				openPatch(busy, "job-busy", now.Add(-time.Minute)),
			)
			if err := sink.AdoptAndCleanup(context.Background(), []ArtifactMetadata{idle, busy}); err != nil {
				t.Fatal(err)
			}
			before := loadJobs(t, store)
			if _, kept := before["finished"]; kept {
				t.Fatal("expired tombstone was not pruned")
			}

			events := jobindex.EventSink{Store: store, Now: func() time.Time { return now }}
			if err := events.RecordBatch(context.Background(), test.batch); err != nil {
				t.Fatal(err)
			}
			after := loadJobs(t, store)
			for _, runner := range []string{"idle", "busy"} {
				if !reflect.DeepEqual(after[runner], before[runner]) {
					t.Fatalf("late event changed %q:\n got %#v\nwant %#v", runner, after[runner], before[runner])
				}
			}
			if jobID, active, err := store.ActiveJob(context.Background(), "org", "idle"); err != nil || active {
				t.Fatalf("idle worker = %q, active %t, %v; want idle", jobID, active, err)
			}
			if jobID, active, err := store.ActiveJob(context.Background(), "org", "busy"); err != nil || !active || jobID != "job-busy" {
				t.Fatalf("busy worker = %q, active %t, %v; want job-busy", jobID, active, err)
			}
		})
	}
}

func TestFirstCleanupShrinksAnIndexAtItsCapInOneSave(t *testing.T) {
	t.Parallel()
	const (
		indexCap         = 8 << 20
		tombstoneCount   = 3_000
		liveTriples      = 40
		tombstoneSpacing = 6 * time.Minute
	)
	root := t.TempDir()
	stateDirectory := filepath.Join(root, "state")
	acl := &savesACL{stateDirectory: stateDirectory}
	store, err := jobindex.NewFileStore(stateDirectory, &testJobLocker{}, acl)
	if err != nil {
		t.Fatal(err)
	}
	now := time.Date(2026, 12, 15, 12, 0, 0, 0, time.UTC)
	sink := newTombstoneSink(t, root, store, productionRetention, &now)

	var patches []jobindex.Patch
	var adopted []ArtifactMetadata
	for index := range liveTriples {
		running := testArtifactMetadata(fmt.Sprintf("container-running-%d", index), fmt.Sprintf("running-%d", index))
		adopted = append(adopted, running)
		patches = append(patches,
			openPatch(running, fmt.Sprintf("job-running-%d", index), now.Add(-time.Minute)),
			finalizedPatch(root, fmt.Sprintf("retained-%d", index), now.Add(-13*24*time.Hour)),
			jobindex.Patch{PoolID: "org", RunnerName: fmt.Sprintf("started-%d", index), JobID: fmt.Sprintf("job-started-%d", index), JobStartedAt: now.Add(-48 * time.Hour)},
		)
	}
	patches = append(patches, tombstonePatch("recent", now.Add(-time.Hour)))
	wantRunners := make(map[string]struct{}, len(patches))
	for _, patch := range patches {
		wantRunners[patch.RunnerName] = struct{}{}
	}
	for index := range tombstoneCount {
		patches = append(patches, tombstonePatch(
			fmt.Sprintf("old-%05d-%s", index, strings.Repeat("x", 1000)),
			now.Add(-25*time.Hour-time.Duration(index)*tombstoneSpacing),
		))
	}
	upsertJobs(t, store, patches...)
	if size := indexSize(t, stateDirectory); size > indexCap || size < indexCap*95/100 {
		t.Fatalf("seeded index is %d bytes, want it at the %d-byte cap", size, indexCap)
	}
	before := loadJobs(t, store)
	acl.saves = 0

	if err := sink.AdoptAndCleanup(context.Background(), adopted); err != nil {
		t.Fatal(err)
	}
	if acl.saves != 1 {
		t.Fatalf("first cleanup saved the index %d times, want 1", acl.saves)
	}
	if size := indexSize(t, stateDirectory); size > indexCap/10 {
		t.Fatalf("index is %d bytes after the first cleanup, want under a tenth of its cap", size)
	}
	after := loadJobs(t, store)
	if len(after) != len(wantRunners) {
		t.Fatalf("index holds %d records after the first cleanup, want %d", len(after), len(wantRunners))
	}
	for runner := range wantRunners {
		if record, kept := after[runner]; !kept || !reflect.DeepEqual(record, before[runner]) {
			t.Fatalf("record %q changed:\n got %#v\nwant %#v", runner, record, before[runner])
		}
	}
}

type savesACL struct {
	testJobACL
	stateDirectory string
	saves          int
}

// Harden counts index saves: the store secures the state directory once per save.
func (a *savesACL) Harden(path string) error {
	if path == a.stateDirectory {
		a.saves++
	}
	return nil
}

func newTombstoneSink(t *testing.T, root string, store jobindex.Store, retention time.Duration, now *time.Time) *FileArtifactSink {
	t.Helper()
	sink := newArtifactSinkForTest(t, root, store, ArtifactPolicy{
		MaxFileSizeBytes: 1 << 20, RawDiagnosticMaxInputBytes: 2 << 20,
		Retention: retention, TotalCapBytes: 4 << 20, CleanupEvery: time.Hour,
	})
	sink.now = func() time.Time { return *now }
	return sink
}

func tombstonePatch(runner string, tombstonedAt time.Time) jobindex.Patch {
	closed := false
	return jobindex.Patch{
		PoolID: "org", RunnerName: runner, ContainerID: "container-" + runner, JobID: "job-" + runner,
		Result: "succeeded", JobStartedAt: tombstonedAt.Add(-2 * time.Hour), CompletedAt: tombstonedAt.Add(-time.Hour),
		FinalizedAt: tombstonedAt.Add(-time.Hour), Open: &closed, TombstonedAt: &tombstonedAt,
	}
}

func finalizedPatch(root, runner string, finalizedAt time.Time) jobindex.Patch {
	closed := false
	return jobindex.Patch{
		PoolID: "org", RunnerName: runner, ContainerID: "container-" + runner, JobID: "job-" + runner,
		Result: "succeeded", LogPath: filepath.Join(root, "logs", runner+".log"),
		JobStartedAt: finalizedAt.Add(-time.Hour), CompletedAt: finalizedAt, FinalizedAt: finalizedAt, Open: &closed,
	}
}

func openPatch(metadata ArtifactMetadata, jobID string, jobStartedAt time.Time) jobindex.Patch {
	open := true
	return jobindex.Patch{
		PoolID: metadata.PoolID, RunnerName: metadata.WorkerName, ContainerID: metadata.ContainerID,
		ArtifactStartedAt: metadata.StartedAt, JobID: jobID, JobStartedAt: jobStartedAt, Open: &open,
	}
}

func repeatedEvents(runner string) scaleset.JobEventBatch {
	return scaleset.JobEventBatch{
		Started:   []scaleset.JobStart{{PoolID: "org", RunnerName: runner, JobID: "job-" + runner}},
		Completed: []scaleset.JobCompletion{{PoolID: "org", RunnerName: runner, JobID: "job-" + runner, Result: "succeeded"}},
	}
}

func upsertJobs(t *testing.T, store jobindex.Store, patches ...jobindex.Patch) {
	t.Helper()
	if _, err := store.UpsertMany(context.Background(), patches); err != nil {
		t.Fatal(err)
	}
}

func loadJobs(t *testing.T, store jobindex.Store) map[string]jobindex.Record {
	t.Helper()
	catalog, err := store.Load(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	records := make(map[string]jobindex.Record, len(catalog.Records))
	for _, record := range catalog.Records {
		records[record.RunnerName] = record
	}
	return records
}

func indexSize(t *testing.T, stateDirectory string) int64 {
	t.Helper()
	info, err := os.Stat(filepath.Join(stateDirectory, "jobs.json"))
	if err != nil {
		t.Fatal(err)
	}
	return info.Size()
}
