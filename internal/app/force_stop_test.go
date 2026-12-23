package app

import (
	"context"
	"errors"
	"slices"
	"testing"

	"github.com/melodic-software/ci-runner/internal/control"
	"github.com/melodic-software/ci-runner/internal/controller"
	"github.com/melodic-software/ci-runner/internal/model"
)

type fakeForceStopClient struct {
	targets  []control.ForceStopTarget
	expected []control.ForceStopTarget
	err      error
}

func (c *fakeForceStopClient) ForceStopPreview(context.Context) ([]control.ForceStopTarget, error) {
	return c.targets, nil
}

func (c *fakeForceStopClient) ForceStopExecute(_ context.Context, expected []control.ForceStopTarget) ([]control.ForceStopTarget, error) {
	c.expected = expected
	return c.targets, c.err
}

func TestControlForceStopperForwardsTargetsAndStateChange(t *testing.T) {
	t.Parallel()
	targets := []control.ForceStopTarget{{WorkerID: "id", PoolID: "org", Name: "worker", State: model.WorkerBusy, JobID: "42"}}
	client := &fakeForceStopClient{targets: targets, err: &control.ResponseError{Code: "force-stop-state-changed"}}
	stopper := ControlForceStopper{Client: client}

	preview, err := stopper.Preview(context.Background())
	if err != nil || !slices.Equal(preview, targets) {
		t.Fatalf("preview = %#v, %v", preview, err)
	}
	stopped, err := stopper.Execute(context.Background(), preview)
	if !errors.Is(err, controller.ErrForceStopStateChanged) || !slices.Equal(stopped, targets) || !slices.Equal(client.expected, targets) {
		t.Fatalf("execute = %#v, %v after sending %#v", stopped, err, client.expected)
	}
}
