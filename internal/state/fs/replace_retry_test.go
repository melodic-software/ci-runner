package statefs

import (
	"errors"
	"slices"
	"testing"
	"time"
)

func runReplaceRetry(schedule []time.Duration, transient error, replace func(attempt int) error) (attempts int, sleeps []time.Duration, err error) {
	err = retryTransientReplace(
		func() error {
			attempts++
			return replace(attempts)
		},
		func(err error) bool { return errors.Is(err, transient) },
		func(d time.Duration) { sleeps = append(sleeps, d) },
		schedule,
	)
	return attempts, sleeps, err
}

func TestRetryTransientReplaceDoesNotSleepWhenFirstAttemptSucceeds(t *testing.T) {
	t.Parallel()
	attempts, sleeps, err := runReplaceRetry([]time.Duration{time.Millisecond, 2 * time.Millisecond}, nil, func(int) error { return nil })
	if err != nil {
		t.Fatalf("retryTransientReplace = %v, want nil", err)
	}
	if attempts != 1 {
		t.Fatalf("attempts = %d, want 1", attempts)
	}
	if len(sleeps) != 0 {
		t.Fatalf("sleeps = %v, want none", sleeps)
	}
}

func TestRetryTransientReplaceSucceedsAfterTransientErrors(t *testing.T) {
	t.Parallel()
	transient := errors.New("sharing violation")
	schedule := []time.Duration{10 * time.Millisecond, 20 * time.Millisecond, 40 * time.Millisecond}
	attempts, sleeps, err := runReplaceRetry(schedule, transient, func(attempt int) error {
		if attempt < 3 {
			return transient
		}
		return nil
	})
	if err != nil {
		t.Fatalf("retryTransientReplace = %v, want nil", err)
	}
	if attempts != 3 {
		t.Fatalf("attempts = %d, want 3", attempts)
	}
	wantSleeps := schedule[:2]
	if !slices.Equal(sleeps, wantSleeps) {
		t.Fatalf("sleeps = %v, want %v", sleeps, wantSleeps)
	}
}

func TestRetryTransientReplaceStopsImmediatelyOnPermanentError(t *testing.T) {
	t.Parallel()
	permanent := errors.New("path not found")
	attempts, sleeps, err := runReplaceRetry([]time.Duration{10 * time.Millisecond, 20 * time.Millisecond}, nil, func(int) error { return permanent })
	if !errors.Is(err, permanent) {
		t.Fatalf("retryTransientReplace = %v, want %v", err, permanent)
	}
	if attempts != 1 {
		t.Fatalf("attempts = %d, want 1", attempts)
	}
	if len(sleeps) != 0 {
		t.Fatalf("sleeps = %v, want none", sleeps)
	}
}

func TestRetryTransientReplaceReturnsFinalErrorWhenExhausted(t *testing.T) {
	t.Parallel()
	transient := errors.New("access denied")
	schedule := []time.Duration{10 * time.Millisecond, 20 * time.Millisecond}
	attempts, sleeps, err := runReplaceRetry(schedule, transient, func(int) error { return transient })
	if !errors.Is(err, transient) {
		t.Fatalf("retryTransientReplace = %v, want %v", err, transient)
	}
	if attempts != len(schedule)+1 {
		t.Fatalf("attempts = %d, want %d", attempts, len(schedule)+1)
	}
	if !slices.Equal(sleeps, schedule) {
		t.Fatalf("sleeps = %v, want %v", sleeps, schedule)
	}
}
