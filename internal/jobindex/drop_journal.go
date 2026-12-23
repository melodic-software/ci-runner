package jobindex

import (
	"encoding/json"
	"fmt"
	"path/filepath"
	"time"

	statefs "github.com/melodic-software/ci-runner/internal/state/fs"
)

const (
	dropJournalFilename      = "jobs-drop.json"
	dropJournalSchemaVersion = 1
)

// DropEntry records a terminal job index record shed by tier-2 capacity
// compaction. Phase 2.1's artifact audit reads these entries to classify
// on-disk files whose catalog mapping was dropped under save-cap pressure.
type DropEntry struct {
	DroppedAt      time.Time `json:"droppedAt"`
	PoolID         string    `json:"poolId"`
	RunnerName     string    `json:"runnerName"`
	ContainerID    string    `json:"containerId,omitempty"`
	JobID          string    `json:"jobId,omitempty"`
	LogPath        string    `json:"logPath,omitempty"`
	DiagnosticPath string    `json:"diagnosticPath,omitempty"`
}

// DropJournal is the bounded on-disk sink beside jobs.json for tier-2 drops.
type DropJournal struct {
	SchemaVersion int         `json:"schemaVersion"`
	Entries       []DropEntry `json:"entries"`
}

// ArtifactPaths returns every artifact path the entry references, including
// the derived resource-evidence sidecar when a diagnostic path is present.
func (entry DropEntry) ArtifactPaths() []string {
	paths := make([]string, 0, 3)
	if entry.LogPath != "" {
		paths = append(paths, entry.LogPath)
	}
	if entry.DiagnosticPath != "" {
		paths = append(paths, entry.DiagnosticPath)
		if sidecar, err := ResourceEvidencePath(Record{DiagnosticPath: entry.DiagnosticPath}); err == nil && sidecar != "" {
			paths = append(paths, sidecar)
		}
	}
	return paths
}

// LoadDropJournal reads the drop journal from directory. A missing file is
// not an error and yields an empty journal.
func LoadDropJournal(directory string) (DropJournal, error) {
	path := filepath.Join(directory, dropJournalFilename)
	var journal DropJournal
	found, err := readSidecar(path, "drop journal", &journal)
	if err != nil {
		return DropJournal{}, err
	}
	if !found {
		return DropJournal{SchemaVersion: dropJournalSchemaVersion}, nil
	}
	if journal.SchemaVersion != dropJournalSchemaVersion {
		return DropJournal{}, fmt.Errorf("unsupported drop journal schemaVersion %d", journal.SchemaVersion)
	}
	return journal, nil
}

func dropEntryFromRecord(record Record, droppedAt time.Time) DropEntry {
	return DropEntry{
		DroppedAt:      droppedAt.UTC(),
		PoolID:         record.PoolID,
		RunnerName:     record.RunnerName,
		ContainerID:    record.ContainerID,
		JobID:          record.JobID,
		LogPath:        record.LogPath,
		DiagnosticPath: record.DiagnosticPath,
	}
}

func appendDropJournal(directory string, acl AccessController, dropped []Record, droppedAt time.Time) {
	if len(dropped) == 0 {
		return
	}
	journal, err := LoadDropJournal(directory)
	if err != nil {
		return
	}
	for _, record := range dropped {
		journal.Entries = append(journal.Entries, dropEntryFromRecord(record, droppedAt))
	}
	encoded, err := encodeDropJournalWithinCapacity(journal)
	if err != nil {
		return
	}
	hardenQuietly := func(path string) error {
		if acl != nil {
			_ = acl.Harden(path)
			_ = acl.Verify(path)
		}
		return nil
	}
	_ = statefs.DurableWrite{
		Directory:          directory,
		Target:             filepath.Join(directory, dropJournalFilename),
		TemporaryPattern:   ".jobs-drop.json-*",
		Mode:               0o600,
		HardenBeforeWrite:  hardenQuietly,
		HardenAfterReplace: hardenQuietly,
	}.WriteBytes(encoded)
}

func encodeDropJournalWithinCapacity(journal DropJournal) ([]byte, error) {
	journal.SchemaVersion = dropJournalSchemaVersion
	for {
		encoded, err := json.Marshal(journal)
		if err != nil {
			return nil, fmt.Errorf("encode drop journal: %w", err)
		}
		encoded = append(encoded, '\n')
		if len(encoded) <= maximumJobState {
			return encoded, nil
		}
		overshoot := len(encoded) - maximumJobState
		averageEntryBytes := max(len(encoded)/len(journal.Entries), 1)
		dropCount := min(overshoot/averageEntryBytes+1, len(journal.Entries))
		journal.Entries = journal.Entries[dropCount:]
	}
}
