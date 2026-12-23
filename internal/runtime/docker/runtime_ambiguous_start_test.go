package docker

import (
	"context"
	"errors"
	"slices"
	"testing"

	"github.com/melodic-software/ci-runner/internal/controller"
)

func TestStartNeverForceRemovesAfterAmbiguousJITDelivery(t *testing.T) {
	t.Parallel()
	for _, test := range []struct {
		name          string
		writeErrorAt  int
		closeWriteErr error
	}{
		{name: "newline-write-returned-bytes-and-error", writeErrorAt: 2},
		{name: "close-write-error-after-complete-line", closeWriteErr: errors.New("close-write response lost")},
	} {
		t.Run(test.name, func(t *testing.T) {
			t.Parallel()
			engine := newFakeEngine()
			engine.attachWriteErrorAt = test.writeErrorAt
			engine.attachCloseWriteErr = test.closeWriteErr
			runtime := newTestRuntime(t, engine, &memoryArtifacts{})
			defer closeRuntime(t, runtime)
			_, err := runtime.Start(context.Background(), testStartRequest())
			if err == nil {
				t.Fatal("expected ambiguous stream error")
			}
			if startError, ok := errors.AsType[*controller.WorkerStartError](err); !ok || !startError.RunnerMayBeActive {
				t.Fatalf("start error = %#v, want a worker start error that says the runner may be active", err)
			}
			if !engine.hasContainer("created-container") || slices.Contains(engine.callsSnapshot(), "remove:created-container") {
				t.Fatalf("ambiguous started container was force-removed: %v", engine.callsSnapshot())
			}
		})
	}
}
