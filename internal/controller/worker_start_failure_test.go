package controller

import (
	"context"
	"errors"
	"testing"

	"github.com/melodic-software/ci-runner/internal/model"
)

func TestPreStartFailureDeregistersJITButAmbiguousStartDoesNot(t *testing.T) {
	t.Parallel()
	for _, test := range []struct {
		name       string
		startError error
		wantRemove bool
	}{
		{name: "pre-start", startError: &WorkerStartError{Err: errors.New("create failed")}, wantRemove: true},
		{name: "ambiguous-after-start", startError: &WorkerStartError{Err: errors.New("stream response lost"), RunnerMayBeActive: true}, wantRemove: false},
		{name: "untyped", startError: errors.New("runtime failed"), wantRemove: false},
	} {
		t.Run(test.name, func(t *testing.T) {
			t.Parallel()
			harness := newHarness(t, model.ModeEnabled)
			harness.runtime.startErr = test.startError
			if _, err := harness.controller.Step(context.Background()); err == nil {
				t.Fatal("expected worker start failure")
			}
			if removed := harness.countCalls("remove-runner") != 0; removed != test.wantRemove {
				t.Fatalf("runner removed=%t, want %t; calls=%#v", removed, test.wantRemove, harness.scaleSets.SnapshotCalls())
			}
		})
	}
}
