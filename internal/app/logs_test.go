package app

import (
	"bytes"
	"context"
	"errors"
	"io"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	"github.com/melodic-software/ci-runner/internal/jobindex"
	"github.com/melodic-software/ci-runner/internal/state"
)

func TestJobLogsUsesExactDurableIndexAndToleratesMissingArtifactFile(t *testing.T) {
	t.Parallel()
	root := t.TempDir()
	neighbor := filepath.Join(root, "job-123.log")
	diagnostic := filepath.Join(root, "job-12-diag.tar.gz")
	resources := filepath.Join(root, "job-12-resources.json")
	if err := os.WriteFile(neighbor, []byte("wrong"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(diagnostic, []byte("right"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(resources, []byte(`{"schemaVersion":1}`), 0o600); err != nil {
		t.Fatal(err)
	}
	logs := FileLogs{WorkerLogDirectory: root, DiagnosticDirectory: root, Jobs: staticJobStore{records: map[string]jobindex.Record{
		"12": {
			PoolID: "org", RunnerName: "runner-12", JobID: "12",
			LogPath: filepath.Join(root, "already-removed.log"), DiagnosticPath: diagnostic,
		},
		"123": {PoolID: "org", RunnerName: "runner-123", JobID: "123", LogPath: neighbor},
	}}}
	var output bytes.Buffer
	if err := logs.Write(context.Background(), &output, false, "12"); err != nil {
		t.Fatal(err)
	}
	want := diagnostic + "\n" + resources
	if got := strings.TrimSpace(output.String()); got != want {
		t.Fatalf("job 12 output = %q, want exact indexed paths %q", got, want)
	}
}

func TestJobLogsRejectsIndexedPathOutsideConfiguredRoot(t *testing.T) {
	t.Parallel()
	root := t.TempDir()
	outside := filepath.Join(t.TempDir(), "outside.log")
	if err := os.WriteFile(outside, []byte("sensitive"), 0o600); err != nil {
		t.Fatal(err)
	}
	logs := FileLogs{WorkerLogDirectory: root, DiagnosticDirectory: root, Jobs: staticJobStore{records: map[string]jobindex.Record{
		"12": {PoolID: "org", RunnerName: "runner", JobID: "12", LogPath: outside},
	}}}
	if err := logs.Write(context.Background(), io.Discard, false, "12"); err == nil || !strings.Contains(err.Error(), "escapes configured root") {
		t.Fatalf("outside-root error = %v", err)
	}
}

func TestLogsCleanupIsExplicitAndMutuallyExclusive(t *testing.T) {
	t.Parallel()
	application, output, _ := newTestApplication(t, "", state.NewMemoryStore(), nil)
	cleaned := false
	application.dependencies.Logs = &FileLogs{Cleaner: LogCleanupFunc(func(context.Context) error {
		cleaned = true
		return nil
	})}
	cleanupCode := application.Run(context.Background(), []string{"host", "logs", "--cleanup"})
	if cleanupCode != ExitOK || !cleaned {
		t.Fatalf("cleanup exit=%d cleaned=%t output=%q", cleanupCode, cleaned, output.String())
	}
	followCode := application.Run(context.Background(), []string{"host", "logs", "--cleanup", "--follow"})
	if followCode != ExitUsage {
		t.Fatalf("mutually exclusive cleanup exit=%d", followCode)
	}
	purgeCode := application.Run(context.Background(), []string{"host", "logs", "--audit", "--purge"})
	if purgeCode != ExitUsage {
		t.Fatalf("mutually exclusive audit/purge exit=%d", purgeCode)
	}
}

func TestLogsReportsExclusiveModesEvenWhenParsingFails(t *testing.T) {
	t.Parallel()
	const exclusive = "--follow, --job, --cleanup, --audit, and --purge are mutually exclusive\n"
	for arguments, want := range map[string]string{
		"--follow --cleanup":       exclusive,
		"--follow --cleanup extra": exclusive,
		"--job 12 --audit --bogus": "flag provided but not defined: -bogus\n",
		"--follow extra":           "",
	} {
		application, _, errOut := newTestApplication(t, "", state.NewMemoryStore(), nil)
		code := application.logs(context.Background(), strings.Fields(arguments))
		got := errOut.String()
		if code != ExitUsage || !strings.HasPrefix(got, want) || strings.HasSuffix(got, exclusive) != (arguments != "--follow extra") {
			t.Errorf("%s: exit code %d, error output %q", arguments, code, got)
		}
	}
}

func TestFollowPrintsAppendedLinesUntilCancelled(t *testing.T) {
	t.Parallel()
	directory := t.TempDir()
	path := filepath.Join(directory, "controller.jsonl")
	if err := os.WriteFile(path, []byte("one\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	synctest.Test(t, func(t *testing.T) {
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()
		var output bytes.Buffer
		done := make(chan error, 1)
		go func() {
			done <- FileLogs{ControllerDirectory: directory, PollInterval: time.Second}.Write(ctx, &output, true, "")
		}()
		synctest.Wait()
		if err := os.WriteFile(path, []byte("one\ntwo\n"), 0o600); err != nil {
			t.Fatal(err)
		}
		time.Sleep(time.Second)
		synctest.Wait()
		cancel()
		if err := <-done; err != nil || output.String() != "one\ntwo\n" {
			t.Fatalf("followed output = %q, error = %v", output.String(), err)
		}
	})
}

func writeControllerLogFile(t *testing.T, path, contents string, modified time.Time) {
	t.Helper()
	file, err := os.OpenFile(path, os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0o600)
	if err != nil {
		t.Fatal(err)
	}
	_, writeErr := file.WriteString(contents)
	if err := errors.Join(writeErr, file.Close(), os.Chtimes(path, modified, modified)); err != nil {
		t.Fatal(err)
	}
}

func TestFollowCopiesEveryLineAcrossRotations(t *testing.T) {
	t.Parallel()
	directory := t.TempDir()
	start := time.Date(2026, 7, 9, 1, 0, 0, 0, time.UTC)
	log := func(name string) string { return filepath.Join(directory, name+".jsonl") }
	writeControllerLogFile(t, log("0"), "history\n", start)
	writeControllerLogFile(t, log("1"), "one\n", start.Add(time.Minute))

	synctest.Test(t, func(t *testing.T) {
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()
		var output lockedBuffer
		done := make(chan error, 1)
		go func() {
			done <- FileLogs{ControllerDirectory: directory, PollInterval: time.Second}.Write(ctx, &output, true, "")
		}()
		time.Sleep(500 * time.Millisecond)
		expect := func(want string) {
			t.Helper()
			synctest.Wait()
			if got := output.String(); got != want {
				t.Fatalf("followed output = %q, want %q", got, want)
			}
		}
		expect("one\n")

		writeControllerLogFile(t, log("1"), "two\n", start.Add(2*time.Minute))
		writeControllerLogFile(t, log("2"), "three\n", start.Add(3*time.Minute))
		writeControllerLogFile(t, log("3"), "four\n", start.Add(4*time.Minute))
		time.Sleep(time.Second)
		expect("one\ntwo\nthree\nfour\n")

		if err := os.Remove(log("2")); err != nil {
			t.Fatal(err)
		}
		writeControllerLogFile(t, log("0"), "", start.Add(5*time.Minute))
		writeControllerLogFile(t, log("3"), "five\n", start.Add(4*time.Minute))
		time.Sleep(time.Second)
		expect("one\ntwo\nthree\nfour\nfive\n")

		cancel()
		if err := <-done; err != nil {
			t.Fatalf("follow error = %v", err)
		}
	})
}

func TestFollowReadsALiveLogWithAnEarlierTimestamp(t *testing.T) {
	t.Parallel()
	start := time.Date(2026, 7, 9, 1, 0, 0, 0, time.UTC)
	type write struct {
		name, contents string
		after          time.Duration
	}
	for name, test := range map[string]struct {
		polls [][]write
		want  string
	}{
		"the live log is older when following starts": {
			polls: [][]write{
				{{"a", "old\n", 5 * time.Second}, {"b", "new1\n", time.Second}},
				{{"b", "new2\n", 10 * time.Second}},
			},
			want: "old\nnew1\nnew2\n",
		},
		"the live log stays older": {
			polls: [][]write{
				{{"a", "old\n", time.Hour}, {"b", "new1\n", time.Second}},
				{{"b", "new2\n", 2 * time.Second}},
				{{"b", "new3\n", 3 * time.Second}},
			},
			want: "old\nnew1\nnew2\nnew3\n",
		},
		"the live log is older than one closed while following": {
			polls: [][]write{
				{{"a", "one\n", 0}},
				{{"b", "two\n", 20 * time.Second}, {"c", "three\n", 10 * time.Second}},
				{{"c", "four\n", 11 * time.Second}},
				{{"c", "five\n", 30 * time.Second}},
			},
			want: "one\nthree\ntwo\nfour\nfive\n",
		},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			directory := t.TempDir()
			synctest.Test(t, func(t *testing.T) {
				ctx, cancel := context.WithCancel(context.Background())
				defer cancel()
				var output lockedBuffer
				done := make(chan error, 1)
				for poll, writes := range test.polls {
					for _, w := range writes {
						writeControllerLogFile(t, filepath.Join(directory, w.name+".jsonl"), w.contents, start.Add(w.after))
					}
					if poll == 0 {
						go func() {
							done <- FileLogs{ControllerDirectory: directory, PollInterval: time.Second}.Write(ctx, &output, true, "")
						}()
						time.Sleep(500 * time.Millisecond)
					} else {
						time.Sleep(time.Second)
					}
					synctest.Wait()
				}
				cancel()
				if err := <-done; err != nil {
					t.Fatalf("follow error = %v", err)
				}
				if got := output.String(); got != test.want {
					t.Fatalf("followed output = %q, want %q", got, test.want)
				}
			})
		})
	}
}

type lockedBuffer struct {
	mu     sync.Mutex
	buffer bytes.Buffer
}

func (b *lockedBuffer) Write(data []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buffer.Write(data)
}

func (b *lockedBuffer) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buffer.String()
}

type staticJobStore struct{ records map[string]jobindex.Record }

func (s staticJobStore) Load(context.Context) (jobindex.Catalog, error) {
	records := make([]jobindex.Record, 0, len(s.records))
	for _, record := range s.records {
		records = append(records, record)
	}
	return jobindex.Catalog{SchemaVersion: jobindex.SchemaVersion, Records: records}, nil
}
func (s staticJobStore) Upsert(context.Context, jobindex.Patch) (jobindex.Record, error) {
	return jobindex.Record{}, errors.New("unexpected upsert")
}
func (s staticJobStore) UpsertMany(context.Context, []jobindex.Patch) ([]jobindex.Record, error) {
	return nil, errors.New("unexpected upsert")
}
func (s staticJobStore) FindByJobID(_ context.Context, jobID string) (jobindex.Record, error) {
	record, ok := s.records[jobID]
	if !ok {
		return jobindex.Record{}, jobindex.ErrNotFound
	}
	return record, nil
}
func (s staticJobStore) FindByRunner(_ context.Context, poolID, runnerName string) (jobindex.Record, error) {
	for _, record := range s.records {
		if record.PoolID == poolID && record.RunnerName == runnerName {
			return record, nil
		}
	}
	return jobindex.Record{}, jobindex.ErrNotFound
}
func (s staticJobStore) PruneTombstones(context.Context, time.Time) (int, error) { return 0, nil }
func (s staticJobStore) ActiveJob(context.Context, string, string) (string, bool, error) {
	return "", false, nil
}
