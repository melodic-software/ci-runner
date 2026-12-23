package app

import (
	"context"
	"errors"
	"testing"

	"github.com/melodic-software/ci-runner/internal/controller"
	"github.com/melodic-software/ci-runner/internal/model"
)

type recordingRestartReceiptWriter struct {
	receipts          []model.RestartReceipt
	err               error
	appendBeforeError bool
}

func (w *recordingRestartReceiptWriter) SaveRestartReceipt(_ context.Context, receipt model.RestartReceipt) error {
	if w.err != nil && !w.appendBeforeError {
		return w.err
	}
	w.receipts = append(w.receipts, receipt)
	return w.err
}

func TestCompleteControllerShutdownDoesNotAuthorizeVisiblePartialReceipt(t *testing.T) {
	t.Parallel()
	writeFailure := errors.New("directory flush failed after atomic replace")
	writer := &recordingRestartReceiptWriter{err: writeFailure, appendBeforeError: true}
	err := completeControllerShutdown(context.Background(), controllerShutdownCompletion{
		signal:          controller.ShutdownSignal{RequestID: "restart-request-1", Restart: true},
		restartReceipts: writer,
		processID:       4242,
		version:         "1.2.3",
	})
	if !errors.Is(err, writeFailure) || errors.Is(err, ErrControllerRestartRequested) {
		t.Fatalf("error = %v, want ordinary receipt failure without restart sentinel", err)
	}
	if len(writer.receipts) != 1 {
		t.Fatalf("test did not simulate a visible partial receipt: %#v", writer.receipts)
	}
}

func TestCompleteControllerShutdownPersistsExactRestartReceipt(t *testing.T) {
	t.Parallel()
	writer := &recordingRestartReceiptWriter{}
	err := completeControllerShutdown(context.Background(), controllerShutdownCompletion{
		signal:          controller.ShutdownSignal{RequestID: "restart-request-1", Reason: "test restart", Restart: true},
		restartReceipts: writer,
		processID:       4242,
		version:         "1.2.3",
	})
	if !errors.Is(err, ErrControllerRestartRequested) {
		t.Fatalf("error = %v, want restart sentinel", err)
	}
	if len(writer.receipts) != 1 {
		t.Fatalf("receipts = %#v, want one", writer.receipts)
	}
	receipt := writer.receipts[0]
	if receipt.SchemaVersion != 1 || receipt.RequestID != "restart-request-1" ||
		receipt.ProcessID != 4242 || receipt.Version != "1.2.3" || receipt.CompletedAt.IsZero() {
		t.Fatalf("receipt = %#v", receipt)
	}
}

func TestCompleteControllerShutdownDegradedDrainCompletesRestartOnly(t *testing.T) {
	t.Parallel()
	writer := &recordingRestartReceiptWriter{}
	err := completeControllerShutdown(context.Background(), controllerShutdownCompletion{
		shutdownErr:     controller.ErrShutdownDegraded,
		signal:          controller.ShutdownSignal{RequestID: "restart-request-1", Reason: "degraded restart", Restart: true},
		restartReceipts: writer,
		processID:       4242,
		version:         "1.2.3",
	})
	if !errors.Is(err, ErrControllerRestartRequested) {
		t.Fatalf("error = %v, want restart sentinel for a degraded drain under restart", err)
	}
	if len(writer.receipts) != 1 {
		t.Fatalf("receipts = %#v, want one", writer.receipts)
	}
}

func TestCompleteControllerShutdownDegradedDrainFailsClosedWithoutRestart(t *testing.T) {
	t.Parallel()
	writer := &recordingRestartReceiptWriter{}
	err := completeControllerShutdown(context.Background(), controllerShutdownCompletion{
		shutdownErr:     controller.ErrShutdownDegraded,
		signal:          controller.ShutdownSignal{Reason: "stop for update", Restart: false},
		restartReceipts: writer,
		processID:       4242,
		version:         "1.2.3",
	})
	if !errors.Is(err, controller.ErrShutdownDegraded) || errors.Is(err, ErrControllerRestartRequested) {
		t.Fatalf("error = %v, want the degraded drain surfaced, not a safe-stop result", err)
	}
	if len(writer.receipts) != 0 {
		t.Fatalf("receipts = %#v, want none", writer.receipts)
	}
}

func TestCompleteControllerShutdownFailsClosedWithoutReceipt(t *testing.T) {
	t.Parallel()
	shutdownFailure := errors.New("runtime close failed")
	receiptFailure := errors.New("durable write failed")
	tests := map[string]struct {
		shutdownErr error
		signal      controller.ShutdownSignal
		writer      *recordingRestartReceiptWriter
		wantErr     func(error) bool
	}{
		"shutdown failure": {
			shutdownErr: shutdownFailure,
			signal:      controller.ShutdownSignal{RequestID: "restart-request-1", Restart: true},
			writer:      &recordingRestartReceiptWriter{},
			wantErr:     func(err error) bool { return errors.Is(err, shutdownFailure) },
		},
		"receipt failure": {
			signal:  controller.ShutdownSignal{RequestID: "restart-request-1", Restart: true},
			writer:  &recordingRestartReceiptWriter{err: receiptFailure},
			wantErr: func(err error) bool { return errors.Is(err, receiptFailure) },
		},
		"missing request ID": {
			signal: controller.ShutdownSignal{Restart: true},
			writer: &recordingRestartReceiptWriter{},
			wantErr: func(err error) bool {
				return err != nil && err.Error() == "restart completion receipt dependencies are invalid"
			},
		},
		"ordinary stop": {
			signal:  controller.ShutdownSignal{RequestID: "stop-request-1"},
			writer:  &recordingRestartReceiptWriter{},
			wantErr: func(err error) bool { return err == nil },
		},
	}
	for name, test := range tests {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			err := completeControllerShutdown(context.Background(), controllerShutdownCompletion{
				shutdownErr:     test.shutdownErr,
				signal:          test.signal,
				restartReceipts: test.writer,
				processID:       4242,
				version:         "1.2.3",
			})
			if errors.Is(err, ErrControllerRestartRequested) {
				t.Fatalf("ordinary failure produced restart sentinel: %v", err)
			}
			if len(test.writer.receipts) != 0 {
				t.Fatalf("failure produced receipt: %#v", test.writer.receipts)
			}
			if !test.wantErr(err) {
				t.Fatalf("unexpected completion error: %v", err)
			}
		})
	}
}
