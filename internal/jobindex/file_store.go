package jobindex

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"sort"
	"time"

	statefs "github.com/melodic-software/ci-runner/internal/state/fs"
)

const (
	jobsFilename        = "jobs.json"
	maximumJobState     = 8 << 20
	maximumJobStateLoad = 4 * maximumJobState
)

type FileStore struct {
	directory string
	locker    statefs.Locker
	acl       AccessController
	now       func() time.Time
}

type AccessController interface {
	Harden(string) error
	Verify(string) error
}

// LockScope returns the platform-locker scope dedicated to the durable job
// index inside stateDirectory so jobs.json writes do not serialize against
// observed.json and desired.json checkpoints in the same directory.
func LockScope(stateDirectory string) string {
	return filepath.Join(filepath.Clean(stateDirectory), jobsFilename)
}

func NewFileStore(directory string, locker statefs.Locker, acl AccessController) (*FileStore, error) {
	if !filepath.IsAbs(directory) || locker == nil || acl == nil {
		return nil, errors.New("job index requires an absolute state directory, locker, and access controller")
	}
	return &FileStore{
		directory: filepath.Clean(directory), locker: locker, acl: acl,
		now: func() time.Time { return time.Now().UTC() },
	}, nil
}

func (s *FileStore) JobsStateDirectory() string { return s.directory }

func (s *FileStore) PruneTombstones(ctx context.Context, before time.Time) (removed int, resultErr error) {
	if before.IsZero() {
		return 0, errors.New("tombstone prune cutoff is required")
	}
	unlock, err := s.locker.Lock(ctx)
	if err != nil {
		return 0, fmt.Errorf("lock jobs index: %w", err)
	}
	defer func() { resultErr = errors.Join(resultErr, unlock()) }()
	catalog, err := s.loadUnlocked()
	if errors.Is(err, ErrNotFound) {
		return 0, nil
	}
	if err != nil {
		return 0, err
	}
	kept := catalog.Records[:0]
	for _, record := range catalog.Records {
		if record.TombstonedAt != nil && !record.TombstonedAt.After(before) {
			removed++
			continue
		}
		kept = append(kept, record)
	}
	if removed == 0 {
		return 0, nil
	}
	catalog.Records = kept
	if err := s.saveUnlocked(catalog); err != nil {
		return 0, err
	}
	return removed, nil
}

func (s *FileStore) Load(ctx context.Context) (Catalog, error) {
	unlock, err := s.locker.Lock(ctx)
	if err != nil {
		return Catalog{}, fmt.Errorf("lock jobs index: %w", err)
	}
	value, loadErr := s.loadUnlocked()
	return value, errors.Join(loadErr, unlock())
}

func (s *FileStore) FindByJobID(ctx context.Context, jobID string) (Record, error) {
	if jobID == "" {
		return Record{}, ErrNotFound
	}
	catalog, err := s.Load(ctx)
	if err != nil {
		return Record{}, err
	}
	for _, record := range catalog.Records {
		if record.JobID == jobID && record.TombstonedAt == nil {
			return record, nil
		}
	}
	return Record{}, ErrNotFound
}

func (s *FileStore) FindByRunner(ctx context.Context, poolID, runnerName string) (Record, error) {
	if poolID == "" || runnerName == "" {
		return Record{}, ErrNotFound
	}
	catalog, err := s.Load(ctx)
	if err != nil {
		return Record{}, err
	}
	for _, record := range catalog.Records {
		if record.PoolID == poolID && record.RunnerName == runnerName && record.TombstonedAt == nil {
			return record, nil
		}
	}
	return Record{}, ErrNotFound
}

func (s *FileStore) ActiveJob(ctx context.Context, poolID, runnerName string) (string, bool, error) {
	if poolID == "" || runnerName == "" {
		return "", false, nil
	}
	catalog, err := s.Load(ctx)
	if errors.Is(err, ErrNotFound) {
		return "", false, nil
	}
	if err != nil {
		return "", false, err
	}
	jobID, active := catalog.ActiveJob(poolID, runnerName)
	return jobID, active, nil
}

// ActiveJob reports the job a runner's live record holds and whether that
// job is still running.
func (c Catalog) ActiveJob(poolID, runnerName string) (string, bool) {
	if poolID == "" || runnerName == "" {
		return "", false
	}
	for _, record := range c.Records {
		if record.PoolID != poolID || record.RunnerName != runnerName || record.TombstonedAt != nil {
			continue
		}
		return record.JobID, record.JobID != "" && !record.JobStartedAt.IsZero() && record.CompletedAt.IsZero()
	}
	return "", false
}

func (s *FileStore) Upsert(ctx context.Context, patch Patch) (Record, error) {
	records, err := s.UpsertMany(ctx, []Patch{patch})
	if err != nil {
		return Record{}, err
	}
	return records[0], nil
}

// UpsertMany applies every patch under one lock and at most one save. A patch
// that fails to merge is skipped so it cannot block the rest; its error is
// returned alongside the saved results.
func (s *FileStore) UpsertMany(ctx context.Context, patches []Patch) (results []Record, resultErr error) {
	unlock, err := s.locker.Lock(ctx)
	if err != nil {
		return nil, fmt.Errorf("lock jobs index: %w", err)
	}
	defer func() { resultErr = errors.Join(resultErr, unlock()) }()
	catalog, err := s.loadUnlocked()
	if errors.Is(err, ErrNotFound) {
		catalog = Catalog{SchemaVersion: SchemaVersion}
	} else if err != nil {
		return nil, err
	}
	indexes := make(map[string]int, len(catalog.Records))
	for i, record := range catalog.Records {
		indexes[RecordKey(record.PoolID, record.RunnerName)] = i
	}
	now := s.now()
	results = make([]Record, len(patches))
	var mergeErrors []error
	changed := false
	for i, patch := range patches {
		key := RecordKey(patch.PoolID, patch.RunnerName)
		index, found := indexes[key]
		var current Record
		if found {
			current = catalog.Records[index]
		}
		merged, err := Merge(current, patch, now)
		if err != nil {
			mergeErrors = append(mergeErrors, err)
			continue
		}
		results[i] = merged
		if found && merged == current {
			continue
		}
		changed = true
		if found {
			catalog.Records[index] = merged
		} else {
			indexes[key] = len(catalog.Records)
			catalog.Records = append(catalog.Records, merged)
		}
	}
	if !changed {
		return results, errors.Join(mergeErrors...)
	}
	Sort(&catalog)
	if err := Validate(catalog); err != nil {
		return nil, fmt.Errorf("validate jobs index: %w", err)
	}
	if err := s.saveUnlocked(catalog); err != nil {
		return nil, err
	}
	return results, errors.Join(mergeErrors...)
}

func (s *FileStore) loadUnlocked() (Catalog, error) {
	contents, err := readCatalogBytes(filepath.Join(s.directory, jobsFilename))
	if errors.Is(err, os.ErrNotExist) {
		return Catalog{}, ErrNotFound
	}
	if err != nil {
		return Catalog{}, err
	}
	catalog, err := DecodeCatalog(contents)
	if err != nil {
		return Catalog{}, err
	}
	times, err := loadAssignTimes(s.directory)
	if err != nil {
		return Catalog{}, err
	}
	hydrateAssignTimes(&catalog, times)
	return catalog, nil
}

func readCatalogBytes(path string) (contents []byte, resultErr error) {
	file, err := os.Open(path)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return nil, err
		}
		return nil, fmt.Errorf("open jobs.json: %w", err)
	}
	defer func() {
		if closeErr := file.Close(); closeErr != nil {
			resultErr = errors.Join(resultErr, fmt.Errorf("close jobs.json: %w", closeErr))
		}
	}()
	contents, err = io.ReadAll(io.LimitReader(file, maximumJobStateLoad+1))
	if err != nil {
		return nil, fmt.Errorf("read jobs.json: %w", err)
	}
	return contents, nil
}

// DecodeCatalog strictly decodes one jobs.json document and validates it,
// enforcing the load safety limit. It performs no locking and no
// assign-times hydration.
func DecodeCatalog(contents []byte) (Catalog, error) {
	if len(contents) > maximumJobStateLoad {
		return Catalog{}, fmt.Errorf("jobs.json exceeds the %d-byte load safety limit", maximumJobStateLoad)
	}
	var catalog Catalog
	if err := decodeStrictJSON(contents, "jobs.json", &catalog); err != nil {
		return Catalog{}, err
	}
	if err := Validate(catalog); err != nil {
		return Catalog{}, fmt.Errorf("invalid jobs.json: %w", err)
	}
	return catalog, nil
}

func decodeStrictJSON(contents []byte, name string, value any) error {
	decoder := json.NewDecoder(bytes.NewReader(contents))
	decoder.DisallowUnknownFields()
	if err := decoder.Decode(value); err != nil {
		return fmt.Errorf("decode %s: %w", name, err)
	}
	var trailer any
	if err := decoder.Decode(&trailer); !errors.Is(err, io.EOF) {
		if err == nil {
			return fmt.Errorf("decode %s: multiple JSON values are not allowed", name)
		}
		return fmt.Errorf("decode %s trailer: %w", name, err)
	}
	return nil
}

func readSidecar(path, name string, value any) (found bool, err error) {
	file, err := os.Open(path)
	if errors.Is(err, os.ErrNotExist) {
		return false, nil
	}
	if err != nil {
		return false, fmt.Errorf("open %s: %w", name, err)
	}
	defer func() { _ = file.Close() }()
	contents, err := io.ReadAll(io.LimitReader(file, maximumJobState+1))
	if err != nil {
		return false, fmt.Errorf("read %s: %w", name, err)
	}
	if len(contents) > maximumJobState {
		return false, fmt.Errorf("%s exceeds the %d-byte cap", name, maximumJobState)
	}
	return true, decodeStrictJSON(contents, name, value)
}

func hardenAndVerify(acl AccessController, hardenLabel, verifyLabel string) func(string) error {
	return func(path string) error {
		if err := acl.Harden(path); err != nil {
			return fmt.Errorf("%s: %w", hardenLabel, err)
		}
		if err := acl.Verify(path); err != nil {
			return fmt.Errorf("%s: %w", verifyLabel, err)
		}
		return nil
	}
}

func (s *FileStore) saveUnlocked(catalog Catalog) error {
	if err := os.MkdirAll(s.directory, 0o700); err != nil {
		return fmt.Errorf("create jobs state directory: %w", err)
	}
	if err := s.acl.Harden(s.directory); err != nil {
		return fmt.Errorf("secure jobs state directory: %w", err)
	}
	if err := s.acl.Verify(s.directory); err != nil {
		return fmt.Errorf("verify jobs state directory ACL: %w", err)
	}
	encoded, dropped, err := encodeWithinCapacity(&catalog)
	if err != nil {
		return err
	}
	return statefs.DurableWrite{
		Directory:           s.directory,
		Target:              filepath.Join(s.directory, jobsFilename),
		TemporaryPattern:    ".jobs.json-*",
		Mode:                0o600,
		HardenBeforeReplace: hardenAndVerify(s.acl, "secure temporary jobs.json ACL", "verify temporary jobs.json ACL"),
		AfterReplace: func() error {
			appendDropJournal(s.directory, s.acl, dropped, s.now())
			return saveAssignTimesUnlocked(s.directory, s.acl, catalog)
		},
		HardenAfterReplace: hardenAndVerify(s.acl, "verify jobs.json ACL", "verify jobs.json ACL"),
		Labels: statefs.DurableWriteLabels{
			CreateTemporary: "create temporary jobs.json",
			SetMode:         "secure temporary jobs.json",
			Write:           "write temporary jobs.json",
			Flush:           "flush temporary jobs.json",
			Close:           "close temporary jobs.json",
			Replace:         "replace jobs.json atomically",
			FlushDirectory:  "flush jobs state directory",
		},
	}.WriteBytes(encoded)
}

func encodeWithinCapacity(catalog *Catalog) ([]byte, []Record, error) {
	var dropped []Record
	for {
		encoded, err := encodeCatalog(*catalog)
		if err != nil {
			return nil, nil, err
		}
		if len(encoded) <= maximumJobState {
			return encoded, dropped, nil
		}
		overshoot := len(encoded) - maximumJobState
		if compactOldestTombstones(catalog, overshoot, len(encoded)) != 0 {
			continue
		}
		if removed := compactOldestCompleted(catalog, overshoot, len(encoded)); len(removed) != 0 {
			dropped = append(dropped, removed...)
			continue
		}
		return nil, nil, fmt.Errorf("jobs.json exceeds the %d-byte safety limit with no tombstoned or completed records left to compact", maximumJobState)
	}
}

func encodeCatalog(catalog Catalog) ([]byte, error) {
	encoded, err := json.Marshal(catalog)
	if err != nil {
		return nil, fmt.Errorf("encode jobs.json: %w", err)
	}
	return append(encoded, '\n'), nil
}

func compactOldestTombstones(catalog *Catalog, overshootBytes, encodedBytes int) (removed int) {
	tombstoned := make([]int, 0, len(catalog.Records))
	for i, record := range catalog.Records {
		if record.TombstonedAt != nil {
			tombstoned = append(tombstoned, i)
		}
	}
	if len(tombstoned) == 0 {
		return 0
	}
	sort.Slice(tombstoned, func(a, b int) bool {
		left, right := catalog.Records[tombstoned[a]], catalog.Records[tombstoned[b]]
		if !left.TombstonedAt.Equal(*right.TombstonedAt) {
			return left.TombstonedAt.Before(*right.TombstonedAt)
		}
		if left.PoolID != right.PoolID {
			return left.PoolID < right.PoolID
		}
		return left.RunnerName < right.RunnerName
	})
	return len(compactOldestFirst(catalog, tombstoned, overshootBytes, encodedBytes))
}

func terminalTime(record Record) time.Time {
	if !record.FinalizedAt.IsZero() {
		return record.FinalizedAt
	}
	return record.CompletedAt
}

// CompactableUnderCapacityPressure reports whether a save that breaches
// the save cap may reclaim the record: tombstoned records (tier 1)
// and closed terminal records that are not still the durable active-job
// mapping (tier 2). A finalized record whose job completion has not arrived
// yet is still the mapping ActiveJob and worker enrichment rely on; evicting
// it would unmark a busy worker until the event lands. Records outside this
// predicate are the only ones that can permanently wedge index writes.
func CompactableUnderCapacityPressure(record Record) bool {
	if record.TombstonedAt != nil {
		return true
	}
	if record.Open || terminalTime(record).IsZero() {
		return false
	}
	return record.JobID == "" || record.JobStartedAt.IsZero() || !record.CompletedAt.IsZero()
}

func compactOldestCompleted(catalog *Catalog, overshootBytes, encodedBytes int) (removed []Record) {
	completed := make([]int, 0, len(catalog.Records))
	for i, record := range catalog.Records {
		if record.TombstonedAt != nil || !CompactableUnderCapacityPressure(record) {
			continue
		}
		completed = append(completed, i)
	}
	if len(completed) == 0 {
		return nil
	}
	sort.Slice(completed, func(a, b int) bool {
		left, right := catalog.Records[completed[a]], catalog.Records[completed[b]]
		leftTime, rightTime := terminalTime(left), terminalTime(right)
		if !leftTime.Equal(rightTime) {
			return leftTime.Before(rightTime)
		}
		if left.PoolID != right.PoolID {
			return left.PoolID < right.PoolID
		}
		return left.RunnerName < right.RunnerName
	})
	return compactOldestFirst(catalog, completed, overshootBytes, encodedBytes)
}

func compactOldestFirst(catalog *Catalog, oldestFirst []int, overshootBytes, encodedBytes int) (removed []Record) {
	averageRecordBytes := max(encodedBytes/len(catalog.Records), 1)
	quotient := overshootBytes / averageRecordBytes
	var dropCount int
	if quotient >= len(oldestFirst) {
		dropCount = len(oldestFirst)
	} else {
		dropCount = quotient + 1
	}
	drop := make(map[int]struct{})
	for _, index := range oldestFirst[:dropCount] {
		drop[index] = struct{}{}
	}
	kept := catalog.Records[:0]
	for i, record := range catalog.Records {
		if _, dropped := drop[i]; !dropped {
			kept = append(kept, record)
			continue
		}
		removed = append(removed, record)
	}
	catalog.Records = kept
	return removed
}

var _ Store = (*FileStore)(nil)
