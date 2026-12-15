package controller

import (
	"context"
	"errors"
	"testing"

	"github.com/melodic-software/ci-runner/internal/model"
	"github.com/melodic-software/ci-runner/internal/scaleset"
)

type launchObserver struct {
	scaleset.Client
	h                             *harness
	polls, offer, starts, desktop int
}

func (p *launchObserver) Statistics(ctx context.Context, id scaleset.Identity, capacity int) (scaleset.Statistics, error) {
	p.polls++
	p.offer, p.starts, p.desktop = capacity, p.h.runtime.startCount(), p.h.desktop.startCount()
	return p.Client.Statistics(ctx, id, capacity)
}

func TestColdDemandWaitsForPollWithoutChangingOffer(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name                          string
		mode                          model.Mode
		warm, jobs, offer, pre, total int
		desktopOff, rejected          bool
	}{
		{"cleared", model.ModeDisabled, 0, 0, 0, 0, 0, false, false},
		{"still assigned without a current grant", model.ModeDisabled, 0, 2, 0, 0, 0, false, false},
		{"no desktop restart", model.ModeDisabled, 0, 0, 0, 0, 0, true, false},
		{"demand alone cannot restart desktop", model.ModeDisabled, 0, 2, 0, 0, 0, true, false},
		{"rejected", model.ModeDisabled, 0, 2, 0, 0, 0, false, true},
		{"positive", model.ModeEnabled, 0, 0, 3, 0, 0, false, false},
		{"positive confirmed", model.ModeEnabled, 0, 2, 3, 0, 2, false, false},
		{"warm slot", model.ModeEnabled, 1, 0, 3, 1, 1, false, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			h := newHarness(t, tc.mode)
			ctx := t.Context()
			h.controller.config.GitHub.Targets[0].WarmIdle = tc.warm
			if tc.desktopOff {
				h.desktop.status = model.DesktopStatus{}
			}
			if err := h.store.SaveObserved(ctx, model.ObservedState{SchemaVersion: 1, Pools: []model.PoolObservation{{
				ID: "org", ScaleSetID: 1, ListenerID: "listener-org", TotalAssignedJobs: 2,
				MaxCapacity: 3, DrainServiceCapacity: 3, CapacityAcknowledged: true,
			}}}); err != nil {
				t.Fatal(err)
			}
			h.scaleSets.Stats["statistics:1"] = scaleset.Statistics{TotalAssignedJobs: tc.jobs}
			var fault error
			if tc.rejected {
				fault = &scaleset.Error{Kind: scaleset.ErrorForbidden, StatusCode: 403}
				h.scaleSets.Errors["statistics:1"] = fault
			}
			probe := &launchObserver{Client: h.scaleSets, h: h}
			h.controller.deps.ScaleSets = probe
			_, err := h.controller.Step(ctx)
			desktopStarts := 0
			if tc.desktopOff && tc.total > 0 {
				desktopStarts = 1
			}
			if !errors.Is(err, fault) || probe.polls != 1 || probe.offer != tc.offer || probe.starts != tc.pre ||
				probe.desktop != 0 || h.desktop.startCount() != desktopStarts || h.runtime.startCount() != tc.total {
				t.Fatalf("err=%v polls=%d offer=%d before=%d total=%d desktop=%d", err, probe.polls, probe.offer, probe.starts, h.runtime.startCount(), h.desktop.startCount())
			}
		})
	}
}

func TestColdDemandPreservesConfirmedPrePollStarts(t *testing.T) {
	t.Parallel()
	h := prepareDrainOffer(t, 3, 3, 3, true)
	h.scaleSets.Stats["statistics:1"] = scaleset.Statistics{TotalAssignedJobs: 2}
	if _, err := h.controller.Step(t.Context()); err != nil || h.runtime.startCount() != 2 {
		t.Fatalf("first poll: %v starts=%d", err, h.runtime.startCount())
	}
	h.runtime.workers = nil
	if err := h.store.SaveDesired(t.Context(), model.DesiredState{SchemaVersion: 1, Mode: model.ModeDisabled}); err != nil {
		t.Fatal(err)
	}
	probe := &launchObserver{Client: h.scaleSets, h: h}
	h.controller.deps.ScaleSets = probe
	if _, err := h.controller.Step(t.Context()); err != nil || probe.offer != 0 || probe.polls != 1 || probe.starts != 4 || h.runtime.startCount() != 4 {
		t.Fatalf("second poll: %v polls=%d offer=%d before=%d total=%d", err, probe.polls, probe.offer, probe.starts, h.runtime.startCount())
	}
}
