package statefs

import (
	"errors"
	"slices"
	"testing"
	"time"
)

func TestRetryTransientReplaceDoesNotSleepWhenFirstAttemptSucceeds(t *testing.T) {
	t.Parallel()
	attempts := 0
	var sleeps []time.Duration
	err := retryTransientReplace(
		func() error {
			attempts++
			return nil
		},
		func(error) bool { return true },
		func(d time.Duration) { sleeps = append(sleeps, d) },
		[]time.Duration{time.Millisecond, 2 * time.Millisecond},
	)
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
	attempts := 0
	var sleeps []time.Duration
	schedule := []time.Duration{10 * time.Millisecond, 20 * time.Millisecond, 40 * time.Millisecond}
	err := retryTransientReplace(
		func() error {
			attempts++
			if attempts < 3 {
				return transient
			}
			return nil
		},
		func(err error) bool { return errors.Is(err, transient) },
		func(d time.Duration) { sleeps = append(sleeps, d) },
		schedule,
	)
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
	attempts := 0
	var sleeps []time.Duration
	err := retryTransientReplace(
		func() error {
			attempts++
			return permanent
		},
		func(error) bool { return false },
		func(d time.Duration) { sleeps = append(sleeps, d) },
		[]time.Duration{10 * time.Millisecond, 20 * time.Millisecond},
	)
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
	attempts := 0
	var sleeps []time.Duration
	schedule := []time.Duration{10 * time.Millisecond, 20 * time.Millisecond}
	err := retryTransientReplace(
		func() error {
			attempts++
			return transient
		},
		func(err error) bool { return errors.Is(err, transient) },
		func(d time.Duration) { sleeps = append(sleeps, d) },
		schedule,
	)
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
