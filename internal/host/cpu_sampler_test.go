package host

import (
	"context"
	"math"
	"testing"
	"time"
)

func scriptedTimes(samples []systemTimes) (read func() (systemTimes, error), reads *int) {
	reads = new(int)
	return func() (systemTimes, error) {
		sample := samples[*reads]
		*reads++
		return sample, nil
	}, reads
}

func TestCPUDeltaSamplerUsesDeltaWithoutBlockingAfterFirstSample(t *testing.T) {
	t.Parallel()
	read, reads := scriptedTimes([]systemTimes{
		{idle: 100, kernel: 200, user: 100},
		{idle: 150, kernel: 250, user: 150},
		{idle: 175, kernel: 300, user: 200},
		{idle: 275, kernel: 350, user: 250},
	})

	sampler := cpuDeltaSampler{sampleInterval: 40 * time.Millisecond}
	first, err := sampler.sample(context.Background(), read)
	if err != nil {
		t.Fatalf("first sample error: %v", err)
	}
	if math.Abs(first-50) > 0.01 {
		t.Fatalf("first cpu = %v, want 50", first)
	}

	start := time.Now()
	second, err := sampler.sample(context.Background(), read)
	elapsed := time.Since(start)
	if err != nil {
		t.Fatalf("second sample error: %v", err)
	}
	if math.Abs(second-75) > 0.01 {
		t.Fatalf("second cpu = %v, want 75", second)
	}
	if elapsed >= 20*time.Millisecond {
		t.Fatalf("second sample slept %s, want instant delta without blocking", elapsed)
	}

	third, err := sampler.sample(context.Background(), read)
	if err != nil {
		t.Fatalf("third sample error: %v", err)
	}
	if math.Abs(third-0) > 0.01 {
		t.Fatalf("third cpu = %v, want 0", third)
	}
	if *reads != 4 {
		t.Fatalf("read count = %d, want 4", *reads)
	}
}

func TestCPUDeltaSamplerFallsBackWhenCounterUnchanged(t *testing.T) {
	t.Parallel()
	read, _ := scriptedTimes([]systemTimes{
		{idle: 100, kernel: 200, user: 100},
		{idle: 150, kernel: 250, user: 150},
		{idle: 150, kernel: 250, user: 150},
		{idle: 170, kernel: 300, user: 200},
	})

	sampler := cpuDeltaSampler{sampleInterval: 5 * time.Millisecond}
	if _, err := sampler.sample(context.Background(), read); err != nil {
		t.Fatal(err)
	}
	got, err := sampler.sample(context.Background(), read)
	if err != nil {
		t.Fatalf("fallback sample error: %v", err)
	}
	if math.Abs(got-80) > 0.01 {
		t.Fatalf("fallback cpu = %v, want 80", got)
	}
}
