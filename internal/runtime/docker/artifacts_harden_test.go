package docker

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

var errHardenPass = errors.New("harden pass refused")

type nthHardenFailsACL struct{ remaining int }

func (a *nthHardenFailsACL) Harden(string) error {
	a.remaining--
	if a.remaining == 0 {
		return errHardenPass
	}
	return nil
}

func (*nthHardenFailsACL) Verify(string) error { return nil }

func writeLogArtifact(sink *FileArtifactSink, metadata ArtifactMetadata) error {
	writer, err := sink.OpenLog(context.Background(), metadata)
	if err != nil {
		return err
	}
	return writer.Close()
}

func writeDiagnosticArtifact(sink *FileArtifactSink, metadata ArtifactMetadata) error {
	return sink.WriteDiagnostics(context.Background(), metadata, strings.NewReader("diagnostics"))
}

func writeResourceArtifact(sink *FileArtifactSink, metadata ArtifactMetadata) error {
	evidence, err := ParseResourceEvidence(strings.NewReader(completeResourceEvidence))
	if err != nil {
		return err
	}
	_, err = sink.WriteResourceEvidence(context.Background(), metadata, evidence)
	return err
}

func TestArtifactHardenFailuresNameTheirStage(t *testing.T) {
	t.Parallel()
	const name = "19700101T000001.000000000Z_runner-1_container-1"
	tests := []struct {
		name      string
		failOn    int
		write     func(*FileArtifactSink, ArtifactMetadata) error
		want      string
		published string
		present   bool
	}{
		{"log before write", 1, writeLogArtifact, "secure worker log", "logs/" + name + ".log", false},
		{"log before replace", 2, writeLogArtifact, "verify temporary worker log", "logs/" + name + ".log", false},
		{"log after replace", 3, writeLogArtifact, "verify published worker log", "logs/" + name + ".log", true},
		{"diagnostics before write", 1, writeDiagnosticArtifact, "secure temporary diagnostic archive", "diag/" + name + "-diag.tar.gz", false},
		{"diagnostics after replace", 2, writeDiagnosticArtifact, "secure diagnostic archive", "diag/" + name + "-diag.tar.gz", false},
		{"resources before write", 1, writeResourceArtifact, "secure temporary worker resource evidence", "diag/" + name + "-resources.json", false},
		{"resources after replace", 2, writeResourceArtifact, "verify worker resource evidence", "diag/" + name + "-resources.json", false},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			t.Parallel()
			root := t.TempDir()
			acl := &nthHardenFailsACL{}
			sink, err := NewFileArtifactSink(filepath.Join(root, "logs"), filepath.Join(root, "diag"), newTestJobStore(t, filepath.Join(root, "state")), acl, defaultArtifactPolicy())
			if err != nil {
				t.Fatal(err)
			}
			acl.remaining = test.failOn
			err = test.write(sink, testArtifactMetadata("container-1", "runner-1"))
			if !errors.Is(err, errHardenPass) || err.Error() != test.want+": "+errHardenPass.Error() {
				t.Fatalf("error = %v, want %q", err, test.want)
			}
			_, statErr := os.Stat(filepath.Join(root, filepath.FromSlash(test.published)))
			if present := statErr == nil; present != test.present {
				t.Fatalf("published artifact present = %t (%v), want %t", present, statErr, test.present)
			}
		})
	}
}
