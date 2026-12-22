package statefs

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/melodic-software/ci-runner/internal/model"
	"github.com/melodic-software/ci-runner/internal/state"
)

type recordingACL struct {
	mu    sync.Mutex
	paths []string
}

type unlockErrorLocker struct{ err error }

type lockFailureLocker struct{ err error }

func (l lockFailureLocker) Lock(ctx context.Context) (func() error, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if l.err == nil {
		l.err = errors.New("state lock unavailable")
	}
	return nil, l.err
}

func (l unlockErrorLocker) Lock(ctx context.Context) (func() error, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	return func() error { return l.err }, nil
}

func (a *recordingACL) Harden(path string) error {
	a.mu.Lock()
	defer a.mu.Unlock()
	a.paths = append(a.paths, path)
	return nil
}

func newTestStore(t *testing.T) (*Store, string) {
	t.Helper()
	directory := filepath.Join(t.TempDir(), "state")
	locker, err := NewPlatformLocker(directory)
	if err != nil {
		t.Fatal(err)
	}
	store, err := New(directory, locker, &recordingACL{})
	if err != nil {
		t.Fatal(err)
	}
	return store, directory
}

func TestStoreRoundTripsDesiredAndObserved(t *testing.T) {
	store, _ := newTestStore(t)
	ctx := context.Background()
	now := time.Date(2026, 7, 9, 1, 2, 3, 0, time.UTC)
	capacity := 4
	desired := model.DesiredState{SchemaVersion: 1, Mode: model.ModeGaming, TemporaryCapacityOverride: &capacity, UpdatedAt: now}
	if err := store.SaveDesired(ctx, desired); err != nil {
		t.Fatalf("SaveDesired: %v", err)
	}
	gotDesired, err := store.LoadDesired(ctx)
	if err != nil {
		t.Fatalf("LoadDesired: %v", err)
	}
	if gotDesired.Mode != desired.Mode || *gotDesired.TemporaryCapacityOverride != capacity {
		t.Fatalf("desired mismatch: %#v", gotDesired)
	}
	observed := model.ObservedState{SchemaVersion: 1, Phase: model.PhaseGaming, HeartbeatAt: now, Version: "1.2.3"}
	if err := store.SaveObserved(ctx, observed); err != nil {
		t.Fatalf("SaveObserved: %v", err)
	}
	gotObserved, err := store.LoadObserved(ctx)
	if err != nil {
		t.Fatalf("LoadObserved: %v", err)
	}
	if gotObserved.Phase != model.PhaseGaming || gotObserved.Version != "1.2.3" {
		t.Fatalf("observed mismatch: %#v", gotObserved)
	}
	receipt := model.RestartReceipt{
		SchemaVersion: 1, RequestID: "restart-request-1", ProcessID: 1234,
		Version: "1.2.3", CompletedAt: now,
	}
	if err := store.SaveRestartReceipt(ctx, receipt); err != nil {
		t.Fatalf("SaveRestartReceipt: %v", err)
	}
	gotReceipt, err := store.LoadRestartReceipt(ctx)
	if err != nil {
		t.Fatalf("LoadRestartReceipt: %v", err)
	}
	if gotReceipt != receipt {
		t.Fatalf("restart receipt mismatch: %#v", gotReceipt)
	}
}

// Operators read observed.json in incidents: quiesceReason must appear under that
// exact key while draining, and be absent (not empty or "none") otherwise.
func TestObservedQuiesceReasonIsOnTheWireOnlyWhileDraining(t *testing.T) {
	tests := []struct {
		name       string
		observed   model.ObservedState
		wantOnWire bool
	}{
		{
			name: "draining",
			observed: model.ObservedState{
				SchemaVersion: 1, Phase: model.PhaseDraining, HeartbeatAt: time.Now().UTC(),
				QuiesceReason: model.QuiesceReasonAdvertisementBudgetExhausted,
			},
			wantOnWire: true,
		},
		{
			name:     "ready",
			observed: model.ObservedState{SchemaVersion: 1, Phase: model.PhaseReady, HeartbeatAt: time.Now().UTC()},
		},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			store, directory := newTestStore(t)
			ctx := context.Background()
			if err := store.SaveObserved(ctx, test.observed); err != nil {
				t.Fatalf("SaveObserved: %v", err)
			}

			contents, err := os.ReadFile(filepath.Join(directory, "observed.json"))
			if err != nil {
				t.Fatalf("read observed.json: %v", err)
			}
			if got := strings.Contains(string(contents), `"quiesceReason"`); got != test.wantOnWire {
				t.Fatalf("quiesceReason present = %v, want %v in %s", got, test.wantOnWire, contents)
			}

			loaded, err := store.LoadObserved(ctx)
			if err != nil {
				t.Fatalf("LoadObserved: %v", err)
			}
			if loaded.QuiesceReason != test.observed.QuiesceReason {
				t.Fatalf("quiesce reason = %q, want %q", loaded.QuiesceReason, test.observed.QuiesceReason)
			}
		})
	}
}

// After a rollback an older release reads a newer observed.json, so unknown keys
// (top-level and nested) must be ignored rather than quarantine the file.
func TestObservedToleratesFieldsFromANewerRelease(t *testing.T) {
	store, directory := newTestStore(t)
	ctx := context.Background()
	drainStarted := time.Date(2026, 7, 30, 1, 2, 3, 0, time.UTC)
	if err := store.SaveObserved(ctx, model.ObservedState{
		SchemaVersion:  1,
		Phase:          model.PhaseDraining,
		HeartbeatAt:    drainStarted.Add(time.Minute),
		DrainStartedAt: &drainStarted,
		Pools:          []model.PoolObservation{{ID: "pool-a", UpdatedAt: drainStarted}},
	}); err != nil {
		t.Fatalf("SaveObserved: %v", err)
	}

	path := filepath.Join(directory, "observed.json")
	contents, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("read observed.json: %v", err)
	}
	withFutureKeys := string(contents)
	for _, injection := range []struct{ after, key string }{
		{`"schemaVersion": 1,`, `"aTopLevelKeyThisReaderDoesNotKnow": {"shape": ["compound"]},`},
		{`"id": "pool-a",`, `"aPoolKeyThisReaderDoesNotKnow": 7,`},
	} {
		next := strings.Replace(withFutureKeys, injection.after, injection.after+injection.key, 1)
		if next == withFutureKeys {
			t.Fatalf("could not inject %s; the observed.json layout changed", injection.key)
		}
		withFutureKeys = next
	}
	if err := os.WriteFile(path, []byte(withFutureKeys), 0o600); err != nil {
		t.Fatalf("write observed.json: %v", err)
	}

	loaded, err := store.LoadObserved(ctx)
	if err != nil {
		t.Fatalf("LoadObserved rejected a file carrying keys from a newer release: %v", err)
	}
	if loaded.Phase != model.PhaseDraining {
		t.Fatalf("phase = %q, want %q", loaded.Phase, model.PhaseDraining)
	}
	if loaded.DrainStartedAt == nil || !loaded.DrainStartedAt.Equal(drainStarted) {
		t.Fatalf("drainStartedAt = %v, want %v; the drain clock must survive unknown keys", loaded.DrainStartedAt, drainStarted)
	}
	if len(loaded.Pools) != 1 || loaded.Pools[0].ID != "pool-a" {
		t.Fatalf("pools = %#v, want the persisted pool-a entry", loaded.Pools)
	}
}

// Tolerance covers unknown keys only: an unsupported schemaVersion is still
// rejected, and the trailer check still catches concatenated writes.
func TestObservedStillRejectsIncompatibleFiles(t *testing.T) {
	tests := []struct {
		name      string
		corrupt   func(contents string) string
		wantInErr string
	}{
		{
			name: "schema version bump",
			corrupt: func(contents string) string {
				return strings.Replace(contents, `"schemaVersion": 1,`, `"schemaVersion": 2,`, 1)
			},
			wantInErr: "unsupported schemaVersion 2",
		},
		{
			name:      "trailing JSON value",
			corrupt:   func(contents string) string { return contents + "{}\n" },
			wantInErr: "multiple JSON values",
		},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			store, directory := newTestStore(t)
			ctx := context.Background()
			if err := store.SaveObserved(ctx, model.ObservedState{
				SchemaVersion: 1, Phase: model.PhaseReady, HeartbeatAt: time.Date(2026, 7, 30, 1, 2, 3, 0, time.UTC),
			}); err != nil {
				t.Fatalf("SaveObserved: %v", err)
			}
			path := filepath.Join(directory, "observed.json")
			contents, err := os.ReadFile(path)
			if err != nil {
				t.Fatalf("read observed.json: %v", err)
			}
			corrupted := test.corrupt(string(contents))
			if corrupted == string(contents) {
				t.Fatal("corruption had no effect; the observed.json layout changed")
			}
			if err := os.WriteFile(path, []byte(corrupted), 0o600); err != nil {
				t.Fatalf("write observed.json: %v", err)
			}
			_, err = store.LoadObserved(ctx)
			if err == nil {
				t.Fatal("LoadObserved accepted an incompatible file")
			}
			if !strings.Contains(err.Error(), test.wantInErr) {
				t.Fatalf("LoadObserved error = %v, want it to contain %q", err, test.wantInErr)
			}
			if !errors.Is(err, state.ErrCorruptObserved) {
				t.Fatalf("LoadObserved error = %v, want state.ErrCorruptObserved", err)
			}
		})
	}
}

func TestLoadObservedTransientFailuresAreNotCorrupt(t *testing.T) {
	t.Parallel()
	now := time.Date(2026, 7, 30, 1, 2, 3, 0, time.UTC)
	valid := model.ObservedState{SchemaVersion: 1, Phase: model.PhaseReady, HeartbeatAt: now}

	t.Run("lock failure", func(t *testing.T) {
		t.Parallel()
		directory := filepath.Join(t.TempDir(), "state")
		lockErr := errors.New("sharing violation")
		store, err := New(directory, lockFailureLocker{err: lockErr}, &recordingACL{})
		if err != nil {
			t.Fatal(err)
		}
		if err := os.MkdirAll(directory, 0o700); err != nil {
			t.Fatal(err)
		}
		contents := []byte(`{"schemaVersion":1,"phase":"ready","heartbeatAt":"2026-07-30T01:02:03Z"}` + "\n")
		if err := os.WriteFile(filepath.Join(directory, observedFilename), contents, 0o600); err != nil {
			t.Fatal(err)
		}
		_, err = store.LoadObserved(context.Background())
		if err == nil {
			t.Fatal("LoadObserved succeeded despite lock failure")
		}
		if errors.Is(err, state.ErrCorruptObserved) {
			t.Fatalf("lock failure was classified as corruption: %v", err)
		}
		if !strings.Contains(err.Error(), "lock state") {
			t.Fatalf("LoadObserved error = %v, want lock failure", err)
		}
	})

	t.Run("open failure on valid file", func(t *testing.T) {
		t.Parallel()
		store, directory := newTestStore(t)
		if err := store.SaveObserved(context.Background(), valid); err != nil {
			t.Fatalf("SaveObserved: %v", err)
		}
		path := filepath.Join(directory, observedFilename)
		release, err := blockObservedOpen(path)
		if err != nil {
			t.Fatalf("block observed open: %v", err)
		}
		defer release()

		_, err = store.LoadObserved(context.Background())
		if err == nil {
			t.Fatal("LoadObserved succeeded despite open failure")
		}
		if errors.Is(err, state.ErrCorruptObserved) {
			t.Fatalf("open failure was classified as corruption: %v", err)
		}
	})
}

func TestStoreRejectsInvalidRestartReceipts(t *testing.T) {
	t.Parallel()
	store, _ := newTestStore(t)
	valid := model.RestartReceipt{
		SchemaVersion: 1, RequestID: "request-1", ProcessID: 42,
		Version: "1.2.3", CompletedAt: time.Now().UTC(),
	}
	tests := map[string]func(*model.RestartReceipt){
		"schema":     func(value *model.RestartReceipt) { value.SchemaVersion = 0 },
		"request ID": func(value *model.RestartReceipt) { value.RequestID = "bad request" },
		"process ID": func(value *model.RestartReceipt) { value.ProcessID = 0 },
		"version":    func(value *model.RestartReceipt) { value.Version = "" },
		"completion": func(value *model.RestartReceipt) { value.CompletedAt = time.Time{} },
	}
	for name, mutate := range tests {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			value := valid
			mutate(&value)
			if err := store.SaveRestartReceipt(context.Background(), value); err == nil {
				t.Fatal("invalid restart receipt was accepted")
			}
		})
	}
}

func TestStoreRoundTripsUnregisteredWorkerState(t *testing.T) {
	t.Parallel()
	store, _ := newTestStore(t)
	now := time.Date(2026, 7, 12, 8, 0, 0, 0, time.UTC)
	observed := model.ObservedState{
		SchemaVersion: 1,
		Phase:         model.PhaseDegraded,
		HeartbeatAt:   now,
		Workers: []model.Worker{{
			ID: "container-1", PoolID: "org", Name: "runner-1", RunnerID: 42,
			State: model.WorkerUnregistered, StartedAt: now.Add(-time.Minute),
		}},
	}
	if err := store.SaveObserved(context.Background(), observed); err != nil {
		t.Fatalf("SaveObserved unregistered worker: %v", err)
	}
	loaded, err := store.LoadObserved(context.Background())
	if err != nil {
		t.Fatalf("LoadObserved unregistered worker: %v", err)
	}
	if len(loaded.Workers) != 1 || loaded.Workers[0].State != model.WorkerUnregistered || loaded.Workers[0].RunnerID != 42 {
		t.Fatalf("unregistered worker did not round trip: %#v", loaded.Workers)
	}
}

func TestObservedGateKeepsPendingCPUClosureAcrossRestart(t *testing.T) {
	t.Parallel()
	store, directory := newTestStore(t)
	want := model.ResourceGateState{
		Blocked: true, Reason: model.ResourceGateReasonInvalidObservation, CPUClosurePending: true,
	}
	if err := store.SaveObserved(context.Background(), model.ObservedState{
		SchemaVersion: 1, Phase: model.PhaseResourceConstrained,
		HeartbeatAt: time.Date(2026, 7, 9, 1, 2, 3, 0, time.UTC), ResourceGate: want,
	}); err != nil {
		t.Fatal(err)
	}
	loaded, err := store.LoadObserved(context.Background())
	if err != nil || loaded.ResourceGate != want {
		t.Fatalf("restarted gate = %#v, %v; want %#v", loaded.ResourceGate, err, want)
	}

	withoutField := `{"schemaVersion":1,"phase":"resource-constrained","heartbeatAt":"2026-07-09T01:02:03Z","resourceGate":{"blocked":true,"reason":"invalid-observation"}}`
	if err := os.WriteFile(filepath.Join(directory, observedFilename), []byte(withoutField), 0o600); err != nil {
		t.Fatal(err)
	}
	loaded, err = store.LoadObserved(context.Background())
	if err != nil || !loaded.ResourceGate.Blocked || loaded.ResourceGate.CPUClosurePending {
		t.Fatalf("gate from a file without the field = %#v, %v", loaded.ResourceGate, err)
	}
}

func TestStoreRejectsUnknownFieldsAndMultipleValues(t *testing.T) {
	store, directory := newTestStore(t)
	if err := os.MkdirAll(directory, 0o700); err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(directory, desiredFilename)
	for name, value := range map[string]string{
		"unknown":  `{"schemaVersion":1,"mode":"enabled","updatedAt":"2026-07-09T01:02:03Z","surprise":true}`,
		"multiple": `{"schemaVersion":1,"mode":"enabled","updatedAt":"2026-07-09T01:02:03Z"} {}`,
	} {
		t.Run(name, func(t *testing.T) {
			if err := os.WriteFile(path, []byte(value), 0o600); err != nil {
				t.Fatal(err)
			}
			if _, err := store.LoadDesired(context.Background()); err == nil {
				t.Fatal("expected strict JSON rejection")
			}
		})
	}
}

func TestStoreMapsMissingFileToStateNotFound(t *testing.T) {
	store, _ := newTestStore(t)
	_, err := store.LoadDesired(context.Background())
	if !errors.Is(err, state.ErrNotFound) {
		t.Fatalf("got %v, want state.ErrNotFound", err)
	}
}

func TestStoreNeverLeavesTemporaryStateFiles(t *testing.T) {
	store, directory := newTestStore(t)
	desired := model.DesiredState{SchemaVersion: 1, Mode: model.ModeEnabled, UpdatedAt: time.Now().UTC()}
	for range 5 {
		if err := store.SaveDesired(context.Background(), desired); err != nil {
			t.Fatal(err)
		}
	}
	entries, err := os.ReadDir(directory)
	if err != nil {
		t.Fatal(err)
	}
	for _, entry := range entries {
		if strings.HasPrefix(entry.Name(), ".desired.json-") {
			t.Fatalf("temporary file was not removed: %s", entry.Name())
		}
	}
}

func TestStorePropagatesUnlockFailures(t *testing.T) {
	unlockErr := errors.New("native mutex release failed")
	directory := filepath.Join(t.TempDir(), "state")
	store, err := New(directory, unlockErrorLocker{err: unlockErr}, &recordingACL{})
	if err != nil {
		t.Fatal(err)
	}

	if _, err := store.LoadDesired(context.Background()); !errors.Is(err, state.ErrNotFound) || !errors.Is(err, unlockErr) {
		t.Fatalf("missing-state error = %v, want state.ErrNotFound joined with unlock failure", err)
	}
	desired := model.DesiredState{SchemaVersion: 1, Mode: model.ModeEnabled, UpdatedAt: time.Now().UTC()}
	if err := store.SaveDesired(context.Background(), desired); !errors.Is(err, unlockErr) {
		t.Fatalf("SaveDesired error = %v, want unlock failure", err)
	}
	if _, err := os.Stat(filepath.Join(directory, desiredFilename)); err != nil {
		t.Fatalf("state file was not committed before unlock failure: %v", err)
	}
}

func TestQuarantineObservedPreservesExactEvidenceUntilAtomicRecovery(t *testing.T) {
	store, directory := newTestStore(t)
	if err := os.MkdirAll(directory, 0o700); err != nil {
		t.Fatal(err)
	}
	corrupt := []byte(`{"schemaVersion":1,"phase":`)
	source := filepath.Join(directory, observedFilename)
	if err := os.WriteFile(source, corrupt, 0o600); err != nil {
		t.Fatal(err)
	}
	if err := store.QuarantineObserved(context.Background()); err != nil {
		t.Fatal(err)
	}
	stillCorrupt, err := os.ReadFile(source)
	if err != nil || string(stillCorrupt) != string(corrupt) {
		t.Fatalf("source changed before recovery: bytes=%q err=%v", stillCorrupt, err)
	}
	matches, err := filepath.Glob(filepath.Join(directory, "observed.corrupt-*.json"))
	if err != nil || len(matches) != 1 {
		t.Fatalf("quarantine matches=%v err=%v", matches, err)
	}
	evidence, err := os.ReadFile(matches[0])
	if err != nil || string(evidence) != string(corrupt) {
		t.Fatalf("evidence=%q err=%v", evidence, err)
	}
	recovered := model.ObservedState{SchemaVersion: 1, Phase: model.PhaseDegraded, HeartbeatAt: time.Now().UTC()}
	if err := store.SaveObserved(context.Background(), recovered); err != nil {
		t.Fatal(err)
	}
	if _, err := store.LoadObserved(context.Background()); err != nil {
		t.Fatal(err)
	}
	evidence, err = os.ReadFile(matches[0])
	if err != nil || string(evidence) != string(corrupt) {
		t.Fatalf("recovery lost quarantined evidence: %q err=%v", evidence, err)
	}
}

func TestQuarantineObservedKeepsOnlyTheFiveNewestEvidenceFiles(t *testing.T) {
	store, directory := newTestStore(t)
	if err := os.MkdirAll(directory, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(directory, observedFilename), []byte(`{"phase":`), 0o600); err != nil {
		t.Fatal(err)
	}
	older := []string{
		"observed.corrupt-20200101T000000.000000000Z-0.json",
		"observed.corrupt-20200102T000000.000000000Z-2.json",
		"observed.corrupt-20200102T000000.000000000Z-10.json",
		"observed.corrupt-20200103T000000.000000000Z-0.json",
		"observed.corrupt-20200104T000000.000000000Z-0.json",
		"observed.corrupt-20200105T000000.000000000Z-0.json",
	}
	unrelated := []string{"observed.corrupt-notes.txt", "observed.corrupt-zzz-0.json"}
	for _, name := range append(slices.Clone(older), unrelated...) {
		if err := os.WriteFile(filepath.Join(directory, name), []byte("old"), 0o600); err != nil {
			t.Fatal(err)
		}
	}

	if err := store.QuarantineObserved(context.Background()); err != nil {
		t.Fatal(err)
	}

	matches, err := filepath.Glob(filepath.Join(directory, "observed.corrupt-20*.json"))
	if err != nil {
		t.Fatal(err)
	}
	if len(matches) != 5 {
		t.Fatalf("7 evidence files after quarantine must prune to the 5 newest, got %d: %v", len(matches), matches)
	}
	for _, pruned := range older[:2] {
		if _, err := os.Stat(filepath.Join(directory, pruned)); !errors.Is(err, os.ErrNotExist) {
			t.Fatalf("the two oldest evidence files must be pruned, %s stat error = %v", pruned, err)
		}
	}
	for _, kept := range append(slices.Clone(older[2:]), unrelated...) {
		if _, err := os.Stat(filepath.Join(directory, kept)); err != nil {
			t.Fatalf("%s must survive pruning: %v", kept, err)
		}
	}
}

func TestQuarantineObservedLinksUnchangedCorruptionOnce(t *testing.T) {
	store, directory := newTestStore(t)
	if err := os.MkdirAll(directory, 0o700); err != nil {
		t.Fatal(err)
	}
	source := filepath.Join(directory, observedFilename)
	if err := os.WriteFile(source, []byte(`{"phase":`), 0o600); err != nil {
		t.Fatal(err)
	}
	for range 3 {
		if err := store.QuarantineObserved(context.Background()); err != nil {
			t.Fatal(err)
		}
	}
	matches, err := filepath.Glob(filepath.Join(directory, "observed.corrupt-*.json"))
	if err != nil || len(matches) != 1 {
		t.Fatalf("three quarantines of one unchanged corrupt file must keep one evidence link, matches=%v err=%v", matches, err)
	}

	if err := os.Remove(source); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(source, []byte(`{"heartbeatAt":`), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := store.QuarantineObserved(context.Background()); err != nil {
		t.Fatal(err)
	}
	matches, err = filepath.Glob(filepath.Join(directory, "observed.corrupt-*.json"))
	if err != nil || len(matches) != 2 {
		t.Fatalf("a distinct corruption must get its own evidence link, matches=%v err=%v", matches, err)
	}
}

type failFirstHardenACL struct {
	calls []string
}

func (a *failFirstHardenACL) Harden(path string) error {
	a.calls = append(a.calls, path)
	if len(a.calls) == 1 {
		return errors.New("acl unavailable")
	}
	return nil
}

func TestQuarantineObservedHardensAReusedLinkAfterAFailedAttempt(t *testing.T) {
	directory := filepath.Join(t.TempDir(), "state")
	locker, err := NewPlatformLocker(directory)
	if err != nil {
		t.Fatal(err)
	}
	acl := &failFirstHardenACL{}
	store, err := New(directory, locker, acl)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(directory, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(directory, observedFilename), []byte(`{"phase":`), 0o600); err != nil {
		t.Fatal(err)
	}

	if err := store.QuarantineObserved(context.Background()); err == nil {
		t.Fatal("a quarantine whose evidence could not be secured must fail")
	}
	matches, err := filepath.Glob(filepath.Join(directory, "observed.corrupt-*.json"))
	if err != nil || len(matches) != 1 {
		t.Fatalf("the failed attempt should leave its evidence link behind, matches=%v err=%v", matches, err)
	}

	if err := store.QuarantineObserved(context.Background()); err != nil {
		t.Fatalf("a retry should secure the existing link and succeed: %v", err)
	}
	if len(acl.calls) != 2 || acl.calls[1] != matches[0] {
		t.Fatalf("the retry must harden the reused evidence link %s before reporting success, hardened=%v", matches[0], acl.calls)
	}
}

func TestQuarantineObservedNeverPrunesTheEvidenceItJustCreated(t *testing.T) {
	store, directory := newTestStore(t)
	if err := os.MkdirAll(directory, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(directory, observedFilename), []byte(`{"phase":`), 0o600); err != nil {
		t.Fatal(err)
	}
	future := []string{
		"observed.corrupt-20990101T000000.000000000Z-0.json",
		"observed.corrupt-20990102T000000.000000000Z-0.json",
		"observed.corrupt-20990103T000000.000000000Z-0.json",
		"observed.corrupt-20990104T000000.000000000Z-0.json",
		"observed.corrupt-20990105T000000.000000000Z-0.json",
	}
	for _, name := range future {
		if err := os.WriteFile(filepath.Join(directory, name), []byte("old"), 0o600); err != nil {
			t.Fatal(err)
		}
	}

	if err := store.QuarantineObserved(context.Background()); err != nil {
		t.Fatal(err)
	}

	created, err := filepath.Glob(filepath.Join(directory, "observed.corrupt-20[0-8]*.json"))
	if err != nil || len(created) != 1 {
		t.Fatalf("the evidence for the current corruption must survive pruning, matches=%v err=%v", created, err)
	}
	if _, err := os.Stat(filepath.Join(directory, future[0])); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("the oldest future-stamped file must give up its slot, stat error = %v", err)
	}
}

func TestSaveRemovesStaleTemporariesOfTheSavedFileOnly(t *testing.T) {
	store, directory := newTestStore(t)
	if err := os.MkdirAll(directory, 0o700); err != nil {
		t.Fatal(err)
	}
	staleDesired := filepath.Join(directory, ".desired.json-1234567890")
	freshDesired := filepath.Join(directory, ".desired.json-9876543210")
	otherTemporary := filepath.Join(directory, ".observed.json-1234567890")
	for _, path := range []string{staleDesired, freshDesired, otherTemporary} {
		if err := os.WriteFile(path, []byte("crashed save"), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	twoDaysAgo := time.Now().Add(-48 * time.Hour)
	for _, path := range []string{staleDesired, otherTemporary} {
		if err := os.Chtimes(path, twoDaysAgo, twoDaysAgo); err != nil {
			t.Fatal(err)
		}
	}

	if err := store.SaveDesired(context.Background(), model.DesiredState{
		SchemaVersion: 1, Mode: model.ModeEnabled, UpdatedAt: time.Now().UTC(),
	}); err != nil {
		t.Fatal(err)
	}

	if _, err := os.Stat(staleDesired); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("a desired.json temporary aged 2 days must be removed by the next save, stat error = %v", err)
	}
	if _, err := os.Stat(freshDesired); err != nil {
		t.Fatalf("a desired.json temporary written just now may belong to a live writer and must survive: %v", err)
	}
	if _, err := os.Stat(otherTemporary); err != nil {
		t.Fatalf("saving desired.json must not touch observed.json temporaries: %v", err)
	}
	if _, err := os.Stat(filepath.Join(directory, desiredFilename)); err != nil {
		t.Fatalf("desired.json was not committed: %v", err)
	}
}
