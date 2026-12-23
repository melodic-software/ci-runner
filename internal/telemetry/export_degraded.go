package telemetry

import (
	"context"
	"errors"
	"net"
	"net/url"
	"strings"
	"sync"
	"time"

	"go.opentelemetry.io/otel/sdk/metric"
	"go.opentelemetry.io/otel/sdk/metric/metricdata"
	sdktrace "go.opentelemetry.io/otel/sdk/trace"
)

const defaultExportDegradedSummaryInterval = 5 * time.Minute

// ExportNoticeKind classifies OTLP export logging events for graceful degradation.
type ExportNoticeKind int

const (
	ExportNoticeUnreachable ExportNoticeKind = iota
	ExportNoticeDegradedSummary
	ExportNoticeRestored
	ExportNoticeOther
)

// ExportNotice is emitted instead of forwarding every export-cycle failure to the
// controller log.
type ExportNotice struct {
	Kind       ExportNoticeKind
	Err        error
	Suppressed uint64
}

type exportSignal int

const (
	exportSignalTraces exportSignal = iota
	exportSignalMetrics
)

type signalExportError struct {
	signal exportSignal
	err    error
}

func (e *signalExportError) Error() string { return e.err.Error() }

func (e *signalExportError) Unwrap() error { return e.err }

type exportDegradedSink struct {
	notify          func(ExportNotice)
	mu              sync.Mutex
	enabled         map[exportSignal]struct{}
	degraded        map[exportSignal]struct{}
	suppressed      uint64
	lastErr         error
	lastSummaryAt   time.Time
	summaryInterval time.Duration
	now             func() time.Time
}

func newExportDegradedSink(notify func(ExportNotice), summaryInterval time.Duration, tracesEnabled, metricsEnabled bool) *exportDegradedSink {
	if notify == nil {
		notify = func(ExportNotice) {}
	}
	if summaryInterval <= 0 {
		summaryInterval = defaultExportDegradedSummaryInterval
	}
	enabled := make(map[exportSignal]struct{})
	if tracesEnabled {
		enabled[exportSignalTraces] = struct{}{}
	}
	if metricsEnabled {
		enabled[exportSignalMetrics] = struct{}{}
	}
	return &exportDegradedSink{
		notify:          notify,
		enabled:         enabled,
		degraded:        make(map[exportSignal]struct{}),
		summaryInterval: summaryInterval,
		now:             time.Now,
	}
}

func (s *exportDegradedSink) handle(err error) {
	if err == nil {
		return
	}
	var failure *signalExportError
	if !errors.As(err, &failure) {
		s.notify(ExportNotice{Kind: ExportNoticeOther, Err: err})
		return
	}

	s.mu.Lock()
	defer s.mu.Unlock()

	wasDegraded := len(s.degraded) > 0
	s.degraded[failure.signal] = struct{}{}
	if !wasDegraded {
		s.enterDegradedLocked(err)
		return
	}

	s.suppressed++
	if s.now().Sub(s.lastSummaryAt) >= s.summaryInterval {
		s.emitSummaryLocked()
	}
}

func (s *exportDegradedSink) enterDegradedLocked(err error) {
	s.lastErr = err
	s.suppressed = 0
	s.lastSummaryAt = s.now()
	s.notify(ExportNotice{Kind: ExportNoticeUnreachable, Err: err})
}

func (s *exportDegradedSink) recordExport(signal exportSignal, err error) error {
	if err != nil {
		return &signalExportError{signal: signal, err: err}
	}
	s.recordSuccess(signal)
	return nil
}

func (s *exportDegradedSink) recordSuccess(signal exportSignal) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if _, degraded := s.degraded[signal]; !degraded {
		return
	}
	delete(s.degraded, signal)
	if len(s.degraded) > 0 {
		return
	}
	s.suppressed = 0
	s.lastErr = nil
	s.notify(ExportNotice{Kind: ExportNoticeRestored})
}

func (s *exportDegradedSink) markUnreachable(err error) {
	if err == nil {
		err = errors.New("OTLP endpoint unreachable")
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if len(s.degraded) > 0 {
		return
	}
	for signal := range s.enabled {
		s.degraded[signal] = struct{}{}
	}
	s.enterDegradedLocked(err)
}

func (s *exportDegradedSink) emitSummaryLocked() {
	s.notify(ExportNotice{
		Kind:       ExportNoticeDegradedSummary,
		Err:        s.lastErr,
		Suppressed: s.suppressed,
	})
	s.suppressed = 0
	s.lastSummaryAt = s.now()
}

func probeEndpointReachable(endpoint, protocol string) error {
	host, port, err := endpointHostPort(endpoint, protocol)
	if err != nil {
		return err
	}
	dialer := net.Dialer{Timeout: 2 * time.Second}
	conn, err := dialer.Dial("tcp", net.JoinHostPort(host, port))
	if err != nil {
		return err
	}
	return conn.Close()
}

func endpointHostPort(endpoint, protocol string) (string, string, error) {
	endpoint = strings.TrimSpace(endpoint)
	if endpoint == "" {
		return "127.0.0.1", defaultOTLPPort(protocol), nil
	}
	explicitScheme := strings.Contains(endpoint, "://")
	if !explicitScheme {
		endpoint = "http://" + endpoint
	}
	parsed, err := url.Parse(endpoint)
	if err != nil {
		return "", "", err
	}
	host := parsed.Hostname()
	if host == "" {
		return "", "", errors.New("telemetry endpoint must include a host")
	}
	port := parsed.Port()
	if port == "" {
		if explicitScheme {
			switch parsed.Scheme {
			case "https":
				port = "443"
			case "http":
				port = "80"
			default:
				port = defaultOTLPPort(protocol)
			}
		} else {
			port = defaultOTLPPort(protocol)
		}
	}
	return host, port, nil
}

func defaultOTLPPort(protocol string) string {
	if protocol == "grpc" {
		return "4317"
	}
	return "4318"
}

type instrumentedTraceExporter struct {
	sdktrace.SpanExporter
	sink *exportDegradedSink
}

func (e *instrumentedTraceExporter) ExportSpans(ctx context.Context, spans []sdktrace.ReadOnlySpan) error {
	return e.sink.recordExport(exportSignalTraces, e.SpanExporter.ExportSpans(ctx, spans))
}

type instrumentedMetricExporter struct {
	metric.Exporter
	sink *exportDegradedSink
}

func (e *instrumentedMetricExporter) Export(ctx context.Context, metrics *metricdata.ResourceMetrics) error {
	return e.sink.recordExport(exportSignalMetrics, e.Exporter.Export(ctx, metrics))
}
