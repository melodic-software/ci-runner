package config

import (
	"errors"
	"reflect"
	"strings"
	"testing"
	"time"

	"go.yaml.in/yaml/v3"
)

func TestResourcesSchemaVersionClassificationCoversAllFields(t *testing.T) {
	t.Parallel()
	classified := map[string]bool{
		"maximumConcurrentWorkers":      true,
		"worker":                        true,
		"minimumAvailableMemoryPercent": true,
		"cpuBlockPercent":               true,
		"cpuResumePercent":              true,
		"cpuObservationWindow":          true,
		"cpuHysteresisWindow":           true,
	}
	for _, key := range schemaV2OnlyResourceKeys {
		if classified[key] {
			t.Fatalf("resource YAML key %q classified as both v1 and v2-only", key)
		}
		classified[key] = true
	}
	resourceType := reflect.TypeFor[Resources]()
	seen := make(map[string]bool, resourceType.NumField())
	for index := range resourceType.NumField() {
		tag := strings.Split(resourceType.Field(index).Tag.Get("yaml"), ",")[0]
		if tag == "" || tag == "-" {
			continue
		}
		seen[tag] = true
		if !classified[tag] {
			t.Errorf("Resources YAML key %q must be classified as v1-allowed or added to schemaV2OnlyResourceKeys", tag)
		}
	}
	for key := range classified {
		if !seen[key] {
			t.Errorf("classified resource YAML key %q no longer exists on Resources", key)
		}
	}
}

func TestLoadRejectsExplicitNullOnAnyResourcesField(t *testing.T) {
	t.Parallel()
	for _, key := range []string{"interactiveMaximumConcurrentWorkers", "interactiveIdleThreshold", "workerMemoryBudget", "memoryCapacityIncreaseMarginPercent"} {
		input := strings.Replace(validYAML, "  maximumConcurrentWorkers: 3\n", "  maximumConcurrentWorkers: 3\n  "+key+": null\n", 1)
		if key == "memoryCapacityIncreaseMarginPercent" {
			input = strings.Replace(validYAML, "memoryCapacityIncreaseMarginPercent: 25", "memoryCapacityIncreaseMarginPercent: null", 1)
		}
		if _, err := Load(strings.NewReader(input)); err == nil {
			t.Errorf("explicit null for resources.%s was accepted", key)
		}
	}
}

const validYAML = `
schemaVersion: 2
host:
  id: melo-desk-001
  runnerNamePrefix: melo-desk-001
controller:
  reconcileInterval: 5s
  shutdownPollInterval: 1s
  localProbeTimeout: 15s
  startupTimeout: 2m
release:
  compatibilityManifest: 'C:\Users\runner\AppData\Local\ci-runner\release.json'
github:
  requestTimeout: 70s
  retry:
    initial: 1s
    maximum: 1m
    multiplier: 2
    jitterRatio: 0.2
    maxAttempts: 6
  targets:
    - id: melodic-org
      url: https://github.com/melodic-software
      scope: organization
      clientId: Iv23liABCDEF1234
      installationId: 12345
      secretId: melodic-org-host
      runnerGroup: ci-local-melo-desk-001
      scaleSetName: melodic-ubuntu-24.04-x64
      labels:
        - melodic-ubuntu-24.04-x64
      warmIdle: 1
      maxCapacity: 3
      priority: 0
resources:
  maximumConcurrentWorkers: 3
  worker:
    cpus: 2
    memory: 8GiB
    memorySwap: 8GiB
    pids: 4096
  minimumAvailableMemoryPercent: 25
  memoryCapacityIncreaseMarginPercent: 25
  cpuBlockPercent: 75
  cpuResumePercent: 60
  cpuObservationWindow: 60s
  cpuHysteresisWindow: 60s
power:
  policy: always
  stableAcWindow: 30s
drain:
  warningAfter: 20m
  idleConfirmationWindow: 2s
dockerDesktop:
  startTimeout: 2m
  stopTimeout: 2m
workerImage:
  pullTimeout: 20m
logs:
  docker:
    driver: local
    maxSize: 10MiB
    maxFiles: 3
  controller:
    maxFileSize: 10MiB
    retention: 336h
    totalCap: 512MiB
  diagnostics:
    maxFileSize: 100MiB
    retention: 336h
    totalCap: 2GiB
  rawDiagnosticMaxInput: 512MiB
  cleanupEvery: 24h
  workerFinalizationTimeout: 2m
paths:
  secrets: 'C:\Users\runner\AppData\Local\ci-runner\secrets'
  state: 'C:\Users\runner\AppData\Local\ci-runner\state'
  logs: 'C:\Users\runner\AppData\Local\ci-runner\logs'
  diagnostics: 'C:\Users\runner\AppData\Local\ci-runner\diagnostics'
`

func TestLoadValidConfiguration(t *testing.T) {
	t.Parallel()
	cfg, err := Load(strings.NewReader(validYAML))
	if err != nil {
		t.Fatal(err)
	}
	if cfg.Resources.Worker.Memory != ByteSize(8<<30) {
		t.Fatalf("memory = %d", cfg.Resources.Worker.Memory)
	}
	if cfg.Resources.MemoryCapacityIncreaseMarginPct != 25 {
		t.Fatalf("memory capacity increase margin = %g", cfg.Resources.MemoryCapacityIncreaseMarginPct)
	}
	if cfg.Drain.WarningAfter.Duration != 20*time.Minute {
		t.Fatalf("warningAfter = %s", cfg.Drain.WarningAfter.Duration)
	}
	worker, ok := cfg.WorkerForTarget("melodic-org")
	if !ok || worker != cfg.Resources.Worker {
		t.Fatalf("default effective worker = %#v, found=%v", worker, ok)
	}
	if cfg.WorkerImage.PullTimeout.Duration != 20*time.Minute {
		t.Fatalf("workerImage.pullTimeout (explicit) = %s, want 20m", cfg.WorkerImage.PullTimeout.Duration)
	}
}

func TestLoadIgnoresLegacyHealthWatchdog(t *testing.T) {
	t.Parallel()
	cfg, err := Load(strings.NewReader(validYAML))
	if err != nil {
		t.Fatal(err)
	}
	if len(cfg.Warnings) != 0 {
		t.Fatalf("warnings = %q, want none", cfg.Warnings)
	}
	legacy := validYAML + "healthWatchdog:\n  alertWebhook: https://example.invalid/hook\n  checkInterval: 1m\n  heartbeatStaleMultiplier: 3\n  jobsSizeWarningPercent: 90\n"
	cfg, err = Load(strings.NewReader(legacy))
	if err != nil {
		t.Fatalf("legacy healthWatchdog block must still load: %v", err)
	}
	if len(cfg.Warnings) != 1 || !strings.Contains(cfg.Warnings[0], "healthWatchdog") {
		t.Fatalf("warnings = %q, want one naming healthWatchdog", cfg.Warnings)
	}
}

func TestLoadDefaultsOmittedWorkerImagePullTimeout(t *testing.T) {
	t.Parallel()
	input := strings.Replace(validYAML, "workerImage:\n  pullTimeout: 20m\n", "", 1)
	if input == validYAML {
		t.Fatal("test fixture did not contain the expected workerImage block")
	}
	cfg, err := Load(strings.NewReader(input))
	if err != nil {
		t.Fatal(err)
	}
	if cfg.WorkerImage.PullTimeout.Duration != defaultWorkerImagePullTimeout {
		t.Fatalf("workerImage.pullTimeout (omitted) = %s, want the default %s", cfg.WorkerImage.PullTimeout.Duration, defaultWorkerImagePullTimeout)
	}
}

func TestValidateRejectsNegativeWorkerImagePullTimeout(t *testing.T) {
	t.Parallel()
	cfg, err := Load(strings.NewReader(validYAML))
	if err != nil {
		t.Fatal(err)
	}
	cfg.WorkerImage.PullTimeout.Duration = -time.Minute
	validateErr := cfg.Validate()
	if validateErr == nil || !strings.Contains(validateErr.Error(), "workerImage.pullTimeout") {
		t.Fatalf("validate error = %v, want workerImage.pullTimeout rejection", validateErr)
	}
}

func TestLoadOptionalElevatedProbeTimeout(t *testing.T) {
	t.Parallel()
	input := strings.Replace(validYAML, "  localProbeTimeout: 15s\n", "  localProbeTimeout: 15s\n  elevatedProbeTimeout: 3m\n", 1)
	if input == validYAML {
		t.Fatal("test fixture did not contain the expected controller block")
	}
	cfg, err := Load(strings.NewReader(input))
	if err != nil {
		t.Fatal(err)
	}
	if cfg.Controller.ElevatedProbeTimeout.Duration != 3*time.Minute {
		t.Fatalf("controller.elevatedProbeTimeout = %s, want 3m", cfg.Controller.ElevatedProbeTimeout.Duration)
	}
	omitted, err := Load(strings.NewReader(validYAML))
	if err != nil {
		t.Fatal(err)
	}
	if omitted.Controller.ElevatedProbeTimeout.Duration != 0 {
		t.Fatalf("controller.elevatedProbeTimeout (omitted) = %s, want zero so the consumer's default applies", omitted.Controller.ElevatedProbeTimeout.Duration)
	}
}

func TestValidateRejectsNegativeElevatedProbeTimeout(t *testing.T) {
	t.Parallel()
	cfg, err := Load(strings.NewReader(validYAML))
	if err != nil {
		t.Fatal(err)
	}
	cfg.Controller.ElevatedProbeTimeout.Duration = -time.Minute
	validateErr := cfg.Validate()
	if validateErr == nil || !strings.Contains(validateErr.Error(), "controller.elevatedProbeTimeout") {
		t.Fatalf("validate error = %v, want controller.elevatedProbeTimeout rejection", validateErr)
	}
}

func TestLoadLegacySchemaVersionOneDefaultsMemoryCapacityIncreaseMarginToZero(t *testing.T) {
	t.Parallel()
	input := strings.Replace(validYAML, "schemaVersion: 2", "schemaVersion: 1", 1)
	input = strings.Replace(input, "  memoryCapacityIncreaseMarginPercent: 25\n", "", 1)
	cfg, err := Load(strings.NewReader(input))
	if err != nil {
		t.Fatal(err)
	}
	if cfg.SchemaVersion != LegacySchemaVersion || cfg.Resources.MemoryCapacityIncreaseMarginPct != 0 {
		t.Fatalf("legacy config = schema %d, margin %g", cfg.SchemaVersion, cfg.Resources.MemoryCapacityIncreaseMarginPct)
	}
}

func TestLoadWorkerMemoryBudget(t *testing.T) {
	t.Parallel()
	input := strings.Replace(validYAML, "  minimumAvailableMemoryPercent: 25\n", "  workerMemoryBudget: 36GiB\n  minimumAvailableMemoryPercent: 25\n", 1)
	if input == validYAML {
		t.Fatal("test fixture did not contain the expected resources block")
	}
	cfg, err := Load(strings.NewReader(input))
	if err != nil {
		t.Fatal(err)
	}
	if cfg.Resources.WorkerMemoryBudget != ByteSize(36<<30) {
		t.Fatalf("workerMemoryBudget = %d, want 36GiB", cfg.Resources.WorkerMemoryBudget)
	}
}

func TestLoadOmittedWorkerMemoryBudgetStaysZero(t *testing.T) {
	t.Parallel()
	cfg, err := Load(strings.NewReader(validYAML))
	if err != nil {
		t.Fatal(err)
	}
	if cfg.Resources.WorkerMemoryBudget != 0 {
		t.Fatalf("workerMemoryBudget = %d, want unset zero", cfg.Resources.WorkerMemoryBudget)
	}
}

func TestLoadInteractiveCap(t *testing.T) {
	t.Parallel()
	input := strings.Replace(validYAML, "  maximumConcurrentWorkers: 3\n", "  maximumConcurrentWorkers: 3\n  interactiveMaximumConcurrentWorkers: 2\n  interactiveIdleThreshold: 5m\n", 1)
	cfg, err := Load(strings.NewReader(input))
	if err != nil {
		t.Fatal(err)
	}
	if cfg.Resources.InteractiveMaximumConcurrentWorkers != 2 || cfg.Resources.InteractiveIdleThreshold.Duration != 5*time.Minute {
		t.Fatalf("interactive cap = %d after %s, want 2 after 5m", cfg.Resources.InteractiveMaximumConcurrentWorkers, cfg.Resources.InteractiveIdleThreshold.Duration)
	}
}

func TestLoadConfiguredTelemetry(t *testing.T) {
	t.Parallel()
	input := strings.Replace(validYAML, "paths:\n", `telemetry:
  endpoint: http://127.0.0.1:4317
  protocol: grpc
  traces: true
  metrics: true
  metricExportInterval: 15s
  metricExportTimeout: 10s
paths:
`, 1)
	cfg, err := Load(strings.NewReader(input))
	if err != nil {
		t.Fatal(err)
	}
	if !cfg.Telemetry.Enabled() || cfg.Telemetry.Protocol != "grpc" || cfg.Telemetry.MetricExportInterval.Duration != 15*time.Second {
		t.Fatalf("telemetry = %#v", cfg.Telemetry)
	}
}

func TestValidateRejectsInvalidTelemetry(t *testing.T) {
	t.Parallel()
	tests := map[string]string{
		"missing endpoint": `telemetry:
  protocol: grpc
  traces: true
`,
		"invalid endpoint": `telemetry:
  endpoint: file:///tmp/collector
  protocol: grpc
  traces: true
`,
		"invalid protocol": `telemetry:
  endpoint: http://127.0.0.1:4317
  protocol: thrift
  traces: true
`,
		"no signals": `telemetry:
  endpoint: http://127.0.0.1:4317
  protocol: grpc
`,
		"missing metric cadence": `telemetry:
  endpoint: http://127.0.0.1:4317
  protocol: grpc
  metrics: true
`,
	}
	for name, block := range tests {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			input := strings.Replace(validYAML, "paths:\n", block+"paths:\n", 1)
			if _, err := Load(strings.NewReader(input)); err == nil || !strings.Contains(err.Error(), "telemetry") {
				t.Fatalf("error = %v, want telemetry validation failure", err)
			}
		})
	}
}

func TestTargetWorkerOverridesInheritUnspecifiedGlobalValues(t *testing.T) {
	t.Parallel()
	input := strings.Replace(validYAML, "      warmIdle: 1", `      resources:
        worker:
          cpus: 4
          memory: 24GiB
          memorySwap: 24GiB
      warmIdle: 1`, 1)
	cfg, err := Load(strings.NewReader(input))
	if err != nil {
		t.Fatal(err)
	}
	worker, ok := cfg.WorkerForTarget("melodic-org")
	if !ok {
		t.Fatal("configured target was not resolved")
	}
	want := Worker{CPUs: 4, Memory: ByteSize(24 << 30), MemorySwap: ByteSize(24 << 30), PIDs: 4096}
	if worker != want {
		t.Fatalf("effective worker = %#v, want %#v", worker, want)
	}
}

func TestTargetSeccompProfileAcceptsTheEmbeddedName(t *testing.T) {
	t.Parallel()
	cfg, err := Load(strings.NewReader(validYAML))
	if err != nil {
		t.Fatal(err)
	}
	if got := cfg.SeccompProfileForTarget("melodic-org"); got != "" {
		t.Fatalf("omitted seccompProfile = %q, want empty (Docker default)", got)
	}
	input := strings.Replace(validYAML, "      warmIdle: 1", "      seccompProfile: userns\n      warmIdle: 1", 1)
	cfg, err = Load(strings.NewReader(input))
	if err != nil {
		t.Fatal(err)
	}
	if got := cfg.SeccompProfileForTarget("melodic-org"); got != "userns" {
		t.Fatalf("seccompProfile = %q, want userns", got)
	}
}

func TestTargetSeccompProfileRejectsUnknownNullAndBlankValues(t *testing.T) {
	t.Parallel()
	tests := map[string]string{
		"unknown name": "      seccompProfile: unconfined",
		"path":         "      seccompProfile: /etc/docker/seccomp.json",
		"null":         "      seccompProfile: null",
		"blank":        "      seccompProfile:",
		"empty string": `      seccompProfile: ""`,
		"wrong casing": "      seccompProfile: UserNS",
	}
	for name, fragment := range tests {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			input := strings.Replace(validYAML, "      warmIdle: 1", fragment+"\n      warmIdle: 1", 1)
			if _, err := Load(strings.NewReader(input)); err == nil || !strings.Contains(err.Error(), "seccompProfile") {
				t.Fatalf("error = %v, want seccompProfile rejection", err)
			}
		})
	}
}

func TestTargetWorkerOverridesUseGlobalValidationContract(t *testing.T) {
	t.Parallel()
	tests := map[string]struct {
		field  string
		mutate func(*Worker)
	}{
		"cpus":        {field: "cpus", mutate: func(worker *Worker) { worker.CPUs = 0 }},
		"memory":      {field: "memory", mutate: func(worker *Worker) { worker.Memory = 0 }},
		"memory swap": {field: "memorySwap", mutate: func(worker *Worker) { worker.MemorySwap = worker.Memory - 1 }},
		"pids":        {field: "pids", mutate: func(worker *Worker) { worker.PIDs = 0 }},
	}
	for name, test := range tests {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			global, err := Load(strings.NewReader(validYAML))
			if err != nil {
				t.Fatal(err)
			}
			test.mutate(&global.Resources.Worker)
			globalErr := global.Validate()
			if globalErr == nil || !strings.Contains(globalErr.Error(), "resources.worker."+test.field) {
				t.Fatalf("global validation error = %v", globalErr)
			}

			target, err := Load(strings.NewReader(validYAML))
			if err != nil {
				t.Fatal(err)
			}
			invalid := target.Resources.Worker
			test.mutate(&invalid)
			target.GitHub.Targets[0].Resources.Worker = &WorkerOverrides{
				CPUs: &invalid.CPUs, Memory: &invalid.Memory, MemorySwap: &invalid.MemorySwap, PIDs: &invalid.PIDs,
			}
			targetErr := target.Validate()
			wantPath := "github.targets[0].resources.worker." + test.field
			if targetErr == nil || !strings.Contains(targetErr.Error(), wantPath) {
				t.Fatalf("target validation error = %v, want %s", targetErr, wantPath)
			}
		})
	}
}

func TestLoadRejectsUnknownProperty(t *testing.T) {
	t.Parallel()
	_, err := Load(strings.NewReader(strings.Replace(validYAML, "  id: melo-desk-001", "  id: melo-desk-001\n  mystery: true", 1)))
	if err == nil || !strings.Contains(err.Error(), "mystery") {
		t.Fatalf("error = %v, want unknown property", err)
	}
}

func TestLoadRejectsNullBlankAndUnknownTargetWorkerOverrides(t *testing.T) {
	t.Parallel()
	type testCase struct {
		name     string
		fragment string
		want     string
	}
	tests := []testCase{
		{name: "null resources", fragment: "      resources: null", want: "github.targets[0].resources"},
		{name: "blank resources", fragment: "      resources:", want: "github.targets[0].resources"},
		{name: "null worker", fragment: "      resources:\n        worker: null", want: "github.targets[0].resources.worker"},
		{name: "blank worker", fragment: "      resources:\n        worker:", want: "github.targets[0].resources.worker"},
		{name: "unknown resources key", fragment: "      resources:\n        mystery: true", want: "mystery"},
		{name: "unknown worker key", fragment: "      resources:\n        worker:\n          mystery: true", want: "mystery"},
	}
	for _, field := range []string{"cpus", "memory", "memorySwap", "pids"} {
		tests = append(tests,
			testCase{name: "null " + field, fragment: "      resources:\n        worker:\n          " + field + ": null", want: "github.targets[0].resources.worker." + field},
			testCase{name: "blank " + field, fragment: "      resources:\n        worker:\n          " + field + ":", want: "github.targets[0].resources.worker." + field},
		)
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			t.Parallel()
			input := strings.Replace(validYAML, "      warmIdle: 1", test.fragment+"\n      warmIdle: 1", 1)
			_, err := Load(strings.NewReader(input))
			if err == nil || !strings.Contains(err.Error(), test.want) {
				t.Fatalf("error = %v, want rejection containing %q", err, test.want)
			}
		})
	}
}

func TestLoadRejectsYAMLMergeKeys(t *testing.T) {
	t.Parallel()
	tests := map[string]string{
		"target resources merge": strings.Replace(validYAML, "      warmIdle: 1", "      resources: {<<: {worker: null}}\n      warmIdle: 1", 1),
		"worker fields merge":    strings.Replace(validYAML, "      warmIdle: 1", "      resources:\n        worker: {<<: {memory: null}}\n      warmIdle: 1", 1),
		"merge elsewhere":        strings.Replace(validYAML, "host:\n", "host:\n  <<: {id: inherited}\n", 1),
	}
	for name, input := range tests {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			_, err := Load(strings.NewReader(input))
			if err == nil || !strings.Contains(err.Error(), "YAML merge keys (<<) are not allowed") {
				t.Fatalf("error = %v, want explicit merge-key rejection", err)
			}
		})
	}
}

func TestLoadRejectsMultipleDocuments(t *testing.T) {
	t.Parallel()
	_, err := Load(strings.NewReader(validYAML + "\n---\nschemaVersion: 1\n"))
	if err == nil || !strings.Contains(err.Error(), "multiple YAML documents") {
		t.Fatalf("error = %v", err)
	}
}

func TestLoadRejectsInvalidUnits(t *testing.T) {
	t.Parallel()
	for _, replacement := range []string{"memory: 8GB", "cpuObservationWindow: 60"} {
		t.Run(replacement, func(t *testing.T) {
			t.Parallel()
			input := validYAML
			if strings.HasPrefix(replacement, "memory") {
				input = strings.Replace(input, "memory: 8GiB", replacement, 1)
			} else {
				input = strings.Replace(input, "cpuObservationWindow: 60s", replacement, 1)
			}
			if _, err := Load(strings.NewReader(input)); err == nil {
				t.Fatal("expected invalid unit to fail")
			}
		})
	}
}

func TestValidateRejectsUnsafePathsDuplicatePoolsAndThresholds(t *testing.T) {
	t.Parallel()
	tests := map[string]string{
		"relative path": strings.Replace(validYAML, "'C:\\Users\\runner\\AppData\\Local\\ci-runner\\state'", "'..\\state'", 1),
		"duplicate ID": strings.Replace(validYAML, "      priority: 0", `      priority: 0
    - id: melodic-org
      url: https://github.com/melodic-software/standards
      scope: repository
      clientId: Iv23liABCDEF1234
      installationId: 12345
      secretId: melodic-org-host
      runnerGroup: ''
      scaleSetName: standards
      labels: []
      warmIdle: 0
      maxCapacity: 1
      priority: 1`, 1),
		"threshold inversion":         strings.Replace(validYAML, "cpuResumePercent: 60", "cpuResumePercent: 80", 1),
		"v1 field extension":          strings.Replace(validYAML, "schemaVersion: 2", "schemaVersion: 1", 1),
		"v2 missing margin":           strings.Replace(validYAML, "  memoryCapacityIncreaseMarginPercent: 25\n", "", 1),
		"v2 null margin":              strings.Replace(validYAML, "memoryCapacityIncreaseMarginPercent: 25", "memoryCapacityIncreaseMarginPercent: null", 1),
		"zero memory increase margin": strings.Replace(validYAML, "memoryCapacityIncreaseMarginPercent: 25", "memoryCapacityIncreaseMarginPercent: 0", 1),
		"v1 worker memory budget": strings.Replace(
			strings.Replace(strings.Replace(validYAML, "schemaVersion: 2", "schemaVersion: 1", 1), "  memoryCapacityIncreaseMarginPercent: 25\n", "", 1),
			"  minimumAvailableMemoryPercent: 25\n", "  workerMemoryBudget: 36GiB\n  minimumAvailableMemoryPercent: 25\n", 1),
		"null worker memory budget":         strings.Replace(validYAML, "  minimumAvailableMemoryPercent: 25\n", "  workerMemoryBudget: null\n  minimumAvailableMemoryPercent: 25\n", 1),
		"zero worker memory budget":         strings.Replace(validYAML, "  minimumAvailableMemoryPercent: 25\n", "  workerMemoryBudget: 0GiB\n  minimumAvailableMemoryPercent: 25\n", 1),
		"interactive cap above host cap":    strings.Replace(validYAML, "  maximumConcurrentWorkers: 3\n", "  maximumConcurrentWorkers: 3\n  interactiveMaximumConcurrentWorkers: 4\n  interactiveIdleThreshold: 5m\n", 1),
		"negative interactive cap":          strings.Replace(validYAML, "  maximumConcurrentWorkers: 3\n", "  maximumConcurrentWorkers: 3\n  interactiveMaximumConcurrentWorkers: -1\n", 1),
		"interactive cap without threshold": strings.Replace(validYAML, "  maximumConcurrentWorkers: 3\n", "  maximumConcurrentWorkers: 3\n  interactiveMaximumConcurrentWorkers: 2\n", 1),
		"zero interactive threshold":        strings.Replace(validYAML, "  maximumConcurrentWorkers: 3\n", "  maximumConcurrentWorkers: 3\n  interactiveMaximumConcurrentWorkers: 2\n  interactiveIdleThreshold: 0s\n", 1),
		"v1 interactive cap": strings.Replace(
			strings.Replace(strings.Replace(validYAML, "schemaVersion: 2", "schemaVersion: 1", 1), "  memoryCapacityIncreaseMarginPercent: 25\n", "", 1),
			"  maximumConcurrentWorkers: 3\n", "  maximumConcurrentWorkers: 3\n  interactiveMaximumConcurrentWorkers: 2\n  interactiveIdleThreshold: 5m\n", 1),
		"v1 zero interactive cap": strings.Replace(
			strings.Replace(strings.Replace(validYAML, "schemaVersion: 2", "schemaVersion: 1", 1), "  memoryCapacityIncreaseMarginPercent: 25\n", "", 1),
			"  maximumConcurrentWorkers: 3\n", "  maximumConcurrentWorkers: 3\n  interactiveMaximumConcurrentWorkers: 0\n", 1),
		"malformed URL":              strings.Replace(validYAML, "https://github.com/melodic-software", "https://example.com/melodic-software", 1),
		"raw diagnostics bound":      strings.Replace(validYAML, "rawDiagnosticMaxInput: 512MiB", "rawDiagnosticMaxInput: 50MiB", 1),
		"UNC path":                   strings.Replace(validYAML, `'C:\Users\runner\AppData\Local\ci-runner\state'`, `'\\server\share\state'`, 1),
		"device namespace":           strings.Replace(validYAML, `'C:\Users\runner\AppData\Local\ci-runner\state'`, `'\\?\C:\ci-runner\state'`, 1),
		"alternate data stream":      strings.Replace(validYAML, `'C:\Users\runner\AppData\Local\ci-runner\state'`, `'C:\ci-runner\state:evil'`, 1),
		"reserved device":            strings.Replace(validYAML, `'C:\Users\runner\AppData\Local\ci-runner\state'`, `'C:\ci-runner\CON\state'`, 1),
		"nested runtime roots":       strings.Replace(validYAML, `'C:\Users\runner\AppData\Local\ci-runner\diagnostics'`, `'C:\Users\runner\AppData\Local\ci-runner\state\diagnostics'`, 1),
		"canonical equivalent roots": strings.Replace(validYAML, `'C:\Users\runner\AppData\Local\ci-runner\diagnostics'`, `'c:/users/RUNNER/AppData/Local/ci-runner/state'`, 1),
	}
	for name, input := range tests {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			if _, err := Load(strings.NewReader(input)); err == nil {
				t.Fatal("expected validation error")
			}
		})
	}
}

func TestRepositoryTargetMayOmitRunnerGroup(t *testing.T) {
	t.Parallel()
	input := strings.Replace(validYAML, "url: https://github.com/melodic-software", "url: https://github.com/kyle-sexton/dotfiles", 1)
	input = strings.Replace(input, "scope: organization", "scope: repository", 1)
	input = strings.Replace(input, "runnerGroup: ci-local-melo-desk-001", "runnerGroup: ''", 1)
	if _, err := Load(strings.NewReader(input)); err != nil {
		t.Fatal(err)
	}
}

func TestTargetURLRequiresOneCanonicalGitHubRepresentation(t *testing.T) {
	t.Parallel()
	for _, raw := range []string{
		"https://github.com/melodic-software/",
		"https://GitHub.com/melodic-software",
		"https://github.com/MELODIC-SOFTWARE",
		"https://github.com/%6delodic-software",
	} {
		if err := validateTargetURL("target.url", raw, ScopeOrganization); err == nil {
			t.Errorf("noncanonical URL accepted: %q", raw)
		}
	}
	if err := validateTargetURL("target.url", "https://github.com/melodic-software", ScopeOrganization); err != nil {
		t.Fatalf("canonical URL rejected: %v", err)
	}
}

func TestEnterpriseTargetLoadsWithRunnerGroup(t *testing.T) {
	t.Parallel()
	tests := map[string]string{
		"github.com": "https://github.com/enterprises/acme-corp",
		"ghe.com":    "https://acme.ghe.com/enterprises/acme-corp",
	}
	for name, targetURL := range tests {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			input := strings.Replace(validYAML, "url: https://github.com/melodic-software", "url: "+targetURL, 1)
			input = strings.Replace(input, "scope: organization", "scope: enterprise", 1)
			cfg, err := Load(strings.NewReader(input))
			if err != nil {
				t.Fatalf("Load(%s): %v", targetURL, err)
			}
			target := cfg.GitHub.Targets[0]
			if target.Scope != ScopeEnterprise || target.URL != targetURL || target.RunnerGroup != "ci-local-melo-desk-001" {
				t.Fatalf("target = %#v", target)
			}
		})
	}
}

func TestEnterpriseTargetRequiresRunnerGroup(t *testing.T) {
	t.Parallel()
	input := strings.Replace(validYAML, "url: https://github.com/melodic-software", "url: https://github.com/enterprises/acme-corp", 1)
	input = strings.Replace(input, "scope: organization", "scope: enterprise", 1)
	input = strings.Replace(input, "runnerGroup: ci-local-melo-desk-001", "runnerGroup: ''", 1)
	if _, err := Load(strings.NewReader(input)); err == nil || !strings.Contains(err.Error(), "runnerGroup") {
		t.Fatalf("error = %v, want runnerGroup rejection for enterprise target", err)
	}
}

func TestTargetURLAcceptsEnterpriseAndGHEHosts(t *testing.T) {
	t.Parallel()
	valid := []struct {
		scope Scope
		raw   string
	}{
		{ScopeOrganization, "https://github.com/melodic-software"},
		{ScopeOrganization, "https://acme.ghe.com/melodic-software"},
		{ScopeOrganization, "https://octo-corp-1.ghe.com/my-org"},
		{ScopeRepository, "https://github.com/melodic-software/ci-runner"},
		{ScopeRepository, "https://acme.ghe.com/melodic-software/ci-runner"},
		{ScopeEnterprise, "https://github.com/enterprises/acme-corp"},
		{ScopeEnterprise, "https://acme.ghe.com/enterprises/acme-corp"},
	}
	for _, tc := range valid {
		if err := validateTargetURL("target.url", tc.raw, tc.scope); err != nil {
			t.Errorf("validateTargetURL(%s, %q) unexpected error: %v", tc.scope, tc.raw, err)
		}
	}
}

func TestTargetURLRejectsInvalidEnterpriseAndUntrustedHosts(t *testing.T) {
	t.Parallel()
	invalid := []struct {
		name  string
		scope Scope
		raw   string
	}{
		{"enterprise missing slug", ScopeEnterprise, "https://github.com/enterprises"},
		{"enterprise extra segment", ScopeEnterprise, "https://github.com/enterprises/acme/extra"},
		{"enterprise wrong prefix", ScopeEnterprise, "https://github.com/orgs/acme"},
		{"enterprise repo path", ScopeEnterprise, "https://github.com/acme/repo"},
		{"enterprise uppercase prefix", ScopeEnterprise, "https://github.com/ENTERPRISES/acme"},
		{"enterprise uppercase slug", ScopeEnterprise, "https://github.com/enterprises/ACME"},
		{"enterprise trailing slash", ScopeEnterprise, "https://github.com/enterprises/acme/"},
		{"enterprise dot segment", ScopeEnterprise, "https://github.com/enterprises/."},
		{"enterprise dotdot segment", ScopeEnterprise, "https://github.com/enterprises/.."},
		{"enterprise encoded traversal", ScopeEnterprise, "https://github.com/enterprises/%2e%2e"},
		{"enterprise query", ScopeEnterprise, "https://github.com/enterprises/acme?x=1"},
		{"enterprise fragment", ScopeEnterprise, "https://github.com/enterprises/acme#frag"},
		{"enterprise http", ScopeEnterprise, "http://github.com/enterprises/acme"},
		{"enterprise credentials", ScopeEnterprise, "https://user@github.com/enterprises/acme"},
		{"enterprise port", ScopeEnterprise, "https://github.com:443/enterprises/acme"},
		{"repository enterprises prefix", ScopeRepository, "https://github.com/enterprises/acme"},
		{"organization enterprise path", ScopeOrganization, "https://github.com/enterprises/acme"},
		{"untrusted host", ScopeOrganization, "https://example.com/acme"},
		{"bare ghe apex", ScopeOrganization, "https://ghe.com/acme"},
		{"leading dot ghe", ScopeOrganization, "https://.ghe.com/acme"},
		{"multi-label ghe", ScopeOrganization, "https://sub.acme.ghe.com/acme"},
		{"leading hyphen ghe", ScopeOrganization, "https://-acme.ghe.com/acme"},
		{"trailing hyphen ghe", ScopeOrganization, "https://acme-.ghe.com/acme"},
		{"uppercase ghe tenant", ScopeOrganization, "https://ACME.ghe.com/acme"},
		{"uppercase ghe domain", ScopeOrganization, "https://acme.GHE.COM/acme"},
		{"suffix spoof ghe", ScopeOrganization, "https://evilghe.com/acme"},
		{"embedded ghe domain", ScopeOrganization, "https://acme.ghe.com.evil.com/acme"},
		{"ghe port", ScopeOrganization, "https://acme.ghe.com:443/acme"},
		{"ghe http", ScopeEnterprise, "http://acme.ghe.com/enterprises/acme"},
		{"ghe query", ScopeEnterprise, "https://acme.ghe.com/enterprises/acme?foo=bar"},
		{"ghe fragment", ScopeEnterprise, "https://acme.ghe.com/enterprises/acme#top"},
		{"unknown scope", Scope("user"), "https://github.com/octocat"},
	}
	for _, tc := range invalid {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			if err := validateTargetURL("target.url", tc.raw, tc.scope); err == nil {
				t.Fatalf("validateTargetURL(%s, %q) = nil, want rejection", tc.scope, tc.raw)
			}
		})
	}
}

func TestTargetLookupsUseTheMatchingTarget(t *testing.T) {
	t.Parallel()
	cpus := 4.0
	cfg := Config{
		GitHub: GitHub{Targets: []Target{
			{ID: "plain"},
			{ID: "custom", SeccompProfile: "userns", Resources: TargetResources{Worker: &WorkerOverrides{CPUs: &cpus}}},
		}},
		Resources: Resources{Worker: Worker{CPUs: 2, PIDs: 512}},
	}
	for id, want := range map[string]struct {
		profile string
		worker  Worker
		found   bool
	}{
		"plain":   {worker: Worker{CPUs: 2, PIDs: 512}, found: true},
		"custom":  {profile: "userns", worker: Worker{CPUs: 4, PIDs: 512}, found: true},
		"missing": {},
	} {
		worker, found := cfg.WorkerForTarget(id)
		if profile := cfg.SeccompProfileForTarget(id); profile != want.profile || worker != want.worker || found != want.found {
			t.Errorf("%s = %q, %#v, %t", id, profile, worker, found)
		}
	}
}

func TestSyntaxChecksResolveAliases(t *testing.T) {
	t.Parallel()
	for input, want := range map[string]string{
		"none: &none null\ngithub: {targets: [{seccompProfile: *none}]}":                              "github.targets[0].seccompProfile: must not be null or blank",
		"none: &none null\ngithub: {targets: [{resources: *none}]}":                                   "github.targets[0].resources: must not be null or blank",
		"none: &none null\ngithub: {targets: [{resources: {worker: *none}}]}":                         "github.targets[0].resources.worker: must not be null or blank",
		"none: &none null\nall: &all [{resources: {worker: {pids: *none}}}]\ngithub: {targets: *all}": "github.targets[0].resources.worker.pids: must not be null or blank",
		"two: &two 2\nschemaVersion: *two\nresources: {}":                                             "resources.memoryCapacityIncreaseMarginPercent is required by schemaVersion 2",
		"one: &one 1\nall: &all {workerMemoryBudget: 1GiB}\nschemaVersion: *one\nresources: *all":     "resources.workerMemoryBudget is not defined by schemaVersion 1",
		"none: &none null\nschemaVersion: 2\nresources: {worker: *none}":                              "resources.worker: must not be null or blank",
	} {
		var document yaml.Node
		if err := yaml.Unmarshal([]byte(input), &document); err != nil {
			t.Fatal(err)
		}
		err := errors.Join(validateTargetResourceSyntax(&document), validateResourceSchemaSyntax(&document))
		if err == nil || err.Error() != want {
			t.Errorf("%s: error = %v, want %q", input, err, want)
		}
	}
}
