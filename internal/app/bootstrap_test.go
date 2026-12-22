package app

import (
	"bytes"
	"context"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/melodic-software/ci-runner/internal/config"
)

func TestRunMainReportsConfigLoadFailures(t *testing.T) {
	t.Parallel()
	missing := filepath.Join(t.TempDir(), "missing.yaml")
	invalid := filepath.Join(t.TempDir(), "invalid.yaml")
	if err := os.WriteFile(invalid, []byte("unknownKey: 1\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	_, missingErr := os.Open(missing)
	_, invalidErr := config.Load(strings.NewReader("unknownKey: 1\n"))
	if missingErr == nil || invalidErr == nil {
		t.Fatal("a broken configuration loaded")
	}
	for path, tc := range map[string]struct {
		verb string
		err  error
	}{missing: {verb: "open", err: missingErr}, invalid: {verb: "load", err: invalidErr}} {
		plain := fmt.Sprintf("%s configuration %q: %v\n", tc.verb, path, tc.err)
		if out, errOut := runMainWithConfig(t, path, "host", "status"); out != "" || errOut != plain {
			t.Errorf("plain output = %q / %q, want %q", out, errOut, plain)
		}
		structured := fmt.Sprintf(`{"schemaVersion":1,"valid":false,"error":%q}`+"\n", tc.err)
		if out, errOut := runMainWithConfig(t, path, "config", "validate", "--json"); out != structured || errOut != "" {
			t.Errorf("JSON output = %q / %q, want %q", out, errOut, structured)
		}
	}
}

func runMainWithConfig(t *testing.T, path string, args ...string) (string, string) {
	t.Helper()
	var out, errOut bytes.Buffer
	if code := RunMain(context.Background(), append([]string{"--config", path}, args...), strings.NewReader(""), &out, &errOut); code != ExitInvalidConfig {
		t.Fatalf("exit code %d", code)
	}
	return out.String(), errOut.String()
}

func TestConfigValidationResultNamesTheUnsafePath(t *testing.T) {
	t.Parallel()
	paths := map[string]func(*config.Config){
		"release.compatibilityManifest": func(cfg *config.Config) { cfg.Release.CompatibilityManifest = "relative" },
		"paths.secrets":                 func(cfg *config.Config) { cfg.Paths.Secrets = "relative" },
		"paths.state":                   func(cfg *config.Config) { cfg.Paths.State = "relative" },
		"paths.logs":                    func(cfg *config.Config) { cfg.Paths.Logs = "relative" },
		"paths.diagnostics":             func(cfg *config.Config) { cfg.Paths.Diagnostics = "relative" },
	}
	var empty configValidationResult
	for name, mutate := range paths {
		cfg := loopTestConfig()
		mutate(&cfg)
		result, err := newConfigValidationResult(cfg)
		if err == nil || !strings.HasPrefix(err.Error(), name+": must use a local drive-letter path") || result != empty {
			t.Errorf("%s: result = %#v, error = %v", name, result, err)
		}
	}
}
