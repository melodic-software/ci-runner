package app

import (
	"context"
	"errors"

	"github.com/melodic-software/ci-runner/internal/control"
	"github.com/melodic-software/ci-runner/internal/controller"
)

type controlForceStopClient interface {
	ForceStopPreview(context.Context) ([]control.ForceStopTarget, error)
	ForceStopExecute(context.Context, []control.ForceStopTarget) ([]control.ForceStopTarget, error)
}

type ControlForceStopper struct {
	Client controlForceStopClient
}

func (f ControlForceStopper) Preview(ctx context.Context) ([]controller.ForceStopTarget, error) {
	if f.Client == nil {
		return nil, errors.New("controller force-stop client is unavailable")
	}
	return f.Client.ForceStopPreview(ctx)
}

func (f ControlForceStopper) Execute(ctx context.Context, expected []controller.ForceStopTarget) ([]controller.ForceStopTarget, error) {
	if f.Client == nil {
		return nil, errors.New("controller force-stop client is unavailable")
	}
	targets, err := f.Client.ForceStopExecute(ctx, expected)
	var responseErr *control.ResponseError
	if errors.As(err, &responseErr) && responseErr.Code == "force-stop-state-changed" {
		err = controller.ErrForceStopStateChanged
	}
	return targets, err
}
