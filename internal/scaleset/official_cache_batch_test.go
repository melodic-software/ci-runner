package scaleset

import (
	"context"
	"sync/atomic"
	"testing"
	"time"

	actionsscale "github.com/actions/scaleset"
)

type countingOfficialAPI struct {
	*fakeOfficialAPI
	groupLookups    atomic.Int32
	scaleSetLookups atomic.Int32
}

func (a *countingOfficialAPI) GetRunnerGroupByName(ctx context.Context, name string) (*actionsscale.RunnerGroup, error) {
	a.groupLookups.Add(1)
	return a.fakeOfficialAPI.GetRunnerGroupByName(ctx, name)
}

func (a *countingOfficialAPI) GetRunnerScaleSetByID(ctx context.Context, id int) (*actionsscale.RunnerScaleSet, error) {
	a.scaleSetLookups.Add(1)
	return a.fakeOfficialAPI.GetRunnerScaleSetByID(ctx, id)
}

func (a *countingOfficialAPI) GetRunnerScaleSet(ctx context.Context, groupID int, name string) (*actionsscale.RunnerScaleSet, error) {
	a.scaleSetLookups.Add(1)
	return a.fakeOfficialAPI.GetRunnerScaleSet(ctx, groupID, name)
}

func TestOfficialEnsureCachesActiveSessionAcrossTicks(t *testing.T) {
	t.Parallel()
	api := &countingOfficialAPI{fakeOfficialAPI: newFakeOfficialAPI()}
	client := newOfficialForTest(t, &fakeOfficialFactory{api: api})
	ctx := context.Background()
	def := testDefinition()

	id, err := client.Ensure(ctx, def, nil)
	if err != nil {
		t.Fatal(err)
	}
	initialGroups := api.groupLookups.Load()
	initialSets := api.scaleSetLookups.Load()

	for range 3 {
		got, err := client.Ensure(ctx, def, &id)
		if err != nil || got != id {
			t.Fatalf("cached Ensure = %+v, %v; want %+v", got, err, id)
		}
	}
	if api.groupLookups.Load() != initialGroups || api.scaleSetLookups.Load() != initialSets {
		t.Fatalf("cached Ensure made extra REST lookups: groups %d->%d, scaleSets %d->%d",
			initialGroups, api.groupLookups.Load(), initialSets, api.scaleSetLookups.Load())
	}

	if _, err := client.Ensure(ctx, def, nil); err != nil {
		t.Fatal(err)
	}
	if api.scaleSetLookups.Load() == initialSets {
		t.Fatal("Ensure with previous=nil did not bypass active session cache")
	}
}

type batchRecordingSink struct {
	recordingJobEventSink
	batchCalls int
	lastBatch  JobEventBatch
}

func (s *batchRecordingSink) RecordBatch(_ context.Context, batch JobEventBatch) error {
	s.batchCalls++
	s.lastBatch = batch
	return nil
}

func TestOfficialStatisticsBatchesJobEvents(t *testing.T) {
	t.Parallel()
	api := newFakeOfficialAPI()
	sink := &batchRecordingSink{}
	client, err := NewOfficialClient(OfficialOptions{
		HostID:         "melo-desk-001",
		Version:        "0.1.0",
		RequestTimeout: time.Second,
		Secrets:        fakeSecretStore{},
		Events:         sink,
		Factory:        &fakeOfficialFactory{api: api},
	})
	if err != nil {
		t.Fatal(err)
	}
	id, err := client.Ensure(context.Background(), testDefinition(), nil)
	if err != nil {
		t.Fatal(err)
	}
	assignedAt := time.Date(2026, 12, 20, 1, 0, 0, 0, time.UTC)
	api.session.messages = append(api.session.messages, &actionsscale.RunnerScaleSetMessage{
		MessageID:  99,
		Statistics: &actionsscale.RunnerScaleSetStatistic{TotalAssignedJobs: 2},
		JobStartedMessages: []*actionsscale.JobStarted{
			{JobMessageBase: actionsscale.JobMessageBase{JobID: "job-1", RunnerAssignTime: assignedAt}, RunnerName: "runner-1"},
			{JobMessageBase: actionsscale.JobMessageBase{JobID: "job-2", RunnerAssignTime: assignedAt}, RunnerName: "runner-2"},
		},
		JobCompletedMessages: []*actionsscale.JobCompleted{
			{JobMessageBase: actionsscale.JobMessageBase{JobID: "job-3", RunnerAssignTime: assignedAt}, RunnerID: 3, RunnerName: "runner-3", Result: "succeeded"},
			{JobMessageBase: actionsscale.JobMessageBase{JobID: "job-4", RunnerAssignTime: assignedAt}, RunnerID: 4, RunnerName: "runner-4", Result: "failed"},
		},
	})

	if _, err := client.Statistics(context.Background(), id, 2); err != nil {
		t.Fatal(err)
	}
	if sink.batchCalls != 1 {
		t.Fatalf("RecordBatch calls = %d, want 1 (started=%d completed=%d)", sink.batchCalls, sink.started, len(sink.completions))
	}
	if len(sink.lastBatch.Started) != 2 || len(sink.lastBatch.Completed) != 2 {
		t.Fatalf("recorded batch = %+v, want 2 started and 2 completed", sink.lastBatch)
	}
	if sink.started != 0 || len(sink.completions) != 0 {
		t.Fatalf("per-event sink methods called alongside RecordBatch: started=%d completed=%d", sink.started, len(sink.completions))
	}
}
