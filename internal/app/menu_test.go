package app

import (
	"context"
	"testing"

	"github.com/melodic-software/ci-runner/internal/model"
	"github.com/melodic-software/ci-runner/internal/state"
)

func TestTemporaryCapacityDefaultsToDisabledAndSurvivesModeChange(t *testing.T) {
	t.Parallel()
	store := state.NewMemoryStore()
	application, _, _ := newTestApplication(t, "7\n", store, nil)
	for _, step := range []struct {
		run  func() int
		mode model.Mode
	}{
		{run: func() int { return application.temporaryCapacity(context.Background()) }, mode: model.ModeDisabled},
		{run: func() int { return application.enable(context.Background(), nil) }, mode: model.ModeEnabled},
	} {
		code := step.run()
		desired, err := store.LoadDesired(context.Background())
		if code != ExitOK || err != nil || desired.SchemaVersion != 1 || desired.Mode != step.mode ||
			desired.TemporaryCapacityOverride == nil || *desired.TemporaryCapacityOverride != 7 || !desired.UpdatedAt.Equal(application.dependencies.Now()) {
			t.Fatalf("exit code %d, desired = %#v, err = %v", code, desired, err)
		}
	}
}
