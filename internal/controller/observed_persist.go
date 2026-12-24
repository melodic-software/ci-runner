package controller

import (
	"context"
	"errors"
	"time"

	"github.com/melodic-software/ci-runner/internal/model"
)

const ObservedPersistTimeout = 5 * time.Second

const serialObservedPersistsPerCancelledStep = 3

const StepDetachedPersistDrain = serialObservedPersistsPerCancelledStep * ObservedPersistTimeout

func (r *Reconciler) persistObserved(ctx context.Context, observed model.ObservedState) error {
	return r.saveObservation(ctx, observed, true)
}

func (r *Reconciler) saveObservation(ctx context.Context, observed model.ObservedState, closing bool) error {
	persistContext, cancel := context.WithTimeout(context.WithoutCancel(ctx), ObservedPersistTimeout)
	defer cancel()
	err := r.deps.State.SaveObserved(persistContext, observed)
	if err != nil {
		if !closing || persistContext.Err() != nil {
			return err
		}
		if retryErr := r.deps.State.SaveObserved(persistContext, observed); retryErr != nil {
			return errors.Join(err, retryErr)
		}
		r.writeLog(persistContext, LogEvent{
			At: time.Now().UTC(), Code: "observed-save-recovered", Message: "closing observation saved on retry",
		})
	}
	r.heartbeat.Store(observed.HeartbeatAt.UnixNano())
	return nil
}
