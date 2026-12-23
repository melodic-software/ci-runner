package telemetry

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"go.opentelemetry.io/otel/sdk/metric/metricdata"
)

func failedExport(signal exportSignal, message string) error {
	return &signalExportError{signal: signal, err: errors.New(message)}
}

func newRecordingSink(notices *[]ExportNotice, tracesEnabled, metricsEnabled bool) *exportDegradedSink {
	return newExportDegradedSink(func(notice ExportNotice) {
		*notices = append(*notices, notice)
	}, time.Minute, tracesEnabled, metricsEnabled)
}

func TestExportDegradedSinkLogsUnreachableOnce(t *testing.T) {
	t.Parallel()
	var notices []ExportNotice
	sink := newRecordingSink(&notices, true, true)

	exportErr := failedExport(exportSignalTraces, `traces export: exporter export timeout: rpc error: code = Unavailable desc = connection refused`)
	for range 5 {
		sink.handle(exportErr)
	}

	if len(notices) != 1 {
		t.Fatalf("notices = %#v, want one unreachable notice", notices)
	}
	if notices[0].Kind != ExportNoticeUnreachable || notices[0].Err != exportErr {
		t.Fatalf("first notice = %#v", notices[0])
	}
}

func TestExportDegradedSinkEmitsSummaryAfterInterval(t *testing.T) {
	t.Parallel()
	now := time.Unix(0, 0)
	var notices []ExportNotice
	sink := newRecordingSink(&notices, false, true)
	sink.now = func() time.Time { return now }

	exportErr := failedExport(exportSignalMetrics, "metrics export: exporter export timeout: dial tcp 127.0.0.1:4317: connect: connection refused")
	sink.handle(exportErr)
	sink.handle(exportErr)
	sink.handle(exportErr)

	now = now.Add(time.Minute)
	sink.handle(exportErr)

	if len(notices) != 2 {
		t.Fatalf("notices = %#v, want unreachable + summary", notices)
	}
	if notices[1].Kind != ExportNoticeDegradedSummary || notices[1].Suppressed != 3 {
		t.Fatalf("summary notice = %#v", notices[1])
	}
}

func TestExportDegradedSinkLogsRestoredAfterSuccess(t *testing.T) {
	t.Parallel()
	var notices []ExportNotice
	sink := newRecordingSink(&notices, true, false)

	exportErr := failedExport(exportSignalTraces, "traces export: exporter export timeout")
	sink.handle(exportErr)
	sink.recordSuccess(exportSignalTraces)

	if len(notices) != 2 {
		t.Fatalf("notices = %#v, want unreachable + restored", notices)
	}
	if notices[1].Kind != ExportNoticeRestored {
		t.Fatalf("restored notice = %#v", notices[1])
	}

	sink.handle(exportErr)
	if len(notices) != 3 || notices[2].Kind != ExportNoticeUnreachable {
		t.Fatalf("notices after second outage = %#v", notices)
	}
}

func TestExportDegradedSinkRestoresOnlyAfterAllSignalsRecover(t *testing.T) {
	t.Parallel()
	var notices []ExportNotice
	sink := newRecordingSink(&notices, true, true)

	traceErr := failedExport(exportSignalTraces, "traces export: exporter export timeout")
	metricErr := failedExport(exportSignalMetrics, "metrics export: exporter export timeout")
	sink.handle(traceErr)
	sink.handle(metricErr)
	sink.recordSuccess(exportSignalTraces)

	for _, notice := range notices {
		if notice.Kind == ExportNoticeRestored {
			t.Fatalf("restored emitted while metrics still failing: notices = %#v", notices)
		}
	}

	sink.recordSuccess(exportSignalMetrics)
	if len(notices) != 2 || notices[0].Kind != ExportNoticeUnreachable || notices[1].Kind != ExportNoticeRestored {
		t.Fatalf("notices = %#v, want unreachable then restored after both signals recover", notices)
	}
}

func TestRejectedMetricUploadDegradesOnlyMetrics(t *testing.T) {
	t.Parallel()
	collector := httptest.NewServer(http.NotFoundHandler())
	defer collector.Close()
	upload, err := newMetricExporter(context.Background(), "http/protobuf", collector.URL)
	if err != nil {
		t.Fatal(err)
	}
	var notices []ExportNotice
	sink := newRecordingSink(&notices, true, true)
	exporter := &instrumentedMetricExporter{Exporter: upload, sink: sink}
	for range 3 {
		sink.handle(exporter.Export(context.Background(), &metricdata.ResourceMetrics{}))
	}
	sink.recordSuccess(exportSignalMetrics)
	if len(notices) != 2 || notices[0].Kind != ExportNoticeUnreachable || notices[1].Kind != ExportNoticeRestored {
		t.Fatalf("notices = %#v, want one unreachable then restored", notices)
	}
}

func TestExportDegradedSinkPassesThroughNonExportErrors(t *testing.T) {
	t.Parallel()
	var notices []ExportNotice
	sink := newRecordingSink(&notices, true, true)

	otherErr := errors.New("duplicate metric instrument registration")
	sink.handle(otherErr)
	sink.handle(otherErr)

	if len(notices) != 2 || notices[0].Kind != ExportNoticeOther || notices[1].Kind != ExportNoticeOther {
		t.Fatalf("notices = %#v", notices)
	}
}

func TestExportDegradedSinkStartupProbeDoesNotDuplicateUnreachableNotice(t *testing.T) {
	t.Parallel()
	var notices []ExportNotice
	sink := newRecordingSink(&notices, true, true)

	probeErr := errors.New("OTLP endpoint probe failed: dial tcp 127.0.0.1:4317: connect: connection refused")
	sink.markUnreachable(probeErr)
	sink.handle(failedExport(exportSignalTraces, "traces export: exporter export timeout"))

	if len(notices) != 1 || notices[0].Kind != ExportNoticeUnreachable {
		t.Fatalf("notices = %#v, want single startup unreachable notice", notices)
	}
}

func TestEndpointHostPort(t *testing.T) {
	t.Parallel()
	tests := []struct {
		endpoint string
		protocol string
		host     string
		port     string
	}{
		{endpoint: "http://127.0.0.1:4317", protocol: "grpc", host: "127.0.0.1", port: "4317"},
		{endpoint: "http://collector:4318/base", protocol: "http/protobuf", host: "collector", port: "4318"},
		{endpoint: "", protocol: "grpc", host: "127.0.0.1", port: "4317"},
		{endpoint: "", protocol: "http/protobuf", host: "127.0.0.1", port: "4318"},
		{endpoint: "https://collector", protocol: "http/protobuf", host: "collector", port: "443"},
		{endpoint: "http://collector", protocol: "http/protobuf", host: "collector", port: "80"},
		{endpoint: "collector", protocol: "http/protobuf", host: "collector", port: "4318"},
		{endpoint: "collector:4317", protocol: "grpc", host: "collector", port: "4317"},
	}
	for _, test := range tests {
		host, port, err := endpointHostPort(test.endpoint, test.protocol)
		if err != nil {
			t.Fatalf("endpointHostPort(%q, %q) = %v", test.endpoint, test.protocol, err)
		}
		if host != test.host || port != test.port {
			t.Fatalf("endpointHostPort(%q, %q) = %q:%q, want %q:%q", test.endpoint, test.protocol, host, port, test.host, test.port)
		}
	}
}
