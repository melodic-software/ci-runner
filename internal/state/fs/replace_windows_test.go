//go:build windows

package statefs

import (
	"fmt"
	"os"
	"path/filepath"
	"testing"
	"time"

	"golang.org/x/sys/windows"
)

func TestIsTransientReplaceError(t *testing.T) {
	t.Parallel()
	if !isTransientReplaceError(windows.ERROR_ACCESS_DENIED) {
		t.Fatal("ERROR_ACCESS_DENIED must be treated as transient")
	}
	if !isTransientReplaceError(windows.ERROR_SHARING_VIOLATION) {
		t.Fatal("ERROR_SHARING_VIOLATION must be treated as transient")
	}
	if !isTransientReplaceError(windows.ERROR_LOCK_VIOLATION) {
		t.Fatal("ERROR_LOCK_VIOLATION must be treated as transient")
	}
	if !isTransientReplaceError(fmt.Errorf("wrapped: %w", windows.ERROR_ACCESS_DENIED)) {
		t.Fatal("wrapped ERROR_ACCESS_DENIED must be treated as transient")
	}
	if isTransientReplaceError(windows.ERROR_FILE_NOT_FOUND) {
		t.Fatal("ERROR_FILE_NOT_FOUND must not be treated as transient")
	}
	if isTransientReplaceError(nil) {
		t.Fatal("nil must not be treated as transient")
	}
}

func TestAtomicReplaceRetriesWhileTargetIsHeldOpen(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	target := filepath.Join(dir, "jobs.json")
	source := filepath.Join(dir, "jobs.json.tmp")
	if err := os.WriteFile(target, []byte("old\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(source, []byte("new\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	release, err := blockObservedOpen(target)
	if err != nil {
		t.Fatal(err)
	}
	released := make(chan struct{})
	go func() {
		defer close(released)
		time.Sleep(30 * time.Millisecond)
		release()
	}()
	defer func() { <-released }()

	if err := atomicReplace(source, target); err != nil {
		t.Fatalf("atomicReplace failed while target handle was briefly open: %v", err)
	}
	got, err := os.ReadFile(target)
	if err != nil {
		t.Fatal(err)
	}
	if string(got) != "new\n" {
		t.Fatalf("target contents = %q, want %q", got, "new\n")
	}
}
