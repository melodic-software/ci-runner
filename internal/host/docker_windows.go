//go:build windows

package host

import (
	"context"
	"errors"
	"fmt"
	"os/exec"
	"strings"

	containertypes "github.com/moby/moby/api/types/container"
	"github.com/moby/moby/client"
)

const localDockerEngineHost = "npipe:////./pipe/docker_engine"

const managedContainerLabel = "com.melodic-software.ci-runner.managed"

type DockerDesktopCLI struct {
	Runner         CommandRunner
	executablePath string
}

func (d DockerDesktopCLI) executable() (string, error) {
	return resolveExecutable(d.executablePath, trustedDockerDesktopExecutable)
}

func (d DockerDesktopCLI) runner() CommandRunner {
	return resolvedCommandRunner(d.Runner)
}

func (d DockerDesktopCLI) Status(ctx context.Context) (DesktopStatus, error) {
	executable, err := d.executable()
	if err != nil {
		return DesktopStatusUnknown, err
	}
	out, err := d.runner().Run(ctx, executable, "desktop", "status", "--format", "json")
	if err != nil {
		if ctxErr := ctx.Err(); ctxErr != nil {
			return DesktopStatusUnknown, ctxErr
		}
		var exitErr *exec.ExitError
		if !errors.As(err, &exitErr) {
			return DesktopStatusUnknown, err
		}
		if status, parseErr := parseDesktopStatus(out); parseErr == nil {
			return status, nil
		}
		return DesktopStatusStopped, nil
	}
	return parseDesktopStatus(out)
}

func (d DockerDesktopCLI) Start(ctx context.Context) error {
	executable, err := d.executable()
	if err != nil {
		return err
	}
	_, err = d.runner().Run(ctx, executable, "desktop", "start")
	return err
}

func (d DockerDesktopCLI) Stop(ctx context.Context) error {
	executable, err := d.executable()
	if err != nil {
		return err
	}
	_, err = d.runner().Run(ctx, executable, "desktop", "stop")
	return err
}

type engineClient interface {
	Info(context.Context, client.InfoOptions) (client.SystemInfoResult, error)
	ContainerList(context.Context, client.ContainerListOptions) (client.ContainerListResult, error)
	Close() error
}

func newLocalEngineClient() (engineClient, error) {
	return client.New(client.WithHost(localDockerEngineHost), client.WithUserAgent("ci-runner-host"))
}

// DockerEngineInspector answers factual questions about the local Docker
// Engine API via the official Moby SDK client, opened per call and closed
// before returning -- the same lifecycle internal/runtime/docker's
// newLocalClient callers use.
type DockerEngineInspector struct {
	// NewClient constructs an engine client for a single call. Tests
	// substitute a fake; nil uses the real local Moby client pinned to
	// localDockerEngineHost.
	NewClient func() (engineClient, error)
}

func (d DockerEngineInspector) dial() (engineClient, error) {
	if d.NewClient != nil {
		return d.NewClient()
	}
	return newLocalEngineClient()
}

func (d DockerEngineInspector) EngineReachable(ctx context.Context) (bool, error) {
	apiClient, err := d.dial()
	if err != nil {
		return false, fmt.Errorf("create Docker engine client: %w", err)
	}
	defer func() { _ = apiClient.Close() }()
	if _, err := apiClient.Info(ctx, client.InfoOptions{}); err != nil {
		if ctxErr := ctx.Err(); ctxErr != nil {
			return false, ctxErr
		}
		return false, nil
	}
	return true, nil
}

func (d DockerEngineInspector) Containers(ctx context.Context) ([]Container, error) {
	apiClient, err := d.dial()
	if err != nil {
		return nil, fmt.Errorf("create Docker engine client: %w", err)
	}
	result, listErr := apiClient.ContainerList(ctx, client.ContainerListOptions{})
	closeErr := apiClient.Close()
	if listErr != nil {
		return nil, errors.Join(fmt.Errorf("list Docker containers: %w", listErr), closeErr)
	}
	if closeErr != nil {
		return nil, fmt.Errorf("close Docker engine client: %w", closeErr)
	}
	containers := make([]Container, 0, len(result.Items))
	for _, item := range result.Items {
		containers = append(containers, containerFromSummary(item))
	}
	return containers, nil
}

func containerFromSummary(item containertypes.Summary) Container {
	return Container{
		ID:      item.ID,
		Name:    containerDisplayName(item.Names),
		Image:   item.Image,
		Status:  item.Status,
		Labels:  item.Labels,
		Managed: strings.EqualFold(item.Labels[managedContainerLabel], "true"),
	}
}

func containerDisplayName(names []string) string {
	trimmed := make([]string, len(names))
	for i, name := range names {
		trimmed[i] = strings.TrimPrefix(name, "/")
	}
	return strings.Join(trimmed, ",")
}
