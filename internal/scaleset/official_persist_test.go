package scaleset

import (
	"context"
	"errors"
	"testing"
	"time"

	actionsscale "github.com/actions/scaleset"
)

type failingBatchSink struct{ failingJobEventSink }

func (s failingBatchSink) RecordBatch(context.Context, JobEventBatch) error { return s.err }

func TestOfficialPersistenceFailureNamesTheSinkOperation(t *testing.T) {
	t.Parallel()
	persistErr := errors.New("jobs.json unavailable")
	started := []*actionsscale.JobStarted{{RunnerName: "runner-1", JobMessageBase: actionsscale.JobMessageBase{JobID: "job-1"}}}
	completed := []*actionsscale.JobCompleted{{RunnerID: 2, RunnerName: "runner-2", Result: "succeeded", JobMessageBase: actionsscale.JobMessageBase{JobID: "job-2"}}}
	tests := []struct {
		name      string
		sink      JobEventSink
		started   []*actionsscale.JobStarted
		completed []*actionsscale.JobCompleted
		want      string
	}{
		{"start", failingJobEventSink{err: persistErr}, started, completed, "persist job-started event"},
		{"completion", failingJobEventSink{err: persistErr}, nil, completed, "persist job-completed event"},
		{"batch", failingBatchSink{failingJobEventSink{err: persistErr}}, started, completed, "persist job events"},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			t.Parallel()
			api := newFakeOfficialAPI()
			client, err := NewOfficialClient(OfficialOptions{
				HostID: "melo-desk-001", Version: "test", RequestTimeout: time.Minute,
				Secrets: fakeSecretStore{}, Factory: &fakeOfficialFactory{api: api}, Events: test.sink,
			})
			if err != nil {
				t.Fatal(err)
			}
			identity, err := client.Ensure(t.Context(), testDefinition(), nil)
			if err != nil {
				t.Fatal(err)
			}
			api.session.messages = append(api.session.messages, &actionsscale.RunnerScaleSetMessage{
				MessageID: 1, Statistics: &actionsscale.RunnerScaleSetStatistic{},
				JobStartedMessages: test.started, JobCompletedMessages: test.completed,
			})
			_, err = client.Statistics(t.Context(), identity, 1)
			var typed *Error
			if !errors.As(err, &typed) || typed.Kind != ErrorTransport || typed.Operation != test.want || !errors.Is(err, persistErr) {
				t.Fatalf("error = %#v, want transport failure of %q", err, test.want)
			}
		})
	}
}

func TestOfficialBatchSinkIsNotCalledWithoutIndexableEvents(t *testing.T) {
	t.Parallel()
	api := newFakeOfficialAPI()
	sink := &batchRecordingSink{}
	client, err := NewOfficialClient(OfficialOptions{
		HostID: "melo-desk-001", Version: "test", RequestTimeout: time.Minute,
		Secrets: fakeSecretStore{}, Factory: &fakeOfficialFactory{api: api}, Events: sink,
	})
	if err != nil {
		t.Fatal(err)
	}
	identity, err := client.Ensure(t.Context(), testDefinition(), nil)
	if err != nil {
		t.Fatal(err)
	}
	api.session.messages = append(api.session.messages, &actionsscale.RunnerScaleSetMessage{
		MessageID: 1, Statistics: &actionsscale.RunnerScaleSetStatistic{},
		JobCompletedMessages: []*actionsscale.JobCompleted{{Result: "canceled", JobMessageBase: actionsscale.JobMessageBase{JobID: "job-1"}}},
	})
	if _, err := client.Statistics(t.Context(), identity, 1); err != nil {
		t.Fatal(err)
	}
	if sink.batchCalls != 0 || sink.started != 0 || len(sink.completions) != 0 {
		t.Fatalf("sink called for an anonymous completion: %+v", sink)
	}
}
