package host

import (
	"context"
	"errors"
	"time"

	"github.com/melodic-software/ci-runner/internal/clock"
)

const defaultCPUSampleInterval = 250 * time.Millisecond

type systemTimes struct{ idle, kernel, user uint64 }

type cpuDeltaSampler struct {
	sampleInterval time.Duration
	last           systemTimes
	hasLast        bool
}

func (s *cpuDeltaSampler) sample(ctx context.Context, read func() (systemTimes, error)) (float64, error) {
	current, err := read()
	if err != nil {
		return 0, err
	}
	if s.hasLast {
		if cpu, ok := computeCPUUtilization(s.last, current); ok {
			s.last = current
			return cpu, nil
		}
	}
	interval := s.sampleInterval
	if interval <= 0 {
		interval = defaultCPUSampleInterval
	}
	if err := clock.Sleep(ctx, interval); err != nil {
		return 0, err
	}
	second, err := read()
	if err != nil {
		return 0, err
	}
	cpu, ok := computeCPUUtilization(current, second)
	if !ok {
		return 0, errors.New("GetSystemTimes returned a non-increasing sample")
	}
	s.last = second
	s.hasLast = true
	return cpu, nil
}

func computeCPUUtilization(first, second systemTimes) (float64, bool) {
	if second.kernel < first.kernel || second.user < first.user || second.idle < first.idle {
		return 0, false
	}
	total := (second.kernel - first.kernel) + (second.user - first.user)
	idle := second.idle - first.idle
	if total == 0 || idle > total {
		return 0, false
	}
	return float64(total-idle) * 100 / float64(total), true
}
