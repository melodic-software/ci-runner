package host

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/melodic-software/ci-runner/internal/config"
	"github.com/melodic-software/ci-runner/internal/controller"
)

type logACL struct{ paths []string }

func (a *logACL) Harden(path string) error {
	a.paths = append(a.paths, path)
	return nil
}

var errDiskFull = errors.New("disk full")

type failingWriter struct{}

func (failingWriter) Write([]byte) (int, error) { return 0, errDiskFull }

// partialWriter accepts half of each write into the real file, then fails.
type partialWriter struct{ file *os.File }

func (w partialWriter) Write(p []byte) (int, error) {
	written, err := w.file.Write(p[:len(p)/2])
	if err != nil {
		return written, err
	}
	return written, errDiskFull
}

func newTestLogSink(t *testing.T, maxFileSize, totalCap config.ByteSize) (directory string, sink *JSONLogSink) {
	t.Helper()
	directory = filepath.Join(t.TempDir(), "controller")
	sink, err := NewJSONLogSink(directory, config.LogClass{
		MaxFileSize: maxFileSize, Retention: config.Duration{Duration: 24 * time.Hour}, TotalCap: totalCap,
	}, 24*time.Hour, &logACL{})
	if err != nil {
		t.Fatal(err)
	}
	return directory, sink
}

func readLogs(t *testing.T, directory string) (contents string, files int) {
	t.Helper()
	entries, err := os.ReadDir(directory)
	if err != nil {
		t.Fatal(err)
	}
	var combined strings.Builder
	for _, entry := range entries {
		contents, err := os.ReadFile(filepath.Join(directory, entry.Name()))
		if err != nil {
			t.Fatal(err)
		}
		combined.Write(contents)
	}
	return combined.String(), len(entries)
}

func TestJSONLogSinkRotatesRetainsAndRedacts(t *testing.T) {
	directory := filepath.Join(t.TempDir(), "controller")
	if err := os.MkdirAll(directory, 0o700); err != nil {
		t.Fatal(err)
	}
	old := filepath.Join(directory, "controller-20000101T000000.000000000Z.jsonl")
	if err := os.WriteFile(old, []byte("old\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	oldTime := time.Date(2000, 1, 1, 0, 0, 0, 0, time.UTC)
	if err := os.Chtimes(old, oldTime, oldTime); err != nil {
		t.Fatal(err)
	}
	acl := &logACL{}
	now := time.Date(2026, 7, 10, 1, 2, 3, 0, time.UTC)
	sink, err := NewJSONLogSink(directory, config.LogClass{
		MaxFileSize: config.ByteSize(220), Retention: config.Duration{Duration: 14 * 24 * time.Hour}, TotalCap: config.ByteSize(1024),
	}, 24*time.Hour, acl)
	if err != nil {
		t.Fatal(err)
	}
	sink.now = func() time.Time { return now }
	secretMessage := "authorization=Bearer abcdef token=ghs_abcdefghijklmnopqrstuvwxyz012345 ACTIONS_RUNNER_INPUT_JITCONFIG=c2VjcmV0aml0 -----BEGIN PRIVATE KEY-----\nabc\n-----END PRIVATE KEY----- eyJabcdefghijk.abcdefghijkl.abcdefghijkl"
	for range 4 {
		if err := sink.Write(context.Background(), controller.LogEvent{Code: "test", Message: secretMessage}); err != nil {
			t.Fatal(err)
		}
		now = now.Add(time.Nanosecond)
	}
	if err := sink.Close(); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(old); !os.IsNotExist(err) {
		t.Fatalf("expired log was not removed: %v", err)
	}
	combined, files := readLogs(t, directory)
	if files < 2 {
		t.Fatalf("expected size rotation, found %d file(s)", files)
	}
	for _, forbidden := range []string{"ghs_abcdefghijklmnopqrstuvwxyz", "BEGIN PRIVATE KEY", "eyJabcdefghijk", "Bearer abcdef", "c2VjcmV0aml0"} {
		if strings.Contains(combined, forbidden) {
			t.Fatalf("structured logs contain secret fragment %q: %s", forbidden, combined)
		}
	}
	if len(acl.paths) < 2 {
		t.Fatalf("expected directory and file ACL hardening: %#v", acl.paths)
	}
}

func TestJSONLogSinkEmitsAndRedactsCause(t *testing.T) {
	directory, sink := newTestLogSink(t, 4096, 8192)
	if err := sink.Write(context.Background(), controller.LogEvent{
		Code:    "scale-set-statistics-error",
		Message: "scale-set poll failed (forbidden, HTTP 403)",
		Cause:   `github_request_id="req-visible" token=ghs_abcdefghijklmnopqrstuvwxyz012345`,
	}); err != nil {
		t.Fatal(err)
	}
	if err := sink.Close(); err != nil {
		t.Fatal(err)
	}
	combined, _ := readLogs(t, directory)
	if !strings.Contains(combined, `"cause"`) || !strings.Contains(combined, "req-visible") {
		t.Fatalf("underlying cause was not emitted to the structured log: %s", combined)
	}
	if strings.Contains(combined, "ghs_abcdefghijklmnopqrstuvwxyz") {
		t.Fatalf("cause field bypassed secret redaction: %s", combined)
	}
}

func TestJSONLogSinkEmitsResourceGateFields(t *testing.T) {
	directory, sink := newTestLogSink(t, 4096, 8192)
	cpu := 91.5
	if err := sink.Write(context.Background(), controller.LogEvent{
		Code: "resource-gate-blocked", Message: "resource gate blocked new listener capacity; jobs already assigned are still started",
		ResourceGate: &controller.ResourceGateLogFields{Reason: "cpu", CPUPercent: &cpu, CPUBlockPercent: 75, TotalMemoryBytes: 64 << 30},
	}); err != nil {
		t.Fatal(err)
	}
	if err := sink.Write(context.Background(), controller.LogEvent{Code: "plain", Message: "no gate fields"}); err != nil {
		t.Fatal(err)
	}
	if err := sink.Close(); err != nil {
		t.Fatal(err)
	}
	contents, _ := readLogs(t, directory)
	lines := strings.Split(strings.TrimSpace(contents), "\n")
	if len(lines) != 2 {
		t.Fatalf("log lines = %d, want 2: %s", len(lines), contents)
	}
	for _, want := range []string{`"resourceGate":{`, `"reason":"cpu"`, `"cpuPercent":91.5`, `"cpuBlockPercent":75`} {
		if !strings.Contains(lines[0], want) {
			t.Fatalf("gate line lacks %s: %s", want, lines[0])
		}
	}
	if strings.Contains(lines[1], "resourceGate") {
		t.Fatalf("event without gate fields emitted resourceGate: %s", lines[1])
	}
}

func TestJSONLogSinkWritesAfterContextCancellation(t *testing.T) {
	directory, sink := newTestLogSink(t, 1024, 1024)

	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if err := sink.Write(ctx, controller.LogEvent{Code: "canceled-operation", Message: "diagnostic survived cancellation", Source: "resources"}); err != nil {
		t.Fatalf("write with canceled context: %v", err)
	}
	if err := sink.Close(); err != nil {
		t.Fatal(err)
	}
	contents, files := readLogs(t, directory)
	if files != 1 {
		t.Fatalf("log files = %d, want 1", files)
	}
	if !strings.Contains(contents, `"code":"canceled-operation"`) {
		t.Fatalf("cancellation diagnostic was not written: %s", contents)
	}
	if !strings.Contains(contents, `"source":"resources"`) {
		t.Fatalf("structured observation source was not written: %s", contents)
	}
}

func TestJSONLogSinkBoundsCanceledPathWhenFileWorkerStalls(t *testing.T) {
	_, sink := newTestLogSink(t, 1024, 1024)
	sink.writeTimeout = 25 * time.Millisecond

	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	sink.mu.Lock()
	started := time.Now()
	err := sink.Write(ctx, controller.LogEvent{Code: "stalled-cancellation-diagnostic"})
	elapsed := time.Since(started)
	sink.mu.Unlock()

	if !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("stalled write error = %v, want deadline exceeded", err)
	}
	if elapsed > 250*time.Millisecond {
		t.Fatalf("stalled cancellation-path write took %s, want a bounded return", elapsed)
	}
	if err := sink.Close(); err != nil {
		t.Fatal(err)
	}
}

func TestJSONLogSinkCloseRemainsBoundedWhenFileWorkerNeverRecovers(t *testing.T) {
	_, sink := newTestLogSink(t, 1024, 1024)
	sink.writeTimeout = 10 * time.Millisecond
	sink.closeTimeout = 10 * time.Millisecond

	sink.mu.Lock()
	if err := sink.Write(context.Background(), controller.LogEvent{Code: "permanent-stall"}); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("stalled write error = %v, want deadline exceeded", err)
	}
	started := time.Now()
	err := sink.Close()
	if !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("stalled close error = %v, want deadline exceeded", err)
	}
	if elapsed := time.Since(started); elapsed > 250*time.Millisecond {
		t.Fatalf("stalled close took %s, want a bounded return", elapsed)
	}
	if health := sink.Health(); health.WriteTimeouts != 1 || health.CloseTimeouts != 1 {
		t.Fatalf("sink health = %#v, want one write and close timeout", health)
	}
}

func TestJSONLogSinkCloseDrainsAcceptedWrites(t *testing.T) {
	directory, sink := newTestLogSink(t, 4096, 4096)

	for _, code := range []string{"first", "second", "third"} {
		if err := sink.Write(context.Background(), controller.LogEvent{Code: code}); err != nil {
			t.Fatalf("write %q: %v", code, err)
		}
	}
	if err := sink.Close(); err != nil {
		t.Fatal(err)
	}
	text, files := readLogs(t, directory)
	if files != 1 {
		t.Fatalf("log files = %d, want 1", files)
	}
	first, second, third := strings.Index(text, `"code":"first"`), strings.Index(text, `"code":"second"`), strings.Index(text, `"code":"third"`)
	if first < 0 || second <= first || third <= second {
		t.Fatalf("accepted events were not drained in FIFO order: %s", text)
	}
}

func TestJSONLogSinkReportsAFailedFlushAndRecovers(t *testing.T) {
	directory, sink := newTestLogSink(t, 4096, 8192)
	if err := sink.Write(context.Background(), controller.LogEvent{Code: "before"}); err != nil {
		t.Fatal(err)
	}
	sink.mu.Lock()
	sink.writer.Reset(failingWriter{})
	sink.mu.Unlock()
	if err := sink.Write(context.Background(), controller.LogEvent{Code: "lost"}); !errors.Is(err, errDiskFull) {
		t.Fatalf("write during a full disk = %v, want %v", err, errDiskFull)
	}
	if err := sink.Write(context.Background(), controller.LogEvent{Code: "after"}); err != nil {
		t.Fatalf("write after the disk recovered: %v", err)
	}
	if err := sink.Close(); err != nil {
		t.Fatal(err)
	}
	logs, err := filepath.Glob(filepath.Join(directory, "*.jsonl"))
	if err != nil || len(logs) != 1 {
		t.Fatalf("log files = %v, error = %v, want one", logs, err)
	}
	contents, err := os.ReadFile(logs[0])
	if err != nil {
		t.Fatal(err)
	}
	if lines := strings.Split(strings.TrimSpace(string(contents)), "\n"); len(lines) != 2 || !strings.Contains(lines[1], `"code":"after"`) {
		t.Fatalf("recovered log = %s, want the events before and after the failure", contents)
	}
}

func TestJSONLogSinkRotatesAfterAPartialFlush(t *testing.T) {
	directory, sink := newTestLogSink(t, 4096, 8192)
	if err := sink.Write(context.Background(), controller.LogEvent{Code: "before"}); err != nil {
		t.Fatal(err)
	}
	sink.mu.Lock()
	sink.writer.Reset(partialWriter{file: sink.file})
	sink.mu.Unlock()
	if err := sink.Write(context.Background(), controller.LogEvent{Code: "torn"}); !errors.Is(err, errDiskFull) {
		t.Fatalf("write during a full disk = %v, want %v", err, errDiskFull)
	}
	if err := sink.Write(context.Background(), controller.LogEvent{Code: "after"}); err != nil {
		t.Fatalf("write after the disk recovered: %v", err)
	}
	if err := sink.Close(); err != nil {
		t.Fatal(err)
	}
	logs, err := filepath.Glob(filepath.Join(directory, "*.jsonl"))
	if err != nil || len(logs) != 2 {
		t.Fatalf("log files = %v, error = %v, want two", logs, err)
	}
	recovered := 0
	for _, path := range logs {
		contents, err := os.ReadFile(path)
		if err != nil {
			t.Fatal(err)
		}
		for line := range strings.SplitSeq(string(contents), "\n") {
			if strings.Contains(line, `"code":"after"`) {
				if !json.Valid([]byte(line)) {
					t.Fatalf("event after recovery is corrupted: %s", line)
				}
				recovered++
			}
		}
	}
	if recovered != 1 {
		t.Fatalf("recovered events = %d, want 1", recovered)
	}
}

func TestJSONLogSinkHealthReportsQueueTimeoutWithoutBlocking(t *testing.T) {
	_, sink := newTestLogSink(t, 1024, 1024)
	sink.writeTimeout = 2 * time.Millisecond
	sink.closeTimeout = 2 * time.Millisecond
	sink.mu.Lock()

	for range structuredLogQueueCapacity + 1 {
		_ = sink.Write(context.Background(), controller.LogEvent{Code: "fill-queue"})
	}
	if err := sink.Write(context.Background(), controller.LogEvent{Code: "queue-overflow"}); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("full-queue write error = %v, want deadline exceeded", err)
	}
	if health := sink.Health(); health.QueueTimeouts != 1 || health.WriteTimeouts != structuredLogQueueCapacity+1 {
		t.Fatalf("sink health = %#v, want one queue timeout and %d write timeouts", health, structuredLogQueueCapacity+1)
	}
	_ = sink.Close()
}
