// Package statefs provides the durable filesystem implementation of the
// controller state.Store contract.
package statefs

import (
	"bytes"
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/melodic-software/ci-runner/internal/model"
	"github.com/melodic-software/ci-runner/internal/state"
)

const (
	desiredFilename  = "desired.json"
	observedFilename = "observed.json"
	restartFilename  = "restart-completed.json"
	maximumStateSize = 8 << 20

	corruptObservedPrefix = "observed.corrupt-"
	corruptObservedSuffix = ".json"
	corruptObservedKept   = 5
	corruptObservedLayout = "20060102T150405.000000000Z"
	staleTemporaryAge     = time.Hour
)

var restartRequestIDPattern = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._-]{0,127}$`)

var errLoadContent = errors.New("state load content")

type Locker interface {
	Lock(context.Context) (func() error, error)
}

type AccessController interface {
	Harden(string) error
}

// ReplaceFileAtomic and SyncDirectory expose the same platform durability
// primitives to other state files (notably jobs.json) without duplicating
// Windows MoveFileExW semantics.
func ReplaceFileAtomic(source, target string) error { return atomicReplace(source, target) }
func SyncDirectory(path string) error               { return syncDirectory(path) }

type unknownFieldPolicy int

const (
	rejectUnknownFields unknownFieldPolicy = iota
	ignoreUnknownFields
)

type Store struct {
	directory string
	locker    Locker
	acl       AccessController
}

func New(directory string, locker Locker, acl AccessController) (*Store, error) {
	if directory == "" {
		return nil, errors.New("state directory is required")
	}
	if !filepath.IsAbs(directory) {
		return nil, errors.New("state directory must be absolute")
	}
	if locker == nil || acl == nil {
		return nil, errors.New("state locker and access controller are required")
	}
	return &Store{directory: filepath.Clean(directory), locker: locker, acl: acl}, nil
}

func (s *Store) LoadDesired(ctx context.Context) (model.DesiredState, error) {
	var value model.DesiredState
	if err := s.load(ctx, desiredFilename, &value, rejectUnknownFields); err != nil {
		return model.DesiredState{}, err
	}
	if err := validateDesired(value); err != nil {
		return model.DesiredState{}, fmt.Errorf("invalid desired state: %w", err)
	}
	return value, nil
}

func (s *Store) SaveDesired(ctx context.Context, value model.DesiredState) error {
	if err := validateDesired(value); err != nil {
		return fmt.Errorf("invalid desired state: %w", err)
	}
	return s.save(ctx, desiredFilename, value)
}

func (s *Store) LoadObserved(ctx context.Context) (model.ObservedState, error) {
	var value model.ObservedState
	if err := s.load(ctx, observedFilename, &value, ignoreUnknownFields); err != nil {
		return model.ObservedState{}, classifyObservedLoadErr(err)
	}
	if err := validateObserved(value); err != nil {
		return model.ObservedState{}, fmt.Errorf("%w: invalid observed state: %w", state.ErrCorruptObserved, err)
	}
	return value, nil
}

func classifyObservedLoadErr(err error) error {
	if err == nil || errors.Is(err, state.ErrNotFound) {
		return err
	}
	if errors.Is(err, errLoadContent) {
		return fmt.Errorf("%w: %w", state.ErrCorruptObserved, err)
	}
	return err
}

func (s *Store) SaveObserved(ctx context.Context, value model.ObservedState) error {
	if err := validateObserved(value); err != nil {
		return fmt.Errorf("invalid observed state: %w", err)
	}
	return s.save(ctx, observedFilename, value)
}

func (s *Store) LoadRestartReceipt(ctx context.Context) (model.RestartReceipt, error) {
	var value model.RestartReceipt
	if err := s.load(ctx, restartFilename, &value, rejectUnknownFields); err != nil {
		return model.RestartReceipt{}, err
	}
	if err := validateRestartReceipt(value); err != nil {
		return model.RestartReceipt{}, fmt.Errorf("invalid restart receipt: %w", err)
	}
	return value, nil
}

func (s *Store) SaveRestartReceipt(ctx context.Context, value model.RestartReceipt) error {
	if err := validateRestartReceipt(value); err != nil {
		return fmt.Errorf("invalid restart receipt: %w", err)
	}
	return s.save(ctx, restartFilename, value)
}

// QuarantineObserved preserves the exact corrupt observed.json bytes as a
// same-volume hard link while leaving the source in place. Leaving the corrupt
// source until a later successful atomic SaveObserved means a crash can never
// turn recovery into an unsafe "state missing" startup.
func (s *Store) QuarantineObserved(ctx context.Context) (resultErr error) {
	if err := ctx.Err(); err != nil {
		return err
	}
	unlock, err := s.locker.Lock(ctx)
	if err != nil {
		return fmt.Errorf("lock state: %w", err)
	}
	defer func() {
		if unlockErr := unlock(); unlockErr != nil {
			resultErr = errors.Join(resultErr, fmt.Errorf("unlock state: %w", unlockErr))
		}
	}()
	source := filepath.Join(s.directory, observedFilename)
	sourceInfo, err := os.Stat(source)
	if err != nil {
		return fmt.Errorf("inspect corrupt observed state: %w", err)
	}
	existing, _ := s.listCorruptObservedEvidence()
	for _, preserved := range existing {
		info, statErr := os.Stat(filepath.Join(s.directory, preserved.name))
		if statErr == nil && os.SameFile(sourceInfo, info) {
			return s.secureCorruptObservedEvidence(filepath.Join(s.directory, preserved.name))
		}
	}
	stamp := time.Now().UTC().Format(corruptObservedLayout)
	var evidence string
	for attempt := range 100 {
		evidence = filepath.Join(s.directory, fmt.Sprintf("%s%s-%d%s", corruptObservedPrefix, stamp, attempt, corruptObservedSuffix))
		err = os.Link(source, evidence)
		if err == nil {
			break
		}
		if !errors.Is(err, os.ErrExist) {
			return fmt.Errorf("preserve corrupt observed state: %w", err)
		}
	}
	if err != nil {
		return errors.New("preserve corrupt observed state: unique evidence name exhausted")
	}
	if err := s.secureCorruptObservedEvidence(evidence); err != nil {
		return err
	}
	s.pruneCorruptObservedEvidenceBestEffort(filepath.Base(evidence))
	return nil
}

func (s *Store) secureCorruptObservedEvidence(evidence string) error {
	if err := s.acl.Harden(evidence); err != nil {
		return fmt.Errorf("secure corrupt observed evidence: %w", err)
	}
	if err := syncDirectory(s.directory); err != nil {
		return fmt.Errorf("flush corrupt observed evidence: %w", err)
	}
	return nil
}

type corruptObservedEvidence struct {
	name    string
	stamp   string
	attempt int
}

func (s *Store) listCorruptObservedEvidence() ([]corruptObservedEvidence, error) {
	entries, err := os.ReadDir(s.directory)
	if err != nil {
		return nil, fmt.Errorf("scan corrupt observed evidence: %w", err)
	}
	var evidence []corruptObservedEvidence
	for _, entry := range entries {
		if !entry.Type().IsRegular() {
			continue
		}
		if parsed, ok := parseCorruptObservedEvidence(entry.Name()); ok {
			evidence = append(evidence, parsed)
		}
	}
	return evidence, nil
}

func (s *Store) pruneCorruptObservedEvidenceBestEffort(created string) {
	evidence, err := s.listCorruptObservedEvidence()
	if err != nil {
		return
	}
	slices.SortFunc(evidence, func(a, b corruptObservedEvidence) int {
		if (a.name == created) != (b.name == created) {
			if a.name == created {
				return -1
			}
			return 1
		}
		if order := strings.Compare(b.stamp, a.stamp); order != 0 {
			return order
		}
		return cmp.Compare(b.attempt, a.attempt)
	})
	if len(evidence) <= corruptObservedKept {
		return
	}
	for _, stale := range evidence[corruptObservedKept:] {
		_ = os.Remove(filepath.Join(s.directory, stale.name))
	}
}

func parseCorruptObservedEvidence(name string) (corruptObservedEvidence, bool) {
	core, ok := strings.CutPrefix(name, corruptObservedPrefix)
	if !ok {
		return corruptObservedEvidence{}, false
	}
	core, ok = strings.CutSuffix(core, corruptObservedSuffix)
	if !ok {
		return corruptObservedEvidence{}, false
	}
	separator := strings.LastIndexByte(core, '-')
	if separator <= 0 {
		return corruptObservedEvidence{}, false
	}
	attempt, err := strconv.Atoi(core[separator+1:])
	if err != nil || attempt < 0 {
		return corruptObservedEvidence{}, false
	}
	if _, err := time.Parse(corruptObservedLayout, core[:separator]); err != nil {
		return corruptObservedEvidence{}, false
	}
	return corruptObservedEvidence{name: name, stamp: core[:separator], attempt: attempt}, true
}

func (s *Store) load(ctx context.Context, name string, destination any, unknown unknownFieldPolicy) (resultErr error) {
	if err := ctx.Err(); err != nil {
		return err
	}
	unlock, err := s.locker.Lock(ctx)
	if err != nil {
		return fmt.Errorf("lock state: %w", err)
	}
	defer func() {
		if unlockErr := unlock(); unlockErr != nil {
			resultErr = errors.Join(resultErr, fmt.Errorf("unlock state: %w", unlockErr))
		}
	}()

	file, err := os.Open(filepath.Join(s.directory, name))
	if errors.Is(err, os.ErrNotExist) {
		return state.ErrNotFound
	}
	if err != nil {
		return fmt.Errorf("open %s: %w", name, err)
	}
	defer func() {
		if closeErr := file.Close(); closeErr != nil {
			resultErr = errors.Join(resultErr, fmt.Errorf("close %s: %w", name, closeErr))
		}
	}()
	limited := io.LimitReader(file, maximumStateSize+1)
	contents, err := io.ReadAll(limited)
	if err != nil {
		return fmt.Errorf("read %s: %w", name, err)
	}
	if len(contents) > maximumStateSize {
		return fmt.Errorf("%w: %s exceeds the %d-byte safety limit", errLoadContent, name, maximumStateSize)
	}
	decoder := json.NewDecoder(bytes.NewReader(contents))
	if unknown == rejectUnknownFields {
		decoder.DisallowUnknownFields()
	}
	if err := decoder.Decode(destination); err != nil {
		return fmt.Errorf("%w: decode %s: %w", errLoadContent, name, err)
	}
	var trailer any
	if err := decoder.Decode(&trailer); !errors.Is(err, io.EOF) {
		if err == nil {
			return fmt.Errorf("%w: decode %s: multiple JSON values are not allowed", errLoadContent, name)
		}
		return fmt.Errorf("%w: decode %s trailer: %w", errLoadContent, name, err)
	}
	return nil
}

func (s *Store) save(ctx context.Context, name string, value any) (resultErr error) {
	if err := ctx.Err(); err != nil {
		return err
	}
	unlock, err := s.locker.Lock(ctx)
	if err != nil {
		return fmt.Errorf("lock state: %w", err)
	}
	defer func() {
		if unlockErr := unlock(); unlockErr != nil {
			resultErr = errors.Join(resultErr, fmt.Errorf("unlock state: %w", unlockErr))
		}
	}()

	if err := os.MkdirAll(s.directory, 0o700); err != nil {
		return fmt.Errorf("create state directory: %w", err)
	}
	if err := s.acl.Harden(s.directory); err != nil {
		return fmt.Errorf("secure state directory: %w", err)
	}
	encoded, err := json.MarshalIndent(value, "", "  ")
	if err != nil {
		return fmt.Errorf("encode %s: %w", name, err)
	}
	encoded = append(encoded, '\n')
	writeErr := DurableWrite{
		Directory:        s.directory,
		Target:           filepath.Join(s.directory, name),
		TemporaryPattern: temporaryPrefix(name) + "*",
		Mode:             0o600,
		HardenBeforeReplace: func(path string) error {
			if err := s.acl.Harden(path); err != nil {
				return fmt.Errorf("secure temporary %s: %w", name, err)
			}
			return nil
		},
		HardenAfterReplace: func(path string) error {
			if err := s.acl.Harden(path); err != nil {
				return fmt.Errorf("verify %s ACL: %w", name, err)
			}
			return nil
		},
		Labels: DurableWriteLabels{
			CreateTemporary: fmt.Sprintf("create temporary %s", name),
			SetMode:         fmt.Sprintf("set temporary %s permissions", name),
			Write:           fmt.Sprintf("write temporary %s", name),
			Flush:           fmt.Sprintf("flush temporary %s", name),
			Close:           fmt.Sprintf("close temporary %s", name),
			Replace:         fmt.Sprintf("replace %s atomically", name),
			FlushDirectory:  "flush state directory",
		},
	}.WriteBytes(encoded)
	if writeErr == nil {
		s.removeStaleTemporariesBestEffort(name, time.Now())
	}
	return writeErr
}

func temporaryPrefix(name string) string { return "." + name + "-" }

func (s *Store) removeStaleTemporariesBestEffort(name string, now time.Time) {
	entries, err := os.ReadDir(s.directory)
	if err != nil {
		return
	}
	prefix := temporaryPrefix(name)
	cutoff := now.Add(-staleTemporaryAge)
	for _, entry := range entries {
		if !entry.Type().IsRegular() || !strings.HasPrefix(entry.Name(), prefix) {
			continue
		}
		info, err := entry.Info()
		if err != nil || info.ModTime().After(cutoff) {
			continue
		}
		_ = os.Remove(filepath.Join(s.directory, entry.Name()))
	}
}

func validateDesired(value model.DesiredState) error {
	if value.SchemaVersion != 1 {
		return fmt.Errorf("unsupported schemaVersion %d", value.SchemaVersion)
	}
	if !value.Mode.Valid() {
		return fmt.Errorf("unsupported mode %q", value.Mode)
	}
	if value.TemporaryCapacityOverride != nil && *value.TemporaryCapacityOverride < 0 {
		return errors.New("temporaryCapacityOverride must not be negative")
	}
	if value.UpdatedAt.IsZero() {
		return errors.New("updatedAt is required")
	}
	return nil
}

func validateObserved(value model.ObservedState) error {
	if value.SchemaVersion != 1 {
		return fmt.Errorf("unsupported schemaVersion %d", value.SchemaVersion)
	}
	if !validPhase(value.Phase) {
		return fmt.Errorf("unsupported phase %q", value.Phase)
	}
	if value.HeartbeatAt.IsZero() {
		return errors.New("heartbeatAt is required")
	}
	workerIDs := make(map[string]struct{}, len(value.Workers))
	for _, worker := range value.Workers {
		if worker.ID == "" || worker.PoolID == "" {
			return errors.New("workers require id and poolId")
		}
		if _, duplicate := workerIDs[worker.ID]; duplicate {
			return fmt.Errorf("duplicate worker ID %q", worker.ID)
		}
		workerIDs[worker.ID] = struct{}{}
		switch worker.State {
		case model.WorkerStarting, model.WorkerIdle, model.WorkerBusy, model.WorkerUnregistered, model.WorkerExited:
		default:
			return fmt.Errorf("worker %q has unsupported state %q", worker.ID, worker.State)
		}
	}
	poolIDs := make(map[string]struct{}, len(value.Pools))
	for _, pool := range value.Pools {
		if pool.ID == "" {
			return errors.New("pools require id")
		}
		if _, duplicate := poolIDs[pool.ID]; duplicate {
			return fmt.Errorf("duplicate pool ID %q", pool.ID)
		}
		poolIDs[pool.ID] = struct{}{}
		if pool.TotalAssignedJobs < 0 || pool.MaxCapacity < 0 || pool.DrainServiceCapacity < 0 || pool.DesiredWorkers < 0 {
			return fmt.Errorf("pool %q contains a negative count", pool.ID)
		}
	}
	return nil
}

func validateRestartReceipt(value model.RestartReceipt) error {
	if value.SchemaVersion != 1 {
		return fmt.Errorf("unsupported schemaVersion %d", value.SchemaVersion)
	}
	if !restartRequestIDPattern.MatchString(value.RequestID) {
		return errors.New("requestId contains unsupported characters or is too long")
	}
	if value.ProcessID == 0 {
		return errors.New("pid is required")
	}
	if strings.TrimSpace(value.Version) == "" || len(value.Version) > 128 {
		return errors.New("version is required and must be at most 128 characters")
	}
	if value.CompletedAt.IsZero() {
		return errors.New("completedAt is required")
	}
	return nil
}

func validPhase(value model.Phase) bool {
	switch value {
	case model.PhaseStarting, model.PhaseReady, model.PhaseResourceConstrained,
		model.PhasePowerSuspended, model.PhaseDraining, model.PhaseDisabled,
		model.PhaseGaming, model.PhaseDegraded:
		return true
	default:
		return false
	}
}

var _ state.Store = (*Store)(nil)
