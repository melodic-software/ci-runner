package docker

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"os"
	"path/filepath"
	"regexp"
	"time"

	"github.com/melodic-software/ci-runner/internal/jobindex"
)

var inFlightTempPattern = regexp.MustCompile(`^\.ci-runner-(?:log|diag|resources)-.*\.tmp$`)

// ArtifactFileClass is the disk-vs-catalog classification for one artifact path.
type ArtifactFileClass string

const (
	ArtifactReferencedPresent        ArtifactFileClass = "referenced-and-present"
	ArtifactReferencedMissing        ArtifactFileClass = "referenced-and-missing"
	ArtifactUnreferencedPastCutoff   ArtifactFileClass = "unreferenced-and-past-cutoff"
	ArtifactUnreferencedWithinCutoff ArtifactFileClass = "unreferenced-and-within-cutoff"
)

// ArtifactAuditFile reports one catalog path or on-disk artifact entry.
type ArtifactAuditFile struct {
	Path              string            `json:"path"`
	SizeBytes         uint64            `json:"sizeBytes"`
	Classification    ArtifactFileClass `json:"classification"`
	InFlightTemporary bool              `json:"inFlightTemporary,omitempty"`
	ModifiedAt        time.Time         `json:"modifiedAt,omitempty"`
}

// ArtifactAuditDirectory summarizes one configured artifact root.
type ArtifactAuditDirectory struct {
	Directory    string                       `json:"directory"`
	TotalBytes   uint64                       `json:"totalBytes"`
	Counts       map[ArtifactFileClass]int    `json:"counts"`
	BytesByClass map[ArtifactFileClass]uint64 `json:"bytesByClass"`
	Files        []ArtifactAuditFile          `json:"files"`
}

// TombstonedAdoptedContainer reports a live inventory entry whose pool/runner
// key is frozen in the catalog.
type TombstonedAdoptedContainer struct {
	ContainerID string `json:"containerId"`
	PoolID      string `json:"poolId"`
	RunnerName  string `json:"runnerName"`
}

// ArtifactAuditReport is the read-only disk-vs-catalog audit result.
type ArtifactAuditReport struct {
	RetentionCutoff      time.Time                    `json:"retentionCutoff"`
	CatalogAvailable     bool                         `json:"catalogAvailable"`
	CatalogError         string                       `json:"catalogError,omitempty"`
	InventoryAvailable   bool                         `json:"inventoryAvailable"`
	InventoryError       string                       `json:"inventoryError,omitempty"`
	DropJournalAvailable bool                         `json:"dropJournalAvailable"`
	DropJournalError     string                       `json:"dropJournalError,omitempty"`
	CompactionsDropped   []jobindex.DropEntry         `json:"compactionsDropped,omitempty"`
	Directories          []ArtifactAuditDirectory     `json:"directories"`
	ReferencedMissing    []ArtifactAuditFile          `json:"referencedMissing"`
	TombstonedAdopted    []TombstonedAdoptedContainer `json:"tombstonedAdopted,omitempty"`
}

// ArtifactPurgeResult reports reference-based purge actions.
type ArtifactPurgeResult struct {
	DryRun      bool                `json:"dryRun"`
	Deleted     []ArtifactAuditFile `json:"deleted"`
	Skipped     []ArtifactAuditFile `json:"skipped"`
	TotalBytes  uint64              `json:"totalBytes"`
	DeleteCount int                 `json:"deleteCount"`
}

func isInFlightTemporary(name string) bool {
	return inFlightTempPattern.MatchString(name)
}

func (s *FileArtifactSink) Audit(ctx context.Context, adopted []ArtifactMetadata, inventoryAvailable bool, inventoryError string) (ArtifactAuditReport, error) {
	catalog, catalogAvailable, catalogError := s.loadCatalogSoft(ctx)
	return s.buildAuditReport(auditReportInput{
		catalog:            catalog,
		adopted:            adopted,
		inventoryAvailable: inventoryAvailable,
		inventoryError:     inventoryError,
		catalogAvailable:   catalogAvailable,
		catalogError:       catalogError,
	})
}

func (s *FileArtifactSink) PurgeUnreferencedNow(ctx context.Context, adopted []ArtifactMetadata, dryRun bool) (ArtifactPurgeResult, error) {
	if _, _, err := s.adoptInventory(ctx, adopted); err != nil {
		return ArtifactPurgeResult{DryRun: dryRun}, err
	}
	catalog, err := s.loadCatalogStrict(ctx)
	if err != nil {
		return ArtifactPurgeResult{DryRun: dryRun}, fmt.Errorf("load catalog before purge: %w", err)
	}
	return s.purgeUnreferenced(ctx, catalog, adopted, dryRun)
}

func (s *FileArtifactSink) PurgeUnreferenced(ctx context.Context, dryRun bool) (ArtifactPurgeResult, error) {
	catalog, err := s.loadCatalogStrict(ctx)
	if err != nil {
		return ArtifactPurgeResult{DryRun: dryRun}, fmt.Errorf("load catalog before purge: %w", err)
	}
	return s.purgeUnreferenced(ctx, catalog, nil, dryRun)
}

func (s *FileArtifactSink) purgeUnreferenced(ctx context.Context, catalog jobindex.Catalog, adopted []ArtifactMetadata, dryRun bool) (ArtifactPurgeResult, error) {
	report, err := s.buildAuditReport(auditReportInput{
		catalog:            catalog,
		adopted:            adopted,
		inventoryAvailable: true,
		catalogAvailable:   true,
	})
	if err != nil {
		return ArtifactPurgeResult{DryRun: dryRun}, err
	}

	result := ArtifactPurgeResult{DryRun: dryRun}
	for _, directory := range report.Directories {
		for _, file := range directory.Files {
			if file.Classification != ArtifactUnreferencedPastCutoff &&
				file.Classification != ArtifactUnreferencedWithinCutoff {
				continue
			}
			if file.InFlightTemporary {
				result.Skipped = append(result.Skipped, file)
				continue
			}
			if !dryRun {
				if _, err := removeRegularArtifact(file.Path, "unreferenced"); err != nil {
					return result, err
				}
			}
			result.Deleted = append(result.Deleted, file)
			result.TotalBytes += file.SizeBytes
			result.DeleteCount++
		}
	}
	return result, nil
}

type auditReportInput struct {
	catalog            jobindex.Catalog
	adopted            []ArtifactMetadata
	inventoryAvailable bool
	inventoryError     string
	catalogAvailable   bool
	catalogError       string
}

func (s *FileArtifactSink) buildAuditReport(input auditReportInput) (ArtifactAuditReport, error) {
	cutoff := time.Now().UTC().Add(-s.policy.Retention)
	report := ArtifactAuditReport{
		RetentionCutoff:    cutoff,
		CatalogAvailable:   input.catalogAvailable,
		CatalogError:       input.catalogError,
		InventoryAvailable: input.inventoryAvailable,
		InventoryError:     input.inventoryError,
	}

	referenced, catalogPaths := buildReferencedFromCatalog(s.logDirectory, s.diagnosticDirectory, input.catalog)
	maps.Copy(referenced, buildReferencedFromInventory(s.logDirectory, s.diagnosticDirectory, input.adopted))
	journal, journalError := s.loadDropJournal()
	report.DropJournalAvailable = journalError == ""
	report.DropJournalError = journalError
	report.CompactionsDropped = journal.Entries
	maps.Copy(referenced, referencedFromDropJournal(journal))
	if input.inventoryAvailable {
		report.TombstonedAdopted = findTombstonedAdopted(input.catalog, input.adopted)
	}

	for _, root := range []string{s.logDirectory, s.diagnosticDirectory} {
		directory, err := auditArtifactDirectory(root, referenced, cutoff)
		if err != nil {
			return report, err
		}
		report.Directories = append(report.Directories, directory)
	}

	for _, path := range catalogPaths {
		info, err := os.Lstat(path)
		if err != nil && !errors.Is(err, os.ErrNotExist) {
			return report, fmt.Errorf("inspect referenced artifact %q: %w", path, err)
		}
		if err != nil || !info.Mode().IsRegular() {
			report.ReferencedMissing = append(report.ReferencedMissing, ArtifactAuditFile{
				Path:           path,
				Classification: ArtifactReferencedMissing,
			})
		}
	}

	return report, nil
}

func (s *FileArtifactSink) loadCatalogStrict(ctx context.Context) (jobindex.Catalog, error) {
	catalog, err := s.jobs.Load(ctx)
	if errors.Is(err, jobindex.ErrNotFound) {
		return jobindex.Catalog{}, nil
	}
	return catalog, err
}

func (s *FileArtifactSink) loadCatalogSoft(ctx context.Context) (jobindex.Catalog, bool, string) {
	catalog, err := s.loadCatalogStrict(ctx)
	if err != nil {
		return jobindex.Catalog{}, false, err.Error()
	}
	return catalog, true, ""
}

func (s *FileArtifactSink) loadDropJournal() (jobindex.DropJournal, string) {
	provider, ok := s.jobs.(interface{ JobsStateDirectory() string })
	if !ok {
		return jobindex.DropJournal{}, ""
	}
	journal, err := jobindex.LoadDropJournal(provider.JobsStateDirectory())
	if err != nil {
		return jobindex.DropJournal{}, err.Error()
	}
	return journal, ""
}

func referencedFromDropJournal(journal jobindex.DropJournal) map[string]struct{} {
	referenced := make(map[string]struct{})
	for _, entry := range journal.Entries {
		for _, path := range entry.ArtifactPaths() {
			referenced[canonicalPath(path)] = struct{}{}
		}
	}
	return referenced
}

func buildReferencedFromCatalog(logDirectory, diagnosticDirectory string, catalog jobindex.Catalog) (map[string]struct{}, []string) {
	referenced := make(map[string]struct{}, len(catalog.Records)*3)
	var catalogPaths []string
	for _, record := range catalog.Records {
		if record.TombstonedAt != nil {
			continue
		}
		resourcePath, err := jobindex.ResourceEvidencePath(record)
		if err != nil {
			resourcePath = ""
		}
		for _, artifact := range recordArtifacts(logDirectory, diagnosticDirectory, record, resourcePath) {
			if artifact.path == "" || validateArtifactPath(artifact.root, artifact.path) != nil {
				continue
			}
			referenced[canonicalPath(artifact.path)] = struct{}{}
			catalogPaths = append(catalogPaths, artifact.path)
		}
	}
	return referenced, catalogPaths
}

func buildReferencedFromInventory(logDirectory, diagnosticDirectory string, adopted []ArtifactMetadata) map[string]struct{} {
	referenced := make(map[string]struct{}, len(adopted)*6)
	for _, metadata := range adopted {
		for _, variant := range []ArtifactMetadata{metadata, degradedArtifactMetadata(metadata.ContainerID)} {
			base := artifactBaseName(variant)
			for _, path := range []string{
				filepath.Join(logDirectory, base+".log"),
				filepath.Join(diagnosticDirectory, base+"-diag.tar.gz"),
				filepath.Join(diagnosticDirectory, base+"-resources.json"),
			} {
				referenced[canonicalPath(path)] = struct{}{}
			}
		}
	}
	return referenced
}

func degradedArtifactMetadata(containerID string) ArtifactMetadata {
	return ArtifactMetadata{ContainerID: containerID}
}

func auditArtifactDirectory(root string, referenced map[string]struct{}, cutoff time.Time) (ArtifactAuditDirectory, error) {
	directory := ArtifactAuditDirectory{
		Directory:    root,
		Counts:       make(map[ArtifactFileClass]int),
		BytesByClass: make(map[ArtifactFileClass]uint64),
	}
	entries, err := os.ReadDir(root)
	if err != nil {
		return directory, fmt.Errorf("scan artifact directory %q: %w", root, err)
	}
	for _, entry := range entries {
		if !entry.Type().IsRegular() {
			continue
		}
		info, err := entry.Info()
		if err != nil {
			return directory, err
		}
		path := filepath.Join(root, entry.Name())
		size := uint64(info.Size())
		classification := classifyOnDiskArtifact(path, referenced, info.ModTime(), cutoff)
		file := ArtifactAuditFile{
			Path:              path,
			SizeBytes:         size,
			Classification:    classification,
			InFlightTemporary: isInFlightTemporary(entry.Name()),
			ModifiedAt:        info.ModTime().UTC(),
		}
		directory.Files = append(directory.Files, file)
		directory.TotalBytes += size
		directory.Counts[classification]++
		directory.BytesByClass[classification] += size
	}
	return directory, nil
}

func classifyOnDiskArtifact(path string, referenced map[string]struct{}, modifiedAt, cutoff time.Time) ArtifactFileClass {
	if _, known := referenced[canonicalPath(path)]; known {
		return ArtifactReferencedPresent
	}
	if modifiedAt.After(cutoff) {
		return ArtifactUnreferencedWithinCutoff
	}
	return ArtifactUnreferencedPastCutoff
}

func findTombstonedAdopted(catalog jobindex.Catalog, adopted []ArtifactMetadata) []TombstonedAdoptedContainer {
	tombstoned := make(map[string]struct{})
	for _, record := range catalog.Records {
		if record.TombstonedAt != nil {
			tombstoned[jobindex.RecordKey(record.PoolID, record.RunnerName)] = struct{}{}
		}
	}
	var matches []TombstonedAdoptedContainer
	for _, metadata := range adopted {
		key := jobindex.RecordKey(metadata.PoolID, metadata.WorkerName)
		if _, frozen := tombstoned[key]; frozen {
			matches = append(matches, TombstonedAdoptedContainer{
				ContainerID: metadata.ContainerID,
				PoolID:      metadata.PoolID,
				RunnerName:  metadata.WorkerName,
			})
		}
	}
	return matches
}
