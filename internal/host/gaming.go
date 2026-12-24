package host

import (
	"context"
	"errors"
	"fmt"
	"time"
)

var ErrProbeTimedOut = errors.New("host probe did not complete within its deadline")

type GamingManager struct {
	Desktop             DesktopProcess
	Docker              DockerInspector
	WSL                 WSLManager
	ProbeTimeout        time.Duration
	DesktopProbeTimeout time.Duration
}

func (m GamingManager) desktopBudget() time.Duration {
	if m.DesktopProbeTimeout > 0 {
		return m.DesktopProbeTimeout
	}
	return m.ProbeTimeout
}

func probeWithin[T any](ctx context.Context, budget time.Duration, probe func(context.Context) (T, error)) (T, error) {
	probeContext, cancel := budgeted(ctx, budget)
	defer cancel()
	return probe(probeContext)
}

func budgeted(ctx context.Context, budget time.Duration) (context.Context, context.CancelFunc) {
	if budget <= 0 {
		return context.WithCancel(ctx)
	}
	return context.WithTimeoutCause(ctx, budget, ErrProbeTimedOut)
}

func (m GamingManager) Inventory(ctx context.Context) GamingInventory {
	var inventory GamingInventory

	status, err := probeWithin(ctx, m.desktopBudget(), m.Desktop.Status)
	if err != nil {
		inventory.DesktopStatus = DesktopStatusUnknown
		inventory.Problems = append(inventory.Problems, fmt.Sprintf("Docker Desktop status: %v", err))
	} else {
		inventory.DesktopStatus = status
	}

	reachable, err := probeWithin(ctx, m.ProbeTimeout, m.Docker.EngineReachable)
	if err != nil {
		inventory.Problems = append(inventory.Problems, fmt.Sprintf("Docker engine status: %v", err))
	} else {
		inventory.DockerReachable = reachable
	}
	if reachable {
		containers, containerErr := probeWithin(ctx, m.ProbeTimeout, m.Docker.Containers)
		if containerErr != nil {
			inventory.Problems = append(inventory.Problems, fmt.Sprintf("Docker container inventory: %v", containerErr))
		} else {
			for _, container := range containers {
				if container.Managed {
					inventory.CIContainers = append(inventory.CIContainers, container)
				} else {
					inventory.NonCIContainers = append(inventory.NonCIContainers, container)
				}
			}
		}
	}

	distributions, err := probeWithin(ctx, m.ProbeTimeout, m.WSL.Running)
	if err != nil {
		inventory.Problems = append(inventory.Problems, fmt.Sprintf("WSL inventory: %v", err))
	} else {
		inventory.RunningDistributions = distributions
	}

	return inventory
}

func (m GamingManager) StopAll(ctx context.Context) error {
	var failures []error
	if err := m.Desktop.Stop(ctx); err != nil {
		failures = append(failures, fmt.Errorf("stop Docker Desktop: %w", err))
	}
	if err := m.WSL.Shutdown(ctx); err != nil {
		failures = append(failures, fmt.Errorf("shut down WSL: %w", err))
	}
	return errors.Join(failures...)
}

func (m GamingManager) Verify(ctx context.Context) (GamingVerification, error) {
	var verification GamingVerification
	var failures []error

	status, err := probeWithin(ctx, m.desktopBudget(), m.Desktop.Status)
	if err != nil {
		verification.DesktopUnverified = true
		failures = append(failures, fmt.Errorf("query Docker Desktop status: %w", err))
	} else {
		verification.DesktopStopped = status == DesktopStatusStopped
		if !verification.DesktopStopped {
			failures = append(failures, fmt.Errorf("unexpected Docker Desktop status %s", status))
		}
	}

	reachable, err := probeWithin(ctx, m.ProbeTimeout, m.Docker.EngineReachable)
	if err != nil {
		verification.DockerUnverified = true
		failures = append(failures, fmt.Errorf("query Docker engine status: %w", err))
	} else {
		verification.DockerUnreachable = !reachable
		if reachable {
			failures = append(failures, errors.New("docker engine is still reachable"))
		}
	}

	distributions, err := probeWithin(ctx, m.ProbeTimeout, m.WSL.Running)
	if err != nil {
		verification.WSLUnverified = true
		failures = append(failures, fmt.Errorf("WSL inventory: %w", err))
	} else {
		verification.RunningDistributions = distributions
		verification.NoRunningWSL = len(distributions) == 0
		if !verification.NoRunningWSL {
			failures = append(failures, fmt.Errorf("WSL distributions are still running: %v", distributions))
		}
	}

	return verification, errors.Join(failures...)
}
