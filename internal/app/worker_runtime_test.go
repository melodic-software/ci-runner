package app

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/melodic-software/ci-runner/internal/config"
)

func TestWorkerArtifactSinkRejectsRedirectedDirectories(t *testing.T) {
	t.Parallel()
	for _, redirected := range []string{filepath.Join("logs", "workers"), "diagnostics"} {
		t.Run(redirected, func(t *testing.T) {
			t.Parallel()
			root, outside := t.TempDir(), t.TempDir()
			if err := os.Mkdir(filepath.Join(root, "logs"), 0o700); err != nil {
				t.Fatal(err)
			}
			link := filepath.Join(root, redirected)
			if err := os.Symlink(outside, link); err != nil {
				t.Skipf("symbolic links are unavailable: %v", err)
			}
			acl := &pathRecordingACL{}
			_, err := newWorkerArtifactSink(config.Config{Paths: config.Paths{
				Logs: filepath.Join(root, "logs"), Diagnostics: filepath.Join(root, "diagnostics"),
			}}, acl, staticJobStore{})
			if err == nil || !strings.Contains(err.Error(), "symbolic link or reparse point") {
				t.Fatalf("error = %v, want a reparse point rejection", err)
			}
			if strings.Contains(strings.Join(acl.paths, "\n"), link) {
				t.Fatalf("access control changed for %q: %q", link, acl.paths)
			}
		})
	}
}

type pathRecordingACL struct{ paths []string }

func (a *pathRecordingACL) Harden(path string) error { a.paths = append(a.paths, path); return nil }
func (a *pathRecordingACL) Verify(path string) error { a.paths = append(a.paths, path); return nil }
