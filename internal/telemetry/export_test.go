package telemetry

import (
	"context"
	"net/http"
	"net/http/httptest"
	"reflect"
	"strings"
	"testing"

	"go.opentelemetry.io/otel/sdk/metric"
	"go.opentelemetry.io/otel/sdk/resource"
	sdktrace "go.opentelemetry.io/otel/sdk/trace"
	"go.opentelemetry.io/otel/sdk/trace/tracetest"
)

func TestServiceResourceIdentityContract(t *testing.T) {
	t.Parallel()
	identity := newServiceResource("melo-desk-001", "1.2.3")
	want := map[string]string{
		"service.name":        "ci-runner-controller",
		"service.namespace":   "melodic-software",
		"service.version":     "1.2.3",
		"service.instance.id": "melo-desk-001",
		"host.name":           "melo-desk-001",
	}
	got := resourceAttributes(identity)
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("resource identity = %#v, want %#v", got, want)
	}

	reader := metric.NewManualReader()
	meters := metric.NewMeterProvider(metric.WithResource(identity), metric.WithReader(reader))
	spans := tracetest.NewInMemoryExporter()
	traces := sdktrace.NewTracerProvider(sdktrace.WithResource(identity), sdktrace.WithSyncer(spans))
	defer func() {
		_ = meters.Shutdown(context.Background())
		_ = traces.Shutdown(context.Background())
	}()

	recorder, err := newRecorder(traces, meters)
	if err != nil {
		t.Fatal(err)
	}
	_, finish := recorder.BeginReconcile(context.Background())
	finish(ReconcileSnapshot{Valid: true, Phase: "ready"}, nil)

	collected := collectMetrics(t, reader)
	metricAttrs := resourceAttributes(collected.Resource)
	if !reflect.DeepEqual(metricAttrs, want) {
		t.Fatalf("metric resource = %#v, want %#v", metricAttrs, want)
	}
	gotSpans := spans.GetSpans()
	if len(gotSpans) != 1 {
		t.Fatalf("spans = %d, want 1", len(gotSpans))
	}
	spanAttrs := resourceAttributes(gotSpans[0].Resource)
	if !reflect.DeepEqual(spanAttrs, want) {
		t.Fatalf("span resource = %#v, want %#v", spanAttrs, want)
	}
}

func resourceAttributes(source *resource.Resource) map[string]string {
	attributes := make(map[string]string, len(source.Attributes()))
	for _, attr := range source.Attributes() {
		attributes[string(attr.Key)] = attr.Value.String()
	}
	return attributes
}

func TestOTELHeadersAreNeverEchoedInProblems(t *testing.T) {
	clearTelemetryEnvironment(t)
	const secretHeader = "Authorization=Bearer super-secret-otlp-token"
	t.Setenv("OTEL_EXPORTER_OTLP_HEADERS", secretHeader)
	t.Setenv("OTEL_TRACES_EXPORTER", "invalid-exporter")
	_, problems := NewFromEnv(context.Background(), Options{HostID: "melo-desk-001", Version: "1.2.3"})
	if len(problems) == 0 {
		t.Fatal("expected exporter configuration problem")
	}
	for _, problem := range problems {
		if strings.Contains(problem.Error(), "super-secret-otlp-token") {
			t.Fatalf("telemetry problem leaked OTLP header: %v", problem)
		}
	}
}

func TestTelemetryIsDisabledWhenStandardOTELConfigurationIsUnset(t *testing.T) {
	clearTelemetryEnvironment(t)
	provider, problems := NewFromEnv(context.Background(), Options{HostID: "melo-desk-001", Version: "1.2.3"})
	if len(problems) != 0 {
		t.Fatalf("problems = %v", problems)
	}
	if provider.enabled || len(provider.shutdown) != 0 {
		t.Fatalf("unset telemetry created exporter state: %#v", provider)
	}
	if err := provider.Shutdown(context.Background()); err != nil {
		t.Fatal(err)
	}
}

func TestConfiguredExportUsesReviewedSettingsInsteadOfSignalEnvironment(t *testing.T) {
	clearTelemetryEnvironment(t)
	t.Setenv("OTEL_SDK_DISABLED", "true")
	t.Setenv("OTEL_TRACES_EXPORTER", "none")
	provider, problems := NewFromEnv(context.Background(), Options{
		HostID: "melo-desk-001", Version: "1.2.3",
		Export: &ExportConfig{
			Endpoint: "http://127.0.0.1:4317", Protocol: "grpc",
			Traces: true,
		},
	})
	if len(problems) != 0 || !provider.enabled || len(provider.shutdown) != 1 {
		t.Fatalf("configured provider = %#v, problems = %v", provider, problems)
	}
	if err := provider.Shutdown(context.Background()); err != nil {
		t.Fatal(err)
	}
}

func TestHTTPSignalEndpointUsesStandardSignalPaths(t *testing.T) {
	t.Parallel()
	if got := httpSignalEndpoint("http://collector:4318/base/", "traces"); got != "http://collector:4318/base/v1/traces" {
		t.Fatalf("trace endpoint = %q", got)
	}
	if got := httpSignalEndpoint("http://collector:4318", "metrics"); got != "http://collector:4318/v1/metrics" {
		t.Fatalf("metric endpoint = %q", got)
	}
}

func TestOTELSDKDisabledOverridesConfiguredEndpoint(t *testing.T) {
	clearTelemetryEnvironment(t)
	t.Setenv("OTEL_SDK_DISABLED", "true")
	t.Setenv("OTEL_EXPORTER_OTLP_ENDPOINT", "http://127.0.0.1:4318")
	provider, problems := NewFromEnv(context.Background(), Options{HostID: "melo-desk-001", Version: "1.2.3"})
	if len(problems) != 0 || provider.enabled {
		t.Fatalf("disabled provider = %#v, problems = %v", provider, problems)
	}
}

func TestInvalidSDKDisabledFailsSafelyWithoutExporter(t *testing.T) {
	clearTelemetryEnvironment(t)
	t.Setenv("OTEL_SDK_DISABLED", "sometimes")
	t.Setenv("OTEL_EXPORTER_OTLP_ENDPOINT", "http://127.0.0.1:4318")
	provider, problems := NewFromEnv(context.Background(), Options{HostID: "melo-desk-001", Version: "1.2.3"})
	if len(problems) != 1 || provider.enabled || !strings.Contains(problems[0].Error(), "OTEL_SDK_DISABLED") {
		t.Fatalf("provider = %#v, problems = %v", provider, problems)
	}
}

func TestSignalEnablementAndProtocolPrecedence(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name     string
		values   map[string]string
		enabled  bool
		protocol string
		wantErr  bool
	}{
		{name: "unset", values: map[string]string{}, protocol: "http/protobuf"},
		{name: "generic endpoint", values: map[string]string{"OTEL_EXPORTER_OTLP_ENDPOINT": "http://collector:4318"}, enabled: true, protocol: "http/protobuf"},
		{name: "explicit none wins", values: map[string]string{"OTEL_EXPORTER_OTLP_ENDPOINT": "http://collector:4318", "OTEL_TRACES_EXPORTER": "none"}, protocol: "http/protobuf"},
		{name: "explicit otlp defaults locally", values: map[string]string{"OTEL_TRACES_EXPORTER": "otlp"}, enabled: true, protocol: "http/protobuf"},
		{name: "signal protocol wins", values: map[string]string{"OTEL_TRACES_EXPORTER": "otlp", "OTEL_EXPORTER_OTLP_PROTOCOL": "http/protobuf", "OTEL_EXPORTER_OTLP_TRACES_PROTOCOL": "grpc"}, enabled: true, protocol: "grpc"},
		{name: "unsupported exporter", values: map[string]string{"OTEL_TRACES_EXPORTER": "console"}, protocol: "http/protobuf", wantErr: true},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			t.Parallel()
			lookup := mapLookup(test.values)
			enabled, enableErr := signalEnabled(lookup, "OTEL_TRACES_EXPORTER", "OTEL_EXPORTER_OTLP_TRACES_ENDPOINT")
			protocol, protocolErr := signalProtocol(lookup, "OTEL_EXPORTER_OTLP_TRACES_PROTOCOL")
			if (enableErr != nil || protocolErr != nil) != test.wantErr {
				t.Fatalf("enable error = %v, protocol error = %v", enableErr, protocolErr)
			}
			if enabled != test.enabled || protocol != test.protocol {
				t.Fatalf("enabled/protocol = %t/%q, want %t/%q", enabled, protocol, test.enabled, test.protocol)
			}
		})
	}
}

func TestStartupProbeDialsTheEnabledSignalEndpoint(t *testing.T) {
	collector := httptest.NewServer(http.NotFoundHandler())
	defer collector.Close()
	stopped := httptest.NewServer(http.NotFoundHandler())
	stopped.Close()
	for name, values := range map[string]map[string]string{
		"signal endpoint over the generic one": {
			"OTEL_EXPORTER_OTLP_ENDPOINT": stopped.URL, "OTEL_EXPORTER_OTLP_TRACES_ENDPOINT": collector.URL,
		},
		"disabled signal endpoint is ignored": {
			"OTEL_TRACES_EXPORTER": "none", "OTEL_EXPORTER_OTLP_TRACES_ENDPOINT": stopped.URL,
			"OTEL_EXPORTER_OTLP_METRICS_ENDPOINT": collector.URL,
		},
	} {
		t.Run(name, func(t *testing.T) {
			clearTelemetryEnvironment(t)
			for variable, value := range values {
				t.Setenv(variable, value)
			}
			notices := make(chan ExportNotice, 8)
			provider, problems := NewFromEnv(context.Background(), Options{
				HostID: "melo-desk-001", Version: "1.2.3", OnExportNotice: func(notice ExportNotice) { notices <- notice },
			})
			startupNotices := len(notices)
			stop, cancel := context.WithCancel(context.Background())
			cancel()
			_ = provider.Shutdown(stop)
			if len(problems) != 0 || !provider.enabled || startupNotices != 0 {
				t.Fatalf("enabled = %t, problems = %v, startup notices = %d, want a silent probe", provider.enabled, problems, startupNotices)
			}
		})
	}
}

func mapLookup(values map[string]string) environmentLookup {
	return func(key string) (string, bool) {
		value, found := values[key]
		return value, found
	}
}

func clearTelemetryEnvironment(t *testing.T) {
	t.Helper()
	for _, variable := range []string{
		"OTEL_SDK_DISABLED", "OTEL_TRACES_EXPORTER", "OTEL_METRICS_EXPORTER",
		"OTEL_EXPORTER_OTLP_ENDPOINT", "OTEL_EXPORTER_OTLP_TRACES_ENDPOINT",
		"OTEL_EXPORTER_OTLP_METRICS_ENDPOINT", "OTEL_EXPORTER_OTLP_PROTOCOL",
		"OTEL_EXPORTER_OTLP_TRACES_PROTOCOL", "OTEL_EXPORTER_OTLP_METRICS_PROTOCOL",
		"OTEL_METRIC_EXPORT_INTERVAL", "OTEL_METRIC_EXPORT_TIMEOUT",
	} {
		t.Setenv(variable, "")
	}
}

func TestStartupProbeDialsTheSignalSpecificEndpoint(t *testing.T) {
	collector := httptest.NewServer(http.NotFoundHandler())
	defer collector.Close()
	unused := httptest.NewServer(http.NotFoundHandler())
	unused.Close()
	for signal, disabled := range map[string]string{"TRACES": "METRICS", "METRICS": "TRACES"} {
		t.Run(signal, func(t *testing.T) {
			clearTelemetryEnvironment(t)
			t.Setenv("OTEL_"+disabled+"_EXPORTER", "none")
			t.Setenv("OTEL_EXPORTER_OTLP_ENDPOINT", unused.URL)
			t.Setenv("OTEL_EXPORTER_OTLP_"+signal+"_ENDPOINT", collector.URL)
			var notices []ExportNotice
			provider, problems := NewFromEnv(context.Background(), Options{
				HostID: "melo-desk-001", Version: "1.2.3",
				OnExportNotice: func(notice ExportNotice) { notices = append(notices, notice) },
			})
			if len(problems) != 0 || !provider.enabled || len(notices) != 0 {
				t.Fatalf("enabled = %t, problems = %v, notices = %#v, want no startup notice", provider.enabled, problems, notices)
			}
			_ = provider.Shutdown(context.Background())
		})
	}
}
