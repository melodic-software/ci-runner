package jobindex

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"time"

	statefs "github.com/melodic-software/ci-runner/internal/state/fs"
)

const (
	assignTimesFilename      = "runner-assign-times.json"
	assignTimesSchemaVersion = 1
)

// AssignTimesCatalog stores GitHub runner-assignment timestamps beside
// jobs.json. Schema-version-1 job records stay rollback-readable by older
// controllers that decode with DisallowUnknownFields; this sidecar is ignored
// by those releases and hydrated only by readers that know it.
type AssignTimesCatalog struct {
	SchemaVersion int               `json:"schemaVersion"`
	Entries       []AssignTimeEntry `json:"entries"`
}

type AssignTimeEntry struct {
	PoolID           string    `json:"poolId"`
	RunnerName       string    `json:"runnerName"`
	JobID            string    `json:"jobId,omitempty"`
	RunnerAssignedAt time.Time `json:"runnerAssignedAt"`
}

func loadAssignTimes(directory string) (AssignTimesCatalog, error) {
	path := filepath.Join(directory, assignTimesFilename)
	var catalog AssignTimesCatalog
	found, err := readSidecar(path, "assign-times sidecar", &catalog)
	if err != nil {
		return AssignTimesCatalog{}, err
	}
	if !found {
		return AssignTimesCatalog{SchemaVersion: assignTimesSchemaVersion}, nil
	}
	if catalog.SchemaVersion != assignTimesSchemaVersion {
		return AssignTimesCatalog{}, fmt.Errorf("unsupported assign-times schemaVersion %d", catalog.SchemaVersion)
	}
	return catalog, nil
}

func hydrateAssignTimes(catalog *Catalog, times AssignTimesCatalog) {
	if catalog == nil || len(times.Entries) == 0 {
		return
	}
	byKey := make(map[string]time.Time, len(times.Entries))
	byJob := make(map[string]time.Time, len(times.Entries))
	for _, entry := range times.Entries {
		if entry.RunnerAssignedAt.IsZero() {
			continue
		}
		assigned := entry.RunnerAssignedAt.UTC()
		byKey[RecordKey(entry.PoolID, entry.RunnerName)] = assigned
		if entry.JobID != "" {
			byJob[entry.JobID] = assigned
		}
	}
	for index := range catalog.Records {
		record := &catalog.Records[index]
		if record.RunnerAssignedAt != nil {
			continue
		}
		if assigned, ok := byKey[RecordKey(record.PoolID, record.RunnerName)]; ok {
			record.RunnerAssignedAt = &assigned
			continue
		}
		if record.JobID == "" {
			continue
		}
		if assigned, ok := byJob[record.JobID]; ok {
			record.RunnerAssignedAt = &assigned
		}
	}
}

func assignTimesFromCatalog(catalog Catalog) AssignTimesCatalog {
	times := AssignTimesCatalog{SchemaVersion: assignTimesSchemaVersion, Entries: make([]AssignTimeEntry, 0, len(catalog.Records))}
	for _, record := range catalog.Records {
		if record.RunnerAssignedAt == nil || record.RunnerAssignedAt.IsZero() {
			continue
		}
		times.Entries = append(times.Entries, AssignTimeEntry{
			PoolID:           record.PoolID,
			RunnerName:       record.RunnerName,
			JobID:            record.JobID,
			RunnerAssignedAt: record.RunnerAssignedAt.UTC(),
		})
	}
	sort.SliceStable(times.Entries, func(i, j int) bool {
		if times.Entries[i].PoolID == times.Entries[j].PoolID {
			return times.Entries[i].RunnerName < times.Entries[j].RunnerName
		}
		return times.Entries[i].PoolID < times.Entries[j].PoolID
	})
	return times
}

func saveAssignTimesUnlocked(directory string, acl AccessController, catalog Catalog) error {
	times := assignTimesFromCatalog(catalog)
	if len(times.Entries) == 0 {
		path := filepath.Join(directory, assignTimesFilename)
		if err := os.Remove(path); err != nil && !errors.Is(err, os.ErrNotExist) {
			return fmt.Errorf("remove empty assign-times sidecar: %w", err)
		}
		return nil
	}
	encoded, err := json.Marshal(times)
	if err != nil {
		return fmt.Errorf("encode assign-times sidecar: %w", err)
	}
	encoded = append(encoded, '\n')
	if len(encoded) > maximumJobState {
		return fmt.Errorf("assign-times sidecar exceeds the %d-byte cap", maximumJobState)
	}
	return statefs.DurableWrite{
		Directory:           directory,
		Target:              filepath.Join(directory, assignTimesFilename),
		TemporaryPattern:    ".runner-assign-times.json-*",
		Mode:                0o600,
		HardenBeforeReplace: hardenAndVerify(acl, "secure temporary assign-times sidecar ACL", "verify temporary assign-times sidecar ACL"),
		HardenAfterReplace:  hardenAndVerify(acl, "verify assign-times sidecar ACL", "verify assign-times sidecar ACL"),
		SkipDirectorySync:   true,
		Labels: statefs.DurableWriteLabels{
			CreateTemporary: "create temporary assign-times sidecar",
			SetMode:         "secure temporary assign-times sidecar",
			Write:           "write temporary assign-times sidecar",
			Flush:           "flush temporary assign-times sidecar",
			Close:           "close temporary assign-times sidecar",
			Replace:         "replace assign-times sidecar atomically",
		},
	}.WriteBytes(encoded)
}
