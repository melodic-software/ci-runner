package host

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/melodic-software/ci-runner/internal/config"
	"github.com/melodic-software/ci-runner/internal/controller"
)

func TestJSONLogSinkBuffersWritesWithoutSyncPerLine(t *testing.T) {
	t.Parallel()
	directory := filepath.Join(t.TempDir(), "controller")
	sink, err := NewJSONLogSink(directory, config.LogClass{
		MaxFileSize: config.ByteSize(64 << 10),
		Retention:   config.Duration{Duration: 24 * time.Hour},
		TotalCap:    config.ByteSize(128 << 10),
	}, 24*time.Hour, &logACL{})
	if err != nil {
		t.Fatal(err)
	}

	var syncs atomic.Int32
	sink.mu.Lock()
	sink.syncFile = func(file *os.File) error {
		syncs.Add(1)
		return file.Sync()
	}
	sink.mu.Unlock()

	for range 10 {
		if err := sink.Write(context.Background(), controller.LogEvent{
			Code:    "burst-log",
			Message: "buffered diagnostic line",
		}); err != nil {
			t.Fatal(err)
		}
	}
	if got := syncs.Load(); got != 0 {
		t.Fatalf("file.Sync() calls during 10-line burst = %d, want 0 (buffered until rotate/close)", got)
	}
	if err := sink.Close(); err != nil {
		t.Fatal(err)
	}
	if got := syncs.Load(); got != 1 {
		t.Fatalf("file.Sync() calls after Close = %d, want 1", got)
	}
	entries, err := os.ReadDir(directory)
	if err != nil {
		t.Fatal(err)
	}
	if len(entries) != 1 {
		t.Fatalf("log files = %d, want 1", len(entries))
	}
	contents, err := os.ReadFile(filepath.Join(directory, entries[0].Name()))
	if err != nil {
		t.Fatal(err)
	}
	lines := strings.Split(strings.TrimSpace(string(contents)), "\n")
	if len(lines) != 10 {
		t.Fatalf("persisted log lines = %d, want 10", len(lines))
	}
}
