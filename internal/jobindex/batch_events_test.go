package jobindex

import (
	"context"
	"testing"
	"time"

	"github.com/melodic-software/ci-runner/internal/scaleset"
)

type countingStore struct {
	Store
	upsertCalls     int
	upsertManyCalls int
	lastPatches     []Patch
}

func (s *countingStore) Load(context.Context) (Catalog, error) {
	return Catalog{}, nil
}

func (s *countingStore) ActiveJob(context.Context, string, string) (string, bool, error) {
	return "", false, nil
}

func (s *countingStore) FindByJobID(context.Context, string) (Record, error) {
	return Record{}, ErrNotFound
}

func (s *countingStore) Upsert(_ context.Context, patch Patch) (Record, error) {
	s.upsertCalls++
	return Record{PoolID: patch.PoolID, RunnerName: patch.RunnerName, JobID: patch.JobID}, nil
}

func (s *countingStore) UpsertMany(_ context.Context, patches []Patch) ([]Record, error) {
	s.upsertManyCalls++
	s.lastPatches = append([]Patch(nil), patches...)
	records := make([]Record, len(patches))
	for i, p := range patches {
		records[i] = Record{PoolID: p.PoolID, RunnerName: p.RunnerName, JobID: p.JobID}
	}
	return records, nil
}

func TestEventSinkRecordBatchUsesSingleUpsertMany(t *testing.T) {
	t.Parallel()
	now := time.Date(2026, 12, 20, 2, 0, 0, 0, time.UTC)
	store := &countingStore{}
	sink := EventSink{Store: store, Now: func() time.Time { return now }}

	var batchSink scaleset.BatchJobEventSink = sink
	err := batchSink.RecordBatch(context.Background(), scaleset.JobEventBatch{
		Started: []scaleset.JobStart{
			{PoolID: "org", RunnerName: "runner-1", JobID: "job-1", RunnerAssignedAt: now.Add(-time.Second)},
			{PoolID: "org", RunnerName: "runner-2", JobID: "job-2", RunnerAssignedAt: now.Add(-time.Second)},
		},
		Completed: []scaleset.JobCompletion{
			{PoolID: "org", RunnerName: "runner-3", JobID: "job-3", Result: "succeeded", RunnerAssignedAt: now.Add(-time.Minute)},
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	if store.upsertManyCalls != 1 || store.upsertCalls != 0 {
		t.Fatalf("store calls: UpsertMany=%d Upsert=%d, want 1 and 0", store.upsertManyCalls, store.upsertCalls)
	}
	if len(store.lastPatches) != 3 {
		t.Fatalf("patches = %d, want 3", len(store.lastPatches))
	}
}
