package model

import "testing"

func TestPhaseValid(t *testing.T) {
	t.Parallel()
	for phase, want := range map[Phase]bool{
		PhaseStarting: true, PhaseReady: true, PhaseResourceConstrained: true, PhasePowerSuspended: true,
		PhaseDraining: true, PhaseDisabled: true, PhaseGaming: true, PhaseDegraded: true,
		"": false, "READY": false, "stopped": false,
	} {
		if got := phase.Valid(); got != want {
			t.Errorf("Phase(%q).Valid() = %t, want %t", phase, got, want)
		}
	}
}
