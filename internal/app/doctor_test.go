package app

import (
	"context"
	"encoding/json"
	"errors"
	"math"
	"strings"
	"testing"
	"time"

	"github.com/melodic-software/ci-runner/internal/config"
	"github.com/melodic-software/ci-runner/internal/control"
	"github.com/melodic-software/ci-runner/internal/controller"
	"github.com/melodic-software/ci-runner/internal/host"
	"github.com/melodic-software/ci-runner/internal/model"
	"github.com/melodic-software/ci-runner/internal/state"
)

type doctorControlFake struct {
	status control.Status
	err    error
}

func (f doctorControlFake) Status(context.Context) (control.Status, error) { return f.status, f.err }
func (doctorControlFake) Shutdown(context.Context, string, control.Status, bool) (control.Status, error) {
	return control.Status{}, errors.New("not implemented")
}
func (doctorControlFake) GoroutineDump(context.Context) (string, error) {
	return "", errors.New("not implemented")
}

type doctorInspectorFake struct {
	beforeInspect  func()
	request        DoctorInspection
	inspectContext context.Context
	checks         []DoctorCheck
}

func (f *doctorInspectorFake) Inspect(ctx context.Context, request DoctorInspection) []DoctorCheck {
	if f.beforeInspect != nil {
		f.beforeInspect()
	}
	f.request = request
	f.inspectContext = ctx
	return append([]DoctorCheck(nil), f.checks...)
}

func TestDoctorDisabledHealthyRequiresLiveControllerAndExitsZero(t *testing.T) {
	t.Parallel()
	now := time.Date(2026, 7, 10, 12, 0, 0, 0, time.UTC)
	store := state.NewMemoryStore()
	_ = store.SaveDesired(context.Background(), model.DesiredState{SchemaVersion: 1, Mode: model.ModeDisabled, UpdatedAt: now})
	_ = store.SaveObserved(context.Background(), healthyDoctorObserved(now, model.PhaseDisabled))
	application, out, _ := newTestApplication(t, "", store, nil)
	application.dependencies.Config = doctorTestConfig()
	application.dependencies.Now = func() time.Time { return now }
	application.dependencies.Control = doctorControlFake{status: control.Status{ProcessID: 42, Phase: model.PhaseDisabled, Version: "1.2.3"}}
	application.dependencies.Gaming = fakeGamingHost{inventory: host.GamingInventory{DesktopStatus: host.DesktopStatusStopped}}
	inspector := &doctorInspectorFake{checks: []DoctorCheck{
		{Name: "environment", Healthy: true, Detail: "verified"},
		{Name: "bitlocker", Skipped: true, Detail: "explicit opt-in required"},
		{Name: "github-jit-proof", Skipped: true, Detail: "proven live on rollout only"},
	}}
	application.dependencies.Doctor = inspector

	if code := application.Run(context.Background(), []string{"host", "doctor"}); code != ExitOK {
		t.Fatalf("doctor exit code = %d; output:\n%s", code, out.String())
	}
	if !strings.Contains(out.String(), "[PASS] controller-control-plane") ||
		!strings.Contains(out.String(), "[SKIP] bitlocker") ||
		!strings.Contains(out.String(), "[SKIP] github-jit-proof") ||
		inspector.request.RequireDocker || inspector.request.IncludeElevated {
		t.Fatalf("unexpected doctor result or Docker requirement: %#v\n%s", inspector.request, out.String())
	}
}

func TestDoctorJSONDefaultsToNonElevatedInspectionWithoutWarning(t *testing.T) {
	t.Parallel()
	now := time.Date(2026, 7, 10, 12, 0, 0, 0, time.UTC)
	store := state.NewMemoryStore()
	_ = store.SaveDesired(context.Background(), model.DesiredState{SchemaVersion: 1, Mode: model.ModeDisabled, UpdatedAt: now})
	_ = store.SaveObserved(context.Background(), healthyDoctorObserved(now, model.PhaseDisabled))
	application, out, errOut := newTestApplication(t, "", store, nil)
	application.dependencies.Config = doctorTestConfig()
	application.dependencies.Now = func() time.Time { return now }
	application.dependencies.Control = doctorControlFake{status: control.Status{ProcessID: 42, Phase: model.PhaseDisabled, Version: "1.2.3"}}
	application.dependencies.Gaming = fakeGamingHost{inventory: host.GamingInventory{DesktopStatus: host.DesktopStatusStopped}}
	inspector := &doctorInspectorFake{checks: []DoctorCheck{{
		Name: "bitlocker", Skipped: true, Detail: "explicit opt-in required",
	}}}
	application.dependencies.Doctor = inspector

	if code := application.Run(context.Background(), []string{"host", "doctor", "--json"}); code != ExitOK {
		t.Fatalf("doctor exit code = %d; stdout:\n%s\nstderr:\n%s", code, out.String(), errOut.String())
	}
	if inspector.request.IncludeElevated || errOut.Len() != 0 {
		t.Fatalf("default JSON doctor requested elevation or warned: request=%#v stderr=%q", inspector.request, errOut.String())
	}
	var result struct {
		Checks []DoctorCheck `json:"checks"`
	}
	if err := json.Unmarshal(out.Bytes(), &result); err != nil {
		t.Fatalf("decode doctor JSON: %v\n%s", err, out.String())
	}
	if check := doctorCheckNamed(t, result.Checks, "bitlocker"); !check.Skipped {
		t.Fatalf("default JSON BitLocker check = %#v, want skipped", check)
	}
}

func TestDoctorLeavesTheInspectionRoomForTheElevatedProbeBudget(t *testing.T) {
	t.Parallel()
	now := time.Date(2026, 7, 10, 12, 0, 0, 0, time.UTC)
	store := state.NewMemoryStore()
	_ = store.SaveDesired(context.Background(), model.DesiredState{SchemaVersion: 1, Mode: model.ModeDisabled, UpdatedAt: now})
	_ = store.SaveObserved(context.Background(), healthyDoctorObserved(now, model.PhaseDisabled))
	application, out, errOut := newTestApplication(t, "", store, nil)
	application.dependencies.Config = doctorTestConfig()
	application.dependencies.Now = func() time.Time { return now }
	application.dependencies.Control = doctorControlFake{status: control.Status{ProcessID: 42, Phase: model.PhaseDisabled, Version: "1.2.3"}}
	application.dependencies.Gaming = fakeGamingHost{inventory: host.GamingInventory{DesktopStatus: host.DesktopStatusStopped}}
	inspector := &doctorInspectorFake{checks: []DoctorCheck{{Name: "bitlocker", Healthy: true, Detail: "verified"}}}
	application.dependencies.Doctor = inspector

	if code := application.Run(context.Background(), []string{"host", "doctor", "--include-elevated"}); code != ExitOK {
		t.Fatalf("doctor exit code = %d; stdout:\n%s\nstderr:\n%s", code, out.String(), errOut.String())
	}
	if inspector.inspectContext == nil {
		t.Fatal("doctor never invoked the inspector")
	}
	deadline, bounded := inspector.inspectContext.Deadline()
	if bounded && time.Until(deadline) < defaultElevatedProbeTimeout {
		t.Fatalf("inspection context leaves %s, want room for the %s elevated probe budget", time.Until(deadline), defaultElevatedProbeTimeout)
	}
}

func TestDoctorIncludeElevatedWarnsBeforeInspectionAndPreservesJSON(t *testing.T) {
	t.Parallel()
	now := time.Date(2026, 7, 10, 12, 0, 0, 0, time.UTC)
	store := state.NewMemoryStore()
	_ = store.SaveDesired(context.Background(), model.DesiredState{SchemaVersion: 1, Mode: model.ModeDisabled, UpdatedAt: now})
	_ = store.SaveObserved(context.Background(), healthyDoctorObserved(now, model.PhaseDisabled))
	application, out, errOut := newTestApplication(t, "", store, nil)
	application.dependencies.Config = doctorTestConfig()
	application.dependencies.Now = func() time.Time { return now }
	application.dependencies.Control = doctorControlFake{status: control.Status{ProcessID: 42, Phase: model.PhaseDisabled, Version: "1.2.3"}}
	application.dependencies.Gaming = fakeGamingHost{inventory: host.GamingInventory{DesktopStatus: host.DesktopStatusStopped}}
	warnedBeforeInspection := false
	inspector := &doctorInspectorFake{
		beforeInspect: func() {
			warnedBeforeInspection = strings.Contains(errOut.String(), "may open an Administrator UAC prompt")
		},
		checks: []DoctorCheck{{Name: "bitlocker", Healthy: true, Detail: "verified"}},
	}
	application.dependencies.Doctor = inspector

	if code := application.Run(context.Background(), []string{"host", "doctor", "--json", "--include-elevated"}); code != ExitOK {
		t.Fatalf("doctor exit code = %d; stdout:\n%s\nstderr:\n%s", code, out.String(), errOut.String())
	}
	if !inspector.request.IncludeElevated || !warnedBeforeInspection {
		t.Fatalf("elevated request or warning order is wrong: request=%#v warnedBeforeInspection=%t stderr=%q", inspector.request, warnedBeforeInspection, errOut.String())
	}
	var result struct {
		Checks []DoctorCheck `json:"checks"`
	}
	if err := json.Unmarshal(out.Bytes(), &result); err != nil {
		t.Fatalf("doctor --json output was corrupted by the warning: %v\n%s", err, out.String())
	}
}

func TestDoctorAdvisoryPendingRebootWarnsWithoutDegradingExitCode(t *testing.T) {
	t.Parallel()
	now := time.Date(2026, 7, 10, 12, 0, 0, 0, time.UTC)
	store := state.NewMemoryStore()
	_ = store.SaveDesired(context.Background(), model.DesiredState{SchemaVersion: 1, Mode: model.ModeDisabled, UpdatedAt: now})
	_ = store.SaveObserved(context.Background(), healthyDoctorObserved(now, model.PhaseDisabled))
	application, out, _ := newTestApplication(t, "", store, nil)
	application.dependencies.Config = doctorTestConfig()
	application.dependencies.Now = func() time.Time { return now }
	application.dependencies.Control = doctorControlFake{status: control.Status{ProcessID: 42, Phase: model.PhaseDisabled, Version: "1.2.3"}}
	application.dependencies.Gaming = fakeGamingHost{inventory: host.GamingInventory{DesktopStatus: host.DesktopStatusStopped}}
	application.dependencies.Doctor = &doctorInspectorFake{checks: []DoctorCheck{
		{Name: "pending-os-reboot", Advisory: true, Detail: "OS reboot pending (component-servicing)"},
	}}

	if code := application.Run(context.Background(), []string{"host", "doctor"}); code != ExitOK {
		t.Fatalf("advisory pending reboot degraded doctor exit code to %d; output:\n%s", code, out.String())
	}
	if !strings.Contains(out.String(), "[WARN] pending-os-reboot: OS reboot pending (component-servicing)") {
		t.Fatalf("advisory pending reboot was not surfaced as WARN:\n%s", out.String())
	}
}

type verifyingGamingHost struct {
	inventory    host.GamingInventory
	verification host.GamingVerification
	verifyErr    error
}

func (f verifyingGamingHost) Inventory(context.Context) host.GamingInventory { return f.inventory }
func (verifyingGamingHost) StopAll(context.Context) error {
	return errors.New("CLI must not stop host directly")
}

func (f verifyingGamingHost) Verify(context.Context) (host.GamingVerification, error) {
	return f.verification, f.verifyErr
}

func TestDoctorExitsZeroInGamingModeWhenTheDesktopProbeCouldNotAnswer(t *testing.T) {
	t.Parallel()
	now := time.Date(2026, 7, 10, 12, 0, 0, 0, time.UTC)
	store := state.NewMemoryStore()
	_ = store.SaveDesired(context.Background(), model.DesiredState{SchemaVersion: 1, Mode: model.ModeGaming, UpdatedAt: now})
	_ = store.SaveObserved(context.Background(), healthyDoctorObserved(now, model.PhaseGaming))
	application, out, _ := newTestApplication(t, "", store, nil)
	application.dependencies.Config = doctorTestConfig()
	application.dependencies.Now = func() time.Time { return now }
	application.dependencies.Control = doctorControlFake{status: control.Status{ProcessID: 42, Phase: model.PhaseGaming, Version: "1.2.3"}}
	application.dependencies.Gaming = verifyingGamingHost{
		inventory: host.GamingInventory{DesktopStatus: host.DesktopStatusUnknown, Problems: []string{"Docker Desktop status: probe did not complete"}},
		verification: host.GamingVerification{
			DesktopUnverified: true,
			DockerUnreachable: true,
			NoRunningWSL:      true,
		},
		verifyErr: errors.New("query Docker Desktop status: probe did not complete"),
	}
	application.dependencies.Doctor = &doctorInspectorFake{checks: []DoctorCheck{{Name: "environment", Healthy: true, Detail: "verified"}}}

	if code := application.Run(context.Background(), []string{"host", "doctor"}); code != ExitOK {
		t.Fatalf("an unverifiable postcondition degraded the gaming-mode exit code to %d; output:\n%s", code, out.String())
	}
	if !strings.Contains(out.String(), "[WARN] gaming-postconditions") {
		t.Fatalf("an unverified postcondition must surface as WARN:\n%s", out.String())
	}
	if !strings.Contains(out.String(), "desktopStopped=unverified") {
		t.Fatalf("an unchecked postcondition must not render as an observed failure:\n%s", out.String())
	}
}

func TestDoctorStillFailsInGamingModeWhenAPostconditionIsObservedViolated(t *testing.T) {
	t.Parallel()
	now := time.Date(2026, 7, 10, 12, 0, 0, 0, time.UTC)
	store := state.NewMemoryStore()
	_ = store.SaveDesired(context.Background(), model.DesiredState{SchemaVersion: 1, Mode: model.ModeGaming, UpdatedAt: now})
	_ = store.SaveObserved(context.Background(), healthyDoctorObserved(now, model.PhaseGaming))
	application, out, _ := newTestApplication(t, "", store, nil)
	application.dependencies.Config = doctorTestConfig()
	application.dependencies.Now = func() time.Time { return now }
	application.dependencies.Control = doctorControlFake{status: control.Status{ProcessID: 42, Phase: model.PhaseGaming, Version: "1.2.3"}}
	application.dependencies.Gaming = verifyingGamingHost{
		inventory: host.GamingInventory{DesktopStatus: host.DesktopStatusUnknown},
		verification: host.GamingVerification{
			DesktopUnverified:    true,
			DockerUnreachable:    true,
			RunningDistributions: []string{"Ubuntu"},
		},
		verifyErr: errors.New("WSL distributions are still running: [Ubuntu]"),
	}
	application.dependencies.Doctor = &doctorInspectorFake{checks: []DoctorCheck{{Name: "environment", Healthy: true, Detail: "verified"}}}

	if code := application.Run(context.Background(), []string{"host", "doctor"}); code != ExitDegraded {
		t.Fatalf("an observed postcondition violation must degrade the exit code, got %d; output:\n%s", code, out.String())
	}
	if !strings.Contains(out.String(), "[FAIL] gaming-postconditions") {
		t.Fatalf("an observed violation must surface as FAIL, not WARN:\n%s", out.String())
	}
}

func TestDoctorJSONPreservesAdvisoryClassification(t *testing.T) {
	t.Parallel()
	now := time.Date(2026, 7, 10, 12, 0, 0, 0, time.UTC)
	store := state.NewMemoryStore()
	_ = store.SaveDesired(context.Background(), model.DesiredState{SchemaVersion: 1, Mode: model.ModeDisabled, UpdatedAt: now})
	_ = store.SaveObserved(context.Background(), healthyDoctorObserved(now, model.PhaseDisabled))
	application, out, _ := newTestApplication(t, "", store, nil)
	application.dependencies.Config = doctorTestConfig()
	application.dependencies.Now = func() time.Time { return now }
	application.dependencies.Control = doctorControlFake{status: control.Status{ProcessID: 42, Phase: model.PhaseDisabled, Version: "1.2.3"}}
	application.dependencies.Gaming = fakeGamingHost{inventory: host.GamingInventory{DesktopStatus: host.DesktopStatusStopped}}
	application.dependencies.Doctor = &doctorInspectorFake{checks: []DoctorCheck{
		{Name: "pending-os-reboot", Advisory: true, Detail: "OS reboot pending (windows-update)"},
	}}

	if code := application.Run(context.Background(), []string{"host", "doctor", "--json"}); code != ExitOK {
		t.Fatalf("advisory pending reboot degraded JSON doctor exit code to %d; output:\n%s", code, out.String())
	}
	var result struct {
		Checks []DoctorCheck `json:"checks"`
	}
	if err := json.Unmarshal(out.Bytes(), &result); err != nil {
		t.Fatalf("decode doctor JSON: %v\n%s", err, out.String())
	}
	check := doctorCheckNamed(t, result.Checks, "pending-os-reboot")
	if !check.Advisory || check.Healthy || check.Skipped {
		t.Fatalf("JSON pending reboot check = %#v, want an unhealthy advisory", check)
	}
}

func TestDoctorRejectsPersistedReadyStateWhenControllerIsUnavailable(t *testing.T) {
	t.Parallel()
	now := time.Date(2026, 7, 10, 12, 0, 0, 0, time.UTC)
	store := state.NewMemoryStore()
	_ = store.SaveDesired(context.Background(), model.DesiredState{SchemaVersion: 1, Mode: model.ModeEnabled, UpdatedAt: now})
	_ = store.SaveObserved(context.Background(), healthyDoctorObserved(now, model.PhaseReady))
	application, out, _ := newTestApplication(t, "", store, nil)
	application.dependencies.Config = doctorTestConfig()
	application.dependencies.Now = func() time.Time { return now }
	application.dependencies.Control = doctorControlFake{err: control.ErrUnavailable}
	application.dependencies.Gaming = fakeGamingHost{inventory: host.GamingInventory{DesktopStatus: host.DesktopStatusRunning}}
	application.dependencies.Doctor = &doctorInspectorFake{checks: []DoctorCheck{{Name: "environment", Healthy: true, Detail: "verified"}}}

	if code := application.Run(context.Background(), []string{"host", "doctor"}); code != ExitDegraded {
		t.Fatalf("doctor exit code = %d, want %d", code, ExitDegraded)
	}
	if !strings.Contains(out.String(), "[FAIL] controller-control-plane") {
		t.Fatalf("doctor did not expose unavailable live controller:\n%s", out.String())
	}
}

func TestDoctorRejectsStaleObservedHeartbeatDespiteLiveControlPlane(t *testing.T) {
	t.Parallel()
	now := time.Date(2026, 7, 10, 12, 0, 0, 0, time.UTC)
	store := state.NewMemoryStore()
	_ = store.SaveDesired(context.Background(), model.DesiredState{SchemaVersion: 1, Mode: model.ModeEnabled, UpdatedAt: now})
	_ = store.SaveObserved(context.Background(), healthyDoctorObserved(now.Add(-time.Hour), model.PhaseReady))
	application, out, _ := newTestApplication(t, "", store, nil)
	application.dependencies.Config = doctorTestConfig()
	application.dependencies.Now = func() time.Time { return now }
	application.dependencies.Control = doctorControlFake{status: control.Status{ProcessID: 42, Phase: model.PhaseReady, Version: "1.2.3"}}
	application.dependencies.Gaming = fakeGamingHost{inventory: host.GamingInventory{DesktopStatus: host.DesktopStatusRunning, DockerReachable: true}}
	application.dependencies.Doctor = &doctorInspectorFake{checks: []DoctorCheck{{Name: "environment", Healthy: true, Detail: "verified"}}}

	if code := application.Run(context.Background(), []string{"host", "doctor"}); code != ExitDegraded {
		t.Fatalf("doctor exit code = %d, want %d", code, ExitDegraded)
	}
	if !strings.Contains(out.String(), "[FAIL] observed-state") {
		t.Fatalf("doctor did not expose stale observed state:\n%s", out.String())
	}
}

func TestDoctorReconcileLiveness(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name         string
		heartbeatAge time.Duration
		wantCode     int
		wantLine     string
	}{
		{"stalled", 9 * time.Minute, ExitDegraded, "[FAIL] controller-reconcile-liveness: heartbeatAge=9m0s maximumAge=5m0s"},
		{"fresh", 5 * time.Second, ExitOK, "[PASS] controller-reconcile-liveness: heartbeatAge=5s maximumAge=5m0s"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			now := time.Date(2026, 7, 10, 12, 0, 0, 0, time.UTC)
			store := state.NewMemoryStore()
			_ = store.SaveDesired(context.Background(), model.DesiredState{SchemaVersion: 1, Mode: model.ModeEnabled, UpdatedAt: now})
			_ = store.SaveObserved(context.Background(), healthyDoctorObserved(now.Add(-tc.heartbeatAge), model.PhaseReady))
			application, out, _ := newTestApplication(t, "", store, nil)
			application.dependencies.Config = doctorTestConfig()
			application.dependencies.Now = func() time.Time { return now }
			application.dependencies.Control = doctorControlFake{status: control.Status{ProcessID: 42, Phase: model.PhaseReady, Version: "1.2.3"}}
			application.dependencies.Gaming = fakeGamingHost{inventory: host.GamingInventory{DesktopStatus: host.DesktopStatusRunning, DockerReachable: true}}
			application.dependencies.Doctor = &doctorInspectorFake{checks: []DoctorCheck{{Name: "environment", Healthy: true, Detail: "verified"}}}

			if code := application.Run(context.Background(), []string{"host", "doctor"}); code != tc.wantCode {
				t.Fatalf("doctor exit code = %d, want %d; output:\n%s", code, tc.wantCode, out.String())
			}
			if !strings.Contains(out.String(), tc.wantLine) || !strings.Contains(out.String(), "[PASS] observed-state") {
				t.Fatalf("doctor output missing %q or a passing observed-state check:\n%s", tc.wantLine, out.String())
			}
		})
	}
}

func TestReconcileLivenessLimitScalesTheIntervalAboveAFloor(t *testing.T) {
	t.Parallel()
	if got := controller.ReconcileLivenessLimit(doctorTestConfig().Controller.ReconcileInterval.Duration); got != 5*time.Minute {
		t.Fatalf("liveness limit at 5s interval = %s, want floor 5m", got)
	}
	if got := controller.ReconcileLivenessLimit(2 * time.Minute); got != 12*time.Minute {
		t.Fatalf("liveness limit at 2m interval = %s, want 12m", got)
	}
	if got := controller.ReconcileLivenessLimit(math.MaxInt64 / 2); got != math.MaxInt64 {
		t.Fatalf("liveness limit at a huge interval = %s, want math.MaxInt64", got)
	}
}

func TestDoctorRequiresLocalEngineOnlyForEnabledComputePhase(t *testing.T) {
	t.Parallel()
	now := time.Date(2026, 7, 10, 12, 0, 0, 0, time.UTC)
	store := state.NewMemoryStore()
	_ = store.SaveDesired(context.Background(), model.DesiredState{SchemaVersion: 1, Mode: model.ModeEnabled, UpdatedAt: now})
	_ = store.SaveObserved(context.Background(), healthyDoctorObserved(now, model.PhaseReady))
	application, _, _ := newTestApplication(t, "", store, nil)
	application.dependencies.Config = doctorTestConfig()
	application.dependencies.Now = func() time.Time { return now }
	application.dependencies.Control = doctorControlFake{status: control.Status{ProcessID: 42, Phase: model.PhaseReady, Version: "1.2.3"}}
	application.dependencies.Gaming = fakeGamingHost{inventory: host.GamingInventory{DesktopStatus: host.DesktopStatusRunning}}
	inspector := &doctorInspectorFake{checks: []DoctorCheck{{Name: "environment", Healthy: true, Detail: "verified"}}}
	application.dependencies.Doctor = inspector

	if code := application.Run(context.Background(), []string{"host", "doctor"}); code != ExitOK {
		t.Fatalf("doctor exit code = %d", code)
	}
	if !inspector.request.RequireDocker {
		t.Fatal("enabled ready phase did not require the fixed local Docker Engine")
	}
}

func TestObservedFreshnessLimitUsesConfiguredRequestsRetriesAndTargets(t *testing.T) {
	t.Parallel()
	got := observedFreshnessLimit(doctorTestConfig())
	want := 6*(70*time.Second+time.Minute) + 2*5*time.Second
	if got != want {
		t.Fatalf("observed freshness limit = %s, want %s", got, want)
	}
}

func TestListenerAcknowledgementGraceBudgetsAFullRetryEnvelopePerConvergenceLeg(t *testing.T) {
	t.Parallel()
	cfg := doctorTestConfig()
	got := listenerAcknowledgementGrace(cfg)
	want := listenerAcknowledgementConvergenceLegs*6*(70*time.Second+time.Minute) + 2*5*time.Second
	if got != want {
		t.Fatalf("listener acknowledgement grace = %s, want %s", got, want)
	}

	for _, test := range []struct {
		name   string
		mutate func(*config.Config)
	}{
		{name: "more-attempts", mutate: func(c *config.Config) { c.GitHub.Retry.MaxAttempts = 12 }},
		{name: "larger-backoff-maximum", mutate: func(c *config.Config) {
			c.GitHub.Retry.Maximum = config.Duration{Duration: 2 * time.Minute}
		}},
		{name: "positive-jitter", mutate: func(c *config.Config) { c.GitHub.Retry.JitterRatio = 0.2 }},
		{name: "longer-request-timeout", mutate: func(c *config.Config) {
			c.GitHub.RequestTimeout = config.Duration{Duration: 2 * time.Minute}
		}},
	} {
		t.Run(test.name, func(t *testing.T) {
			t.Parallel()
			wider := doctorTestConfig()
			test.mutate(&wider)
			if widened := listenerAcknowledgementGrace(wider); widened <= got {
				t.Fatalf("grace = %s, want more than the baseline %s", widened, got)
			}
		})
	}
}

func TestListenerAcknowledgementStaysAHardFaultForAWedgedListener(t *testing.T) {
	t.Parallel()
	now := time.Date(2026, 7, 10, 12, 0, 0, 0, time.UTC)
	grace := listenerAcknowledgementGrace(doctorTestConfig())

	store := state.NewMemoryStore()
	_ = store.SaveDesired(context.Background(), model.DesiredState{SchemaVersion: 1, Mode: model.ModeEnabled, UpdatedAt: now})
	observed := healthyDoctorObserved(now, model.PhaseReady)
	observed.Pools[0].CapacityAcknowledged = false
	observed.Pools[0].UpdatedAt = now.Add(-10 * grace)
	_ = store.SaveObserved(context.Background(), observed)

	application, out, _ := newTestApplication(t, "", store, nil)
	application.dependencies.Config = doctorTestConfig()
	application.dependencies.Now = func() time.Time { return now }
	application.dependencies.Control = doctorControlFake{status: control.Status{ProcessID: 42, Phase: model.PhaseReady, Version: "1.2.3"}}
	application.dependencies.Gaming = fakeGamingHost{inventory: host.GamingInventory{DesktopStatus: host.DesktopStatusRunning, DockerReachable: true}}
	application.dependencies.Doctor = &doctorInspectorFake{checks: []DoctorCheck{{Name: "environment", Healthy: true, Detail: "verified"}}}

	if code := application.Run(context.Background(), []string{"host", "doctor"}); code != ExitDegraded {
		t.Fatalf("doctor exit code = %d, want %d (sustained non-acknowledgement must stay a hard fault)\n%s", code, ExitDegraded, out.String())
	}
	if !strings.Contains(out.String(), "[FAIL] github-listener/organization") {
		t.Fatalf("doctor output missing the listener failure:\n%s", out.String())
	}
}

func TestDoctorAllowsOnlyBoundedListenerAcknowledgementTransition(t *testing.T) {
	t.Parallel()
	now := time.Date(2026, 7, 10, 12, 0, 0, 0, time.UTC)
	grace := listenerAcknowledgementGrace(doctorTestConfig())
	for _, test := range []struct {
		name       string
		transition time.Time
		wantCode   int
		wantMarker string
	}{
		{name: "within-grace", transition: now.Add(-15 * time.Second), wantCode: ExitOK, wantMarker: "[PASS] github-listener/organization"},
		{name: "benign-busy-fleet-lag", transition: now.Add(-129 * time.Second), wantCode: ExitOK, wantMarker: "[PASS] github-listener/organization"},
		{name: "at-grace", transition: now.Add(-grace), wantCode: ExitOK, wantMarker: "[PASS] github-listener/organization"},
		{name: "past-grace", transition: now.Add(-grace - time.Second), wantCode: ExitDegraded, wantMarker: "[FAIL] github-listener/organization"},
	} {
		t.Run(test.name, func(t *testing.T) {
			t.Parallel()
			store := state.NewMemoryStore()
			_ = store.SaveDesired(context.Background(), model.DesiredState{SchemaVersion: 1, Mode: model.ModeEnabled, UpdatedAt: now})
			observed := healthyDoctorObserved(now, model.PhaseReady)
			observed.Pools[0].CapacityAcknowledged = false
			observed.Pools[0].UpdatedAt = test.transition
			_ = store.SaveObserved(context.Background(), observed)
			application, out, _ := newTestApplication(t, "", store, nil)
			application.dependencies.Config = doctorTestConfig()
			application.dependencies.Now = func() time.Time { return now }
			application.dependencies.Control = doctorControlFake{status: control.Status{ProcessID: 42, Phase: model.PhaseReady, Version: "1.2.3"}}
			application.dependencies.Gaming = fakeGamingHost{inventory: host.GamingInventory{DesktopStatus: host.DesktopStatusRunning, DockerReachable: true}}
			application.dependencies.Doctor = &doctorInspectorFake{checks: []DoctorCheck{{Name: "environment", Healthy: true, Detail: "verified"}}}

			if code := application.Run(context.Background(), []string{"host", "doctor"}); code != test.wantCode {
				t.Fatalf("doctor exit code = %d, want %d\n%s", code, test.wantCode, out.String())
			}
			if !strings.Contains(out.String(), test.wantMarker) {
				t.Fatalf("doctor output missing %q:\n%s", test.wantMarker, out.String())
			}
		})
	}
}

func TestDoctorFailsNeverReadyControllerWhenEnabledAndObservedDisabled(t *testing.T) {
	t.Parallel()
	now := time.Date(2026, 7, 10, 12, 0, 0, 0, time.UTC)
	store := state.NewMemoryStore()
	_ = store.SaveDesired(context.Background(), model.DesiredState{SchemaVersion: 1, Mode: model.ModeEnabled, UpdatedAt: now})
	_ = store.SaveObserved(context.Background(), healthyDoctorObserved(now, model.PhaseDisabled))
	application, out, _ := newTestApplication(t, "", store, nil)
	application.dependencies.Config = doctorTestConfig()
	application.dependencies.Now = func() time.Time { return now }
	application.dependencies.Control = doctorControlFake{status: control.Status{ProcessID: 42, Phase: model.PhaseDisabled, Version: "1.2.3"}}
	application.dependencies.Gaming = fakeGamingHost{inventory: host.GamingInventory{DesktopStatus: host.DesktopStatusRunning, DockerReachable: true}}
	application.dependencies.Doctor = &doctorInspectorFake{checks: []DoctorCheck{{Name: "environment", Healthy: true, Detail: "verified"}}}

	if code := application.Run(context.Background(), []string{"host", "doctor"}); code != ExitDegraded {
		t.Fatalf("doctor exit code = %d, want %d; output:\n%s", code, ExitDegraded, out.String())
	}
	if !strings.Contains(out.String(), "[FAIL] controller-reconcile-progress") {
		t.Fatalf("doctor did not expose never-ready reconcile progress:\n%s", out.String())
	}
}

func TestDoctorAllowsStartingPhaseWithinStartupGrace(t *testing.T) {
	t.Parallel()
	now := time.Date(2026, 7, 10, 12, 0, 0, 0, time.UTC)
	store := state.NewMemoryStore()
	_ = store.SaveDesired(context.Background(), model.DesiredState{SchemaVersion: 1, Mode: model.ModeEnabled, UpdatedAt: now.Add(-500 * time.Millisecond)})
	_ = store.SaveObserved(context.Background(), healthyDoctorObserved(now, model.PhaseStarting))
	application, out, _ := newTestApplication(t, "", store, nil)
	application.dependencies.Config = doctorTestConfig()
	application.dependencies.Now = func() time.Time { return now }
	application.dependencies.Control = doctorControlFake{status: control.Status{ProcessID: 42, Phase: model.PhaseStarting, Version: "1.2.3"}}
	application.dependencies.Gaming = fakeGamingHost{inventory: host.GamingInventory{DesktopStatus: host.DesktopStatusRunning, DockerReachable: true}}
	application.dependencies.Doctor = &doctorInspectorFake{checks: []DoctorCheck{{Name: "environment", Healthy: true, Detail: "verified"}}}

	code := application.Run(context.Background(), []string{"host", "doctor"})
	if code != ExitOK {
		t.Fatalf("doctor exit code = %d, want %d during startup grace\n%s", code, ExitOK, out.String())
	}
	if strings.Contains(out.String(), "[FAIL] controller-reconcile-progress") {
		t.Fatalf("doctor failed a still-legal startup window:\n%s", out.String())
	}
}

func TestDoctorFailsStartingPhaseAfterStartupGrace(t *testing.T) {
	t.Parallel()
	now := time.Date(2026, 7, 10, 12, 0, 0, 0, time.UTC)
	store := state.NewMemoryStore()
	_ = store.SaveDesired(context.Background(), model.DesiredState{SchemaVersion: 1, Mode: model.ModeEnabled, UpdatedAt: now.Add(-2 * time.Second)})
	_ = store.SaveObserved(context.Background(), healthyDoctorObserved(now, model.PhaseStarting))
	application, out, _ := newTestApplication(t, "", store, nil)
	application.dependencies.Config = doctorTestConfig()
	application.dependencies.Now = func() time.Time { return now }
	application.dependencies.Control = doctorControlFake{status: control.Status{ProcessID: 42, Phase: model.PhaseStarting, Version: "1.2.3"}}
	application.dependencies.Gaming = fakeGamingHost{inventory: host.GamingInventory{DesktopStatus: host.DesktopStatusRunning, DockerReachable: true}}
	application.dependencies.Doctor = &doctorInspectorFake{checks: []DoctorCheck{{Name: "environment", Healthy: true, Detail: "verified"}}}

	if code := application.Run(context.Background(), []string{"host", "doctor"}); code != ExitDegraded {
		t.Fatalf("doctor exit code = %d, want %d after startup grace\n%s", code, ExitDegraded, out.String())
	}
	if !strings.Contains(out.String(), "[FAIL] controller-reconcile-progress") {
		t.Fatalf("doctor missed a wedged startup:\n%s", out.String())
	}
}

func TestDoctorFailsGitHubListenerWhenAcknowledgedCapacityIsZeroWithDesiredWorkers(t *testing.T) {
	t.Parallel()
	now := time.Date(2026, 7, 10, 12, 0, 0, 0, time.UTC)
	store := state.NewMemoryStore()
	_ = store.SaveDesired(context.Background(), model.DesiredState{SchemaVersion: 1, Mode: model.ModeEnabled, UpdatedAt: now})
	observed := healthyDoctorObserved(now, model.PhaseReady)
	observed.Pools[0].CapacityAcknowledged = true
	observed.Pools[0].DesiredWorkers = 3
	observed.Pools[0].MaxCapacity = 0
	_ = store.SaveObserved(context.Background(), observed)
	application, out, _ := newTestApplication(t, "", store, nil)
	application.dependencies.Config = doctorTestConfig()
	application.dependencies.Now = func() time.Time { return now }
	application.dependencies.Control = doctorControlFake{status: control.Status{ProcessID: 42, Phase: model.PhaseReady, Version: "1.2.3"}}
	application.dependencies.Gaming = fakeGamingHost{inventory: host.GamingInventory{DesktopStatus: host.DesktopStatusRunning, DockerReachable: true}}
	application.dependencies.Doctor = &doctorInspectorFake{checks: []DoctorCheck{{Name: "environment", Healthy: true, Detail: "verified"}}}

	if code := application.Run(context.Background(), []string{"host", "doctor"}); code != ExitDegraded {
		t.Fatalf("doctor exit code = %d, want %d; output:\n%s", code, ExitDegraded, out.String())
	}
	if !strings.Contains(out.String(), "[FAIL] github-listener/organization") {
		t.Fatalf("doctor did not fail the acknowledged-but-starved listener:\n%s", out.String())
	}
	if !strings.Contains(out.String(), "desiredWorkers=3") || !strings.Contains(out.String(), "capacity=0") {
		t.Fatalf("listener detail missing desired/planned vs acknowledged capacity:\n%s", out.String())
	}
}

func TestDoctorAllowsAcknowledgedZeroDuringPlannedDrain(t *testing.T) {
	t.Parallel()
	now := time.Date(2026, 7, 10, 12, 0, 0, 0, time.UTC)
	store := state.NewMemoryStore()
	_ = store.SaveDesired(context.Background(), model.DesiredState{SchemaVersion: 1, Mode: model.ModeEnabled, UpdatedAt: now})
	observed := healthyDoctorObserved(now, model.PhaseDraining)
	observed.Pools[0].CapacityAcknowledged = true
	observed.Pools[0].DesiredWorkers = 3
	observed.Pools[0].MaxCapacity = 0
	_ = store.SaveObserved(context.Background(), observed)
	application, out, _ := newTestApplication(t, "", store, nil)
	application.dependencies.Config = doctorTestConfig()
	application.dependencies.Now = func() time.Time { return now }
	application.dependencies.Control = doctorControlFake{status: control.Status{ProcessID: 42, Phase: model.PhaseDraining, Version: "1.2.3"}}
	application.dependencies.Gaming = fakeGamingHost{inventory: host.GamingInventory{DesktopStatus: host.DesktopStatusRunning, DockerReachable: true}}
	application.dependencies.Doctor = &doctorInspectorFake{checks: []DoctorCheck{{Name: "environment", Healthy: true, Detail: "verified"}}}

	code := application.Run(context.Background(), []string{"host", "doctor"})
	if code != ExitOK {
		t.Fatalf("doctor exit code = %d, want %d during planned drain\n%s", code, ExitOK, out.String())
	}
	if strings.Contains(out.String(), "[FAIL] github-listener/organization") {
		t.Fatalf("doctor treated planned quiesce as a starved listener:\n%s", out.String())
	}
}

func TestDoctorFailsCapacityStarvedWhenResourceConstrainedAndAllPoolsZero(t *testing.T) {
	t.Parallel()
	now := time.Date(2026, 7, 10, 12, 0, 0, 0, time.UTC)
	store := state.NewMemoryStore()
	_ = store.SaveDesired(context.Background(), model.DesiredState{SchemaVersion: 1, Mode: model.ModeEnabled, UpdatedAt: now})
	_ = store.SaveObserved(context.Background(), healthyDoctorObserved(now, model.PhaseResourceConstrained))
	application, out, _ := newTestApplication(t, "", store, nil)
	application.dependencies.Config = doctorTestConfig()
	application.dependencies.Now = func() time.Time { return now }
	application.dependencies.Control = doctorControlFake{status: control.Status{ProcessID: 42, Phase: model.PhaseResourceConstrained, Version: "1.2.3"}}
	application.dependencies.Gaming = fakeGamingHost{inventory: host.GamingInventory{DesktopStatus: host.DesktopStatusRunning, DockerReachable: true}}
	application.dependencies.Doctor = &doctorInspectorFake{checks: []DoctorCheck{{Name: "environment", Healthy: true, Detail: "verified"}}}

	if code := application.Run(context.Background(), []string{"host", "doctor"}); code != ExitDegraded {
		t.Fatalf("doctor exit code = %d, want %d; output:\n%s", code, ExitDegraded, out.String())
	}
	if !strings.Contains(out.String(), "[FAIL] capacity-starved") {
		t.Fatalf("doctor did not expose resource-constrained total starvation:\n%s", out.String())
	}
}

func TestDoctorDoesNotReportCapacityStarvedWhileWorkIsActive(t *testing.T) {
	t.Parallel()
	now := time.Date(2026, 7, 10, 12, 0, 0, 0, time.UTC)
	store := state.NewMemoryStore()
	_ = store.SaveDesired(context.Background(), model.DesiredState{SchemaVersion: 1, Mode: model.ModeEnabled, UpdatedAt: now})
	observed := healthyDoctorObserved(now, model.PhaseResourceConstrained)
	observed.Workers = []model.Worker{{ID: "busy", PoolID: "organization", State: model.WorkerBusy}}
	_ = store.SaveObserved(context.Background(), observed)
	application, out, _ := newTestApplication(t, "", store, nil)
	application.dependencies.Config = doctorTestConfig()
	application.dependencies.Now = func() time.Time { return now }
	application.dependencies.Control = doctorControlFake{status: control.Status{ProcessID: 42, Phase: model.PhaseResourceConstrained, Version: "1.2.3"}}
	application.dependencies.Gaming = fakeGamingHost{inventory: host.GamingInventory{DesktopStatus: host.DesktopStatusRunning, DockerReachable: true}}
	application.dependencies.Doctor = &doctorInspectorFake{checks: []DoctorCheck{{Name: "environment", Healthy: true, Detail: "verified"}}}

	code := application.Run(context.Background(), []string{"host", "doctor"})
	if code != ExitOK {
		t.Fatalf("doctor exit code = %d, want %d while busy work is preserved\n%s", code, ExitOK, out.String())
	}
	if strings.Contains(out.String(), "[FAIL] capacity-starved") {
		t.Fatalf("doctor reported starvation while a busy worker is active:\n%s", out.String())
	}
}

func TestDoctorDisabledModeStaysHealthyAndNamesPostRebootEnable(t *testing.T) {
	t.Parallel()
	now := time.Date(2026, 7, 10, 12, 0, 0, 0, time.UTC)
	store := state.NewMemoryStore()
	_ = store.SaveDesired(context.Background(), model.DesiredState{SchemaVersion: 1, Mode: model.ModeDisabled, UpdatedAt: now})
	_ = store.SaveObserved(context.Background(), healthyDoctorObserved(now, model.PhaseDisabled))
	application, out, _ := newTestApplication(t, "", store, nil)
	application.dependencies.Config = doctorTestConfig()
	application.dependencies.Now = func() time.Time { return now }
	application.dependencies.Control = doctorControlFake{status: control.Status{ProcessID: 42, Phase: model.PhaseDisabled, Version: "1.2.3"}}
	application.dependencies.Gaming = fakeGamingHost{inventory: host.GamingInventory{DesktopStatus: host.DesktopStatusStopped}}
	application.dependencies.Doctor = &doctorInspectorFake{checks: []DoctorCheck{{Name: "environment", Healthy: true, Detail: "verified"}}}

	if code := application.Run(context.Background(), []string{"host", "doctor", "--json"}); code != ExitOK {
		t.Fatalf("doctor exit code = %d, want healthy disabled mode; output:\n%s", code, out.String())
	}
	var result struct {
		Checks []DoctorCheck `json:"checks"`
	}
	if err := json.Unmarshal(out.Bytes(), &result); err != nil {
		t.Fatalf("decode doctor JSON: %v\n%s", err, out.String())
	}
	check := doctorCheckNamed(t, result.Checks, "desired-state")
	if !check.Healthy {
		t.Fatalf("desired-state = %#v, want healthy for an intentional disable", check)
	}
	if !strings.Contains(check.Detail, "host enable") || !strings.Contains(check.Detail, "reboot") || !strings.Contains(check.Detail, "desired.json") {
		t.Fatalf("desired-state detail = %q, want host enable and reboot persistence", check.Detail)
	}
}

func TestDoctorEnabledModeDoesNotRequireHostEnable(t *testing.T) {
	t.Parallel()
	now := time.Date(2026, 7, 10, 12, 0, 0, 0, time.UTC)
	store := state.NewMemoryStore()
	_ = store.SaveDesired(context.Background(), model.DesiredState{SchemaVersion: 1, Mode: model.ModeEnabled, UpdatedAt: now})
	_ = store.SaveObserved(context.Background(), healthyDoctorObserved(now, model.PhaseReady))
	application, out, _ := newTestApplication(t, "", store, nil)
	application.dependencies.Config = doctorTestConfig()
	application.dependencies.Now = func() time.Time { return now }
	application.dependencies.Control = doctorControlFake{status: control.Status{ProcessID: 42, Phase: model.PhaseReady, Version: "1.2.3"}}
	application.dependencies.Gaming = fakeGamingHost{inventory: host.GamingInventory{DesktopStatus: host.DesktopStatusRunning, DockerReachable: true}}
	application.dependencies.Doctor = &doctorInspectorFake{checks: []DoctorCheck{{Name: "environment", Healthy: true, Detail: "verified"}}}

	if code := application.Run(context.Background(), []string{"host", "doctor", "--json"}); code != ExitOK {
		t.Fatalf("doctor exit code = %d, want healthy enabled mode; output:\n%s", code, out.String())
	}
	var result struct {
		Checks []DoctorCheck `json:"checks"`
	}
	if err := json.Unmarshal(out.Bytes(), &result); err != nil {
		t.Fatalf("decode doctor JSON: %v\n%s", err, out.String())
	}
	check := doctorCheckNamed(t, result.Checks, "desired-state")
	if !check.Healthy || check.Detail != string(model.ModeEnabled) {
		t.Fatalf("desired-state = %#v, want healthy detail %q", check, model.ModeEnabled)
	}
	if strings.Contains(check.Detail, "host enable") || strings.Contains(check.Detail, "reboot") {
		t.Fatalf("enabled mode was told to enable or persist across reboot: %q", check.Detail)
	}
}

func TestDoctorMissingDesiredStateSaysRebootDoesNotEnable(t *testing.T) {
	t.Parallel()
	now := time.Date(2026, 7, 10, 12, 0, 0, 0, time.UTC)
	store := state.NewMemoryStore()
	application, out, _ := newTestApplication(t, "", store, nil)
	application.dependencies.Config = doctorTestConfig()
	application.dependencies.Now = func() time.Time { return now }
	application.dependencies.Control = doctorControlFake{err: control.ErrUnavailable}
	application.dependencies.Gaming = fakeGamingHost{inventory: host.GamingInventory{DesktopStatus: host.DesktopStatusStopped}}
	application.dependencies.Doctor = &doctorInspectorFake{checks: []DoctorCheck{{Name: "environment", Healthy: true, Detail: "verified"}}}

	if code := application.Run(context.Background(), []string{"host", "doctor", "--json"}); code != ExitDegraded {
		t.Fatalf("doctor exit code = %d, want degraded while desired state is missing; output:\n%s", code, out.String())
	}
	var result struct {
		Checks []DoctorCheck `json:"checks"`
	}
	if err := json.Unmarshal(out.Bytes(), &result); err != nil {
		t.Fatalf("decode doctor JSON: %v\n%s", err, out.String())
	}
	check := doctorCheckNamed(t, result.Checks, "desired-state")
	if check.Healthy || !strings.Contains(check.Detail, "run host enable, disable, or game") || !strings.Contains(check.Detail, "reboot does not enable") {
		t.Fatalf("desired-state = %#v, want uninitialized guidance that a reboot does not enable", check)
	}
}

func TestDoctorWarnsOnLowMemoryZeroSwapPoolsWithoutDegradingExitCode(t *testing.T) {
	t.Parallel()
	const (
		twoGiB   = config.ByteSize(2 << 30)
		threeGiB = config.ByteSize(3 << 30)
		fourGiB  = config.ByteSize(4 << 30)
		midMiB   = config.ByteSize(1536 << 20)
	)
	twoGiBOverride := twoGiB
	threeGiBOverride := threeGiB
	fourGiBOverride := fourGiB
	midMiBOverride := midMiB

	for _, tc := range []struct {
		name           string
		defaults       config.Worker
		targets        []config.Target
		wantWarnPools  map[string]string
		wantCleanPools []string
	}{
		{
			name:          "inherited-2gib-zero-swap",
			defaults:      config.Worker{Memory: twoGiB, MemorySwap: twoGiB},
			targets:       []config.Target{{ID: "organization"}},
			wantWarnPools: map[string]string{"organization": "memory=2GiB memorySwap=2GiB"},
		},
		{
			name:          "sub-2gib-zero-swap",
			defaults:      config.Worker{Memory: fourGiB, MemorySwap: fourGiB},
			targets:       []config.Target{{ID: "small", Resources: config.TargetResources{Worker: &config.WorkerOverrides{Memory: &midMiBOverride, MemorySwap: &midMiBOverride}}}},
			wantWarnPools: map[string]string{"small": "memory=1536MiB memorySwap=1536MiB"},
		},
		{
			name:     "mixed-global-and-overrides",
			defaults: config.Worker{Memory: twoGiB, MemorySwap: twoGiB},
			targets: []config.Target{
				{ID: "default-pool"},
				{ID: "review-pool", Resources: config.TargetResources{Worker: &config.WorkerOverrides{Memory: &fourGiBOverride, MemorySwap: &fourGiBOverride}}},
				{ID: "swap-headroom", Resources: config.TargetResources{Worker: &config.WorkerOverrides{MemorySwap: &threeGiBOverride}}},
			},
			wantWarnPools:  map[string]string{"default-pool": "memory=2GiB memorySwap=2GiB"},
			wantCleanPools: []string{"review-pool", "swap-headroom"},
		},
		{
			name:     "global-4gib-with-2gib-override",
			defaults: config.Worker{Memory: fourGiB, MemorySwap: fourGiB},
			targets: []config.Target{
				{ID: "large-pool"},
				{ID: "tight-pool", Resources: config.TargetResources{Worker: &config.WorkerOverrides{Memory: &twoGiBOverride, MemorySwap: &twoGiBOverride}}},
			},
			wantWarnPools:  map[string]string{"tight-pool": "memory=2GiB memorySwap=2GiB"},
			wantCleanPools: []string{"large-pool"},
		},
		{
			name:           "above-2gib-boundary-zero-swap-is-clean",
			defaults:       config.Worker{Memory: twoGiB + 1, MemorySwap: twoGiB + 1},
			targets:        []config.Target{{ID: "just-over"}},
			wantCleanPools: []string{"just-over"},
		},
		{
			name:           "2gib-with-swap-headroom-is-clean",
			defaults:       config.Worker{Memory: twoGiB, MemorySwap: threeGiB},
			targets:        []config.Target{{ID: "with-swap"}},
			wantCleanPools: []string{"with-swap"},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			now := time.Date(2026, 7, 10, 12, 0, 0, 0, time.UTC)
			cfg := doctorTestConfig()
			cfg.Resources.Worker = tc.defaults
			cfg.GitHub.Targets = tc.targets
			observed := healthyDoctorObserved(now, model.PhaseDisabled)
			observed.Pools = make([]model.PoolObservation, 0, len(tc.targets))
			for _, target := range tc.targets {
				observed.Pools = append(observed.Pools, model.PoolObservation{
					ID: target.ID, ScaleSetID: 42, ListenerID: "listener", CapacityAcknowledged: true, UpdatedAt: now,
				})
			}

			runDoctor := func(extraArgs ...string) (int, string) {
				store := state.NewMemoryStore()
				_ = store.SaveDesired(context.Background(), model.DesiredState{SchemaVersion: 1, Mode: model.ModeDisabled, UpdatedAt: now})
				_ = store.SaveObserved(context.Background(), observed)
				application, out, _ := newTestApplication(t, "", store, nil)
				application.dependencies.Config = cfg
				application.dependencies.Now = func() time.Time { return now }
				application.dependencies.Control = doctorControlFake{status: control.Status{ProcessID: 42, Phase: model.PhaseDisabled, Version: "1.2.3"}}
				application.dependencies.Gaming = fakeGamingHost{inventory: host.GamingInventory{DesktopStatus: host.DesktopStatusStopped}}
				application.dependencies.Doctor = &doctorInspectorFake{checks: []DoctorCheck{{Name: "environment", Healthy: true, Detail: "verified"}}}
				args := append([]string{"host", "doctor"}, extraArgs...)
				return application.Run(context.Background(), args), out.String()
			}

			code, textOut := runDoctor()
			if code != ExitOK {
				t.Fatalf("text doctor exit code = %d, want %d; output:\n%s", code, ExitOK, textOut)
			}
			for poolID, wantFragment := range tc.wantWarnPools {
				wantPrefix := "[WARN] pool-memory-swap/" + poolID + ": "
				if !strings.Contains(textOut, wantPrefix) || !strings.Contains(textOut, wantFragment) {
					t.Fatalf("doctor output missing %q with %q:\n%s", wantPrefix, wantFragment, textOut)
				}
			}
			for _, poolID := range tc.wantCleanPools {
				if strings.Contains(textOut, "pool-memory-swap/"+poolID) {
					t.Fatalf("doctor unexpectedly warned on healthy pool %q:\n%s", poolID, textOut)
				}
			}

			jsonCode, jsonOut := runDoctor("--json")
			if jsonCode != ExitOK {
				t.Fatalf("json doctor exit code = %d, want %d; output:\n%s", jsonCode, ExitOK, jsonOut)
			}
			var result struct {
				Checks []DoctorCheck `json:"checks"`
			}
			if err := json.Unmarshal([]byte(jsonOut), &result); err != nil {
				t.Fatalf("decode doctor JSON: %v\n%s", err, jsonOut)
			}
			for poolID, wantFragment := range tc.wantWarnPools {
				check := doctorCheckNamed(t, result.Checks, "pool-memory-swap/"+poolID)
				if !check.Advisory || check.Healthy || check.Skipped || !strings.Contains(check.Detail, wantFragment) {
					t.Fatalf("pool-memory-swap/%s = %#v, want unhealthy advisory containing %q", poolID, check, wantFragment)
				}
			}
			for _, poolID := range tc.wantCleanPools {
				for _, check := range result.Checks {
					if check.Name == "pool-memory-swap/"+poolID {
						t.Fatalf("JSON doctor unexpectedly included %#v for healthy pool %q", check, poolID)
					}
				}
			}
		})
	}
}

func TestFormatByteSize(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		size config.ByteSize
		want string
	}{
		{0, "0B"},
		{512, "512B"},
		{1 << 10, "1KiB"},
		{1536 << 20, "1536MiB"},
		{2 << 30, "2GiB"},
		{(2 << 30) + 1, "2147483649B"},
	} {
		if got := formatByteSize(tc.size); got != tc.want {
			t.Fatalf("formatByteSize(%d) = %q, want %q", tc.size, got, tc.want)
		}
	}
}

func doctorTestConfig() config.Config {
	return config.Config{
		Controller: config.Controller{
			ReconcileInterval: config.Duration{Duration: 5 * time.Second},
			LocalProbeTimeout: config.Duration{Duration: time.Second},
			StartupTimeout:    config.Duration{Duration: time.Second},
		},
		GitHub: config.GitHub{
			RequestTimeout: config.Duration{Duration: 70 * time.Second},
			Retry: config.Retry{
				Maximum:     config.Duration{Duration: time.Minute},
				MaxAttempts: 6,
			},
			Targets: []config.Target{{ID: "organization"}},
		},
	}
}

func healthyDoctorObserved(now time.Time, phase model.Phase) model.ObservedState {
	return model.ObservedState{
		SchemaVersion: 1, Phase: phase, Version: "1.2.3", HeartbeatAt: now,
		Pools: []model.PoolObservation{{
			ID: "organization", ScaleSetID: 42, ListenerID: "listener", CapacityAcknowledged: true, UpdatedAt: now,
		}},
	}
}
