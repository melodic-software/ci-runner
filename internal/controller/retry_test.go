package controller

import (
	"context"
	"errors"
	"math"
	"testing"
	"testing/synctest"
	"time"

	"github.com/melodic-software/ci-runner/internal/scaleset"
)

func TestRetryUsesExponentialBackoffAndJitterHook(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		policy := BackoffPolicy{
			Initial:     time.Second,
			Maximum:     10 * time.Second,
			Multiplier:  2,
			JitterRatio: .2,
			MaxAttempts: 4,
			Jitter:      func(base time.Duration, _ float64) time.Duration { return base },
		}
		start := time.Now()
		var attemptAt []time.Duration
		value, err := RetryValue(context.Background(), policy, func(error) bool { return true }, func(context.Context) (string, error) {
			attemptAt = append(attemptAt, time.Since(start))
			if len(attemptAt) < 4 {
				return "", errors.New("transient")
			}
			return "ok", nil
		})
		if err != nil || value != "ok" {
			t.Fatalf("value=%q error=%v", value, err)
		}
		want := []time.Duration{0, time.Second, 3 * time.Second, 7 * time.Second}
		if len(attemptAt) != len(want) {
			t.Fatalf("attempts = %d, want %d (offsets %v)", len(attemptAt), len(want), attemptAt)
		}
		for i := range want {
			if attemptAt[i] != want[i] {
				t.Fatalf("attempt[%d] ran at +%s, want +%s (offsets %v)", i, attemptAt[i], want[i], attemptAt)
			}
		}
	})
}

func TestRetryHonorsServerRetryAfter(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		policy := BackoffPolicy{Initial: time.Second, Maximum: time.Minute, Multiplier: 2, MaxAttempts: 2}
		attempt := 0
		start := time.Now()
		_, err := RetryValue(context.Background(), policy, scaleset.Retryable, func(context.Context) (struct{}, error) {
			attempt++
			return struct{}{}, &scaleset.Error{Kind: scaleset.ErrorRateLimited, RetryAfterSeconds: 30}
		})
		if err == nil || attempt != 2 {
			t.Fatalf("attempt=%d error=%v", attempt, err)
		}
		if elapsed := time.Since(start); elapsed != 30*time.Second {
			t.Fatalf("waited %s between attempts, want server Retry-After 30s", elapsed)
		}
	})
}

func TestRetryStopsOnCancellation(t *testing.T) {
	t.Parallel()
	ctx, cancel := context.WithCancel(context.Background())
	policy := BackoffPolicy{Initial: time.Second, Maximum: time.Second, Multiplier: 1, MaxAttempts: 4}
	isRetryable := func(error) bool { return true }
	_, err := RetryValue(ctx, policy, isRetryable, func(context.Context) (int, error) {
		cancel()
		return 0, errors.New("retry")
	})
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("error = %v, want context.Canceled", err)
	}
}

func TestRetryAfterCannotExceedConfiguredMaximum(t *testing.T) {
	t.Parallel()
	policy := BackoffPolicy{Initial: time.Second, Maximum: 45 * time.Second, Multiplier: 2, MaxAttempts: 2}
	delay := policy.delay(1, &scaleset.Error{Kind: scaleset.ErrorRateLimited, RetryAfterSeconds: int(^uint(0) >> 1)})
	if delay != policy.Maximum {
		t.Fatalf("delay = %s, want configured maximum %s", delay, policy.Maximum)
	}
}

func TestCryptoJitterSaturatesForHugeBase(t *testing.T) {
	t.Parallel()
	for range 64 {
		if got := cryptoJitter(math.MaxInt64, 0.5); got < math.MaxInt64/4 {
			t.Fatalf("jittered delay = %s, want at least half the base", got)
		}
	}
}

func TestBackoffDelaySaturatesForHugeMaximum(t *testing.T) {
	t.Parallel()
	for _, initial := range []time.Duration{time.Second, 1_000_000 * time.Hour, math.MaxInt64} {
		policy := BackoffPolicy{Initial: initial, Maximum: math.MaxInt64, Multiplier: 2, MaxAttempts: 100}
		if got := policy.delay(100, nil); got != policy.Maximum {
			t.Errorf("initial %s: delay = %s, want the configured maximum", initial, got)
		}
		policy.Jitter, policy.JitterRatio = cryptoJitter, 0.2
		if got := policy.delay(100, nil); got < policy.Maximum/2 {
			t.Errorf("initial %s: jittered delay = %s, want at least half the maximum", initial, got)
		}
	}
	policy := BackoffPolicy{Initial: math.MaxInt64, Maximum: math.MaxInt64, Multiplier: 1, MaxAttempts: 2}
	if got := policy.delay(1, nil); got != policy.Maximum {
		t.Errorf("first delay = %s, want the configured maximum", got)
	}
}
