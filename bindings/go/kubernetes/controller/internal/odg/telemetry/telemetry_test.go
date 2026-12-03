package telemetry_test

import (
	"bytes"
	"context"
	"encoding/json/v2"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/prometheus/client_golang/prometheus"
	dto "github.com/prometheus/client_model/go"
	"github.com/stretchr/testify/require"
	"go.opentelemetry.io/otel"
	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/metric"
	sdktrace "go.opentelemetry.io/otel/sdk/trace"
	"go.opentelemetry.io/otel/sdk/trace/tracetest"
	"go.opentelemetry.io/otel/trace"
	"go.opentelemetry.io/otel/trace/noop"

	telemetryv1alpha1 "ocm.software/open-component-model/bindings/go/kubernetes/controller/internal/odg/spec/telemetry/v1alpha1"
	"ocm.software/open-component-model/bindings/go/kubernetes/controller/internal/odg/telemetry"
)

// The tests of this package set the process-wide OpenTelemetry state, so none of them
// runs in parallel, and each creates what it measures after its own Setup.

// setup calls Setup with a registry of its own and stops the telemetry with the test.
func setup(t *testing.T, cfg *telemetryv1alpha1.Config, client *http.Client) (*prometheus.Registry, func(context.Context) error) {
	t.Helper()
	registry := prometheus.NewRegistry()
	shutdown, err := telemetry.Setup(t.Context(), telemetry.Options{
		Config:             cfg,
		DefaultServiceName: "odg-test",
		Version:            "1.2.3",
		Registerer:         registry,
		HTTPClient:         client,
	})
	require.NoError(t, err)
	var once sync.Once
	stop := func(ctx context.Context) (err error) {
		once.Do(func() { err = shutdown(ctx) })
		return err
	}
	t.Cleanup(func() {
		_ = stop(context.Background())
		otel.SetTracerProvider(noop.NewTracerProvider())
	})
	return registry, stop
}

// families gathers the registry and returns its metric families by name.
func families(t *testing.T, registry *prometheus.Registry) map[string]*dto.MetricFamily {
	t.Helper()
	gathered, err := registry.Gather()
	require.NoError(t, err)
	byName := make(map[string]*dto.MetricFamily, len(gathered))
	for _, family := range gathered {
		byName[family.GetName()] = family
	}
	return byName
}

func labels(m *dto.Metric) map[string]string {
	result := make(map[string]string, len(m.GetLabel()))
	for _, label := range m.GetLabel() {
		result[label.GetName()] = label.GetValue()
	}
	return result
}

func TestCoreMetricsAreScrapedUnderTheirContractNames(t *testing.T) {
	r := require.New(t)
	registry, _ := setup(t, nil, nil)
	meter := telemetry.Meter()

	tasks, err := meter.Int64ObservableGauge(telemetry.MetricScanTasks)
	r.NoError(err)
	_, err = meter.RegisterCallback(func(_ context.Context, o metric.Observer) error {
		o.ObserveInt64(tasks, 7, metric.WithAttributes(
			attribute.String(telemetry.AttrKind, "content"),
			attribute.String(telemetry.AttrScanner, "trivy"),
			attribute.String(telemetry.AttrState, "pending"),
		))
		return nil
	}, tasks)
	r.NoError(err)

	result := metric.WithAttributes(
		attribute.String(telemetry.AttrScanner, "trivy"),
		attribute.String(telemetry.AttrKind, "content"),
		attribute.String(telemetry.AttrStatus, "succeeded"),
	)
	scans, err := meter.Int64Counter(telemetry.MetricScans)
	r.NoError(err)
	scans.Add(t.Context(), 1, result)
	duration, err := meter.Float64Histogram(telemetry.MetricScanDuration,
		metric.WithUnit(telemetry.UnitSeconds),
		metric.WithExplicitBucketBoundaries(telemetry.ScanDurationBuckets()...))
	r.NoError(err)
	duration.Record(t.Context(), 42, result)

	got := families(t, registry)
	r.Len(got, 3, "only the three instruments are exposed: no target_info, nothing else")

	gauge := got["ocm_system_ocm_k8s_toolkit_scan_tasks"]
	r.NotNil(gauge)
	r.Equal(dto.MetricType_GAUGE, gauge.GetType())
	r.Len(gauge.GetMetric(), 1)
	r.InDelta(7, gauge.GetMetric()[0].GetGauge().GetValue(), 0)
	// Exactly the attributes it was recorded with: no otel_scope_* labels.
	r.Equal(map[string]string{"kind": "content", "scanner": "trivy", "state": "pending"}, labels(gauge.GetMetric()[0]))

	counter := got["ocm_system_ocm_k8s_toolkit_scans_total"]
	r.NotNil(counter)
	r.Equal(dto.MetricType_COUNTER, counter.GetType())
	r.InDelta(1, counter.GetMetric()[0].GetCounter().GetValue(), 0)
	r.Equal(map[string]string{"kind": "content", "scanner": "trivy", "status": "succeeded"}, labels(counter.GetMetric()[0]))

	histogram := got["ocm_system_ocm_k8s_toolkit_scan_duration_seconds"]
	r.NotNil(histogram)
	r.Equal(dto.MetricType_HISTOGRAM, histogram.GetType())
	r.Equal(map[string]string{"kind": "content", "scanner": "trivy", "status": "succeeded"}, labels(histogram.GetMetric()[0]))
	var bounds []float64
	for _, bucket := range histogram.GetMetric()[0].GetHistogram().GetBucket() {
		bounds = append(bounds, bucket.GetUpperBound())
	}
	r.Equal([]float64{1, 5, 15, 30, 60, 120, 300, 600, 900, 1800}, bounds)
}

// TestEveryMetricIsScrapedUnderTheNameTheChartUses creates every instrument as its
// constant documents it and pins the scrape names the alerts and the dashboard use.
func TestEveryMetricIsScrapedUnderTheNameTheChartUses(t *testing.T) {
	const (
		gauge = iota
		counter
		histogram
	)
	instruments := []struct {
		name, unit string
		kind       int
		buckets    []float64
		scraped    string
	}{
		{name: telemetry.MetricScanTasks, kind: gauge, scraped: "ocm_system_ocm_k8s_toolkit_scan_tasks"},
		{name: telemetry.MetricScans, kind: counter, scraped: "ocm_system_ocm_k8s_toolkit_scans_total"},
		{name: telemetry.MetricScanDuration, unit: telemetry.UnitSeconds, kind: histogram, buckets: telemetry.ScanDurationBuckets(), scraped: "ocm_system_ocm_k8s_toolkit_scan_duration_seconds"},
		{name: telemetry.MetricScanTasksOldestPendingAge, unit: telemetry.UnitSeconds, kind: gauge, scraped: "ocm_system_ocm_k8s_toolkit_scan_tasks_oldest_pending_age_seconds"},
		{name: telemetry.MetricRematchWaveAge, unit: telemetry.UnitSeconds, kind: gauge, scraped: "ocm_system_ocm_k8s_toolkit_rematch_wave_age_seconds"},
		{name: telemetry.MetricRematchWaveDuration, unit: telemetry.UnitSeconds, kind: histogram, buckets: telemetry.RematchWaveDurationBuckets(), scraped: "ocm_system_ocm_k8s_toolkit_rematch_wave_duration_seconds"},
		{name: telemetry.MetricPolicyExpansionLag, unit: telemetry.UnitSeconds, kind: gauge, scraped: "ocm_system_ocm_k8s_toolkit_policy_expansion_lag_seconds"},
		{name: telemetry.MetricPolicyExpansions, kind: counter, scraped: "ocm_system_ocm_k8s_toolkit_policy_expansions_total"},
		{name: telemetry.MetricSummaryDirtyAge, unit: telemetry.UnitSeconds, kind: gauge, scraped: "ocm_system_ocm_k8s_toolkit_summary_dirty_age_seconds"},
		{name: telemetry.MetricScanTasksReaped, kind: counter, scraped: "ocm_system_ocm_k8s_toolkit_scan_tasks_reaped_total"},
		{name: telemetry.MetricMaintenanceLastSuccessTimestamp, unit: telemetry.UnitSeconds, kind: gauge, scraped: "ocm_system_ocm_k8s_toolkit_maintenance_last_success_timestamp_seconds"},
		{name: telemetry.MetricPartitionDefaultRows, kind: gauge, scraped: "ocm_system_ocm_k8s_toolkit_partition_default_rows"},
		{name: telemetry.MetricOperationsRunningAge, unit: telemetry.UnitSeconds, kind: gauge, scraped: "ocm_system_ocm_k8s_toolkit_operations_running_age_seconds"},
		{name: telemetry.MetricRateLimitDenied, kind: counter, scraped: "ocm_system_ocm_k8s_toolkit_rate_limit_denied_total"},
		{name: telemetry.MetricScanTaskReleases, kind: counter, scraped: "ocm_system_ocm_k8s_toolkit_scan_task_releases_total"},
		{name: telemetry.MetricScannerChangeFeedLastSuccessTimestamp, unit: telemetry.UnitSeconds, kind: gauge, scraped: "ocm_system_ocm_k8s_toolkit_scanner_change_feed_last_success_timestamp_seconds"},
		{name: telemetry.MetricArtifactScansStale, kind: gauge, scraped: "ocm_system_ocm_k8s_toolkit_artifact_scans_stale"},
		{name: telemetry.MetricExternalAssessmentChanges, kind: counter, scraped: "ocm_system_ocm_k8s_toolkit_external_assessment_changes_total"},
		{name: telemetry.MetricSourceSilentChanges, kind: counter, scraped: "ocm_system_ocm_k8s_toolkit_source_silent_changes_total"},
		{name: telemetry.MetricSourceWritebacks, kind: counter, scraped: "ocm_system_ocm_k8s_toolkit_source_writebacks_total"},
		{name: telemetry.MetricSourceWritebacksPending, kind: gauge, scraped: "ocm_system_ocm_k8s_toolkit_source_writebacks_pending"},
		{name: telemetry.MetricEvidenceDocuments, kind: counter, scraped: "ocm_system_ocm_k8s_toolkit_evidence_documents_total"},
		{name: telemetry.MetricEvidenceStored, unit: telemetry.UnitBytes, kind: counter, scraped: "ocm_system_ocm_k8s_toolkit_evidence_stored_bytes_total"},
		{name: telemetry.MetricEvidenceSize, unit: telemetry.UnitBytes, kind: gauge, scraped: "ocm_system_ocm_k8s_toolkit_evidence_size_bytes"},
		{name: telemetry.MetricScanFetches, kind: counter, scraped: "ocm_system_ocm_k8s_toolkit_scan_fetches_total"},
	}

	r := require.New(t)
	registry, _ := setup(t, nil, nil)
	meter := telemetry.Meter()

	want := make(map[string]dto.MetricType, len(instruments))
	for _, instrument := range instruments {
		switch instrument.kind {
		case gauge:
			g, err := meter.Float64Gauge(instrument.name, metric.WithUnit(instrument.unit))
			r.NoError(err)
			g.Record(t.Context(), 1)
			want[instrument.scraped] = dto.MetricType_GAUGE
		case counter:
			c, err := meter.Int64Counter(instrument.name, metric.WithUnit(instrument.unit))
			r.NoError(err)
			c.Add(t.Context(), 1)
			want[instrument.scraped] = dto.MetricType_COUNTER
		case histogram:
			h, err := meter.Float64Histogram(instrument.name, metric.WithUnit(instrument.unit),
				metric.WithExplicitBucketBoundaries(instrument.buckets...))
			r.NoError(err)
			h.Record(t.Context(), 1)
			want[instrument.scraped] = dto.MetricType_HISTOGRAM
		}
	}

	got := make(map[string]dto.MetricType, len(instruments))
	for name, family := range families(t, registry) {
		got[name] = family.GetType()
		for _, series := range family.GetMetric() {
			r.Empty(series.GetLabel(), "%s: a series recorded without attributes has no labels", name)
		}
	}
	r.Equal(want, got)
}

func TestSetupWithoutEndpointPushesNothingAndLeavesTheTracerProviderAlone(t *testing.T) {
	r := require.New(t)
	var logged bytes.Buffer
	previous := slog.Default()
	slog.SetDefault(slog.New(slog.NewTextHandler(&logged, nil)))
	t.Cleanup(func() { slog.SetDefault(previous) })

	before := otel.GetTracerProvider()
	_, stop := setup(t, &telemetryv1alpha1.Config{ServiceName: "odg"}, nil)
	r.Equal(before, otel.GetTracerProvider(), "without an endpoint the global tracer provider is not replaced")

	_, span := telemetry.Tracer().Start(t.Context(), "nobody records this")
	r.False(span.IsRecording())
	span.End()

	r.NoError(stop(t.Context()))
	r.Contains(logged.String(), "telemetry.config has no otlp.endpoint; OTLP export disabled")
}

// collector is an OTLP/HTTP receiver that remembers what was posted to it.
type collector struct {
	mu       sync.Mutex
	requests []collected
}

type collected struct {
	path, contentType, userAgent string
	body                         []byte
}

func (c *collector) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	body, _ := io.ReadAll(r.Body)
	c.mu.Lock()
	c.requests = append(c.requests, collected{
		path:        r.Method + " " + r.URL.Path,
		contentType: r.Header.Get("Content-Type"),
		userAgent:   r.Header.Get("X-Test-Client"),
		body:        body,
	})
	c.mu.Unlock()
	w.Header().Set("Content-Type", "application/x-protobuf")
}

func (c *collector) posted(path string) []collected {
	c.mu.Lock()
	defer c.mu.Unlock()
	var result []collected
	for _, request := range c.requests {
		if request.path == path {
			result = append(result, request)
		}
	}
	return result
}

// markingTransport marks every request, to show whose client sent it.
type markingTransport struct{ next http.RoundTripper }

func (m markingTransport) RoundTrip(r *http.Request) (*http.Response, error) {
	r = r.Clone(r.Context())
	r.Header.Set("X-Test-Client", "given")
	return m.next.RoundTrip(r)
}

func TestSetupWithEndpointPushesTracesAndMetrics(t *testing.T) {
	r := require.New(t)
	received := &collector{}
	server := httptest.NewServer(received)
	t.Cleanup(server.Close)

	// A trailing slash is not part of the endpoint.
	cfg := &telemetryv1alpha1.Config{OTLP: telemetryv1alpha1.OTLP{Endpoint: server.URL + "/"}}
	_, stop := setup(t, cfg, &http.Client{Transport: markingTransport{next: http.DefaultTransport}})

	_, span := telemetry.Tracer().Start(t.Context(), "odg.scan_task")
	r.True(span.IsRecording(), "with an endpoint spans are recorded")
	span.End()
	scans, err := telemetry.Meter().Int64Counter(telemetry.MetricScans)
	r.NoError(err)
	scans.Add(t.Context(), 1)

	r.NoError(stop(t.Context()), "shutdown flushes both signals")

	traces := received.posted("POST /v1/traces")
	// Exactly one: an exporter that traced its own export would post again.
	r.Len(traces, 1)
	r.Equal("application/x-protobuf", traces[0].contentType)
	r.Equal("given", traces[0].userAgent, "the exporter uses the HTTP client it was given")
	r.Contains(string(traces[0].body), "odg.scan_task")
	// The default service name and the version are in the resource.
	r.Contains(string(traces[0].body), "odg-test")
	r.Contains(string(traces[0].body), "1.2.3")

	metrics := received.posted("POST /v1/metrics")
	r.NotEmpty(metrics)
	r.Equal("application/x-protobuf", metrics[0].contentType)
	r.Equal("given", metrics[0].userAgent)
	r.Contains(string(metrics[0].body), telemetry.MetricScans)
	r.Len(received.posted("POST /v1/traces"), 1)
}

func TestFailuresOfTheExportAreLogged(t *testing.T) {
	r := require.New(t)
	logged := &syncBuffer{}
	previous := slog.Default()
	slog.SetDefault(slog.New(slog.NewTextHandler(logged, nil)))
	t.Cleanup(func() { slog.SetDefault(previous) })

	server := httptest.NewServer(http.NotFoundHandler())
	endpoint := server.URL
	server.Close() // Nobody listens there any more.

	cfg := &telemetryv1alpha1.Config{OTLP: telemetryv1alpha1.OTLP{Endpoint: endpoint}}
	_, stop := setup(t, cfg, &http.Client{Timeout: 5 * time.Second})
	_, span := telemetry.Tracer().Start(t.Context(), "lost")
	span.End()

	// Setup succeeds without a collector; the failure shows when something is exported.
	_ = stop(t.Context())
	r.Contains(logged.String(), "opentelemetry failed")
}

type syncBuffer struct {
	mu     sync.Mutex
	buffer bytes.Buffer
}

func (b *syncBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buffer.Write(p)
}

func (b *syncBuffer) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buffer.String()
}

func TestSetupRejectsWhatWouldMisbehaveSilently(t *testing.T) {
	tests := []struct {
		name    string
		options telemetry.Options
		wantErr string
	}{
		{
			name:    "no registerer",
			options: telemetry.Options{},
			wantErr: "a prometheus registerer is required",
		},
		{
			name: "an endpoint without scheme",
			options: telemetry.Options{
				Registerer: prometheus.NewRegistry(),
				HTTPClient: http.DefaultClient,
				Config:     &telemetryv1alpha1.Config{OTLP: telemetryv1alpha1.OTLP{Endpoint: "collector.invalid:4318"}},
			},
			wantErr: `invalid otlp.endpoint "collector.invalid:4318"`,
		},
		{
			name: "an endpoint without host",
			options: telemetry.Options{
				Registerer: prometheus.NewRegistry(),
				HTTPClient: http.DefaultClient,
				Config:     &telemetryv1alpha1.Config{OTLP: telemetryv1alpha1.OTLP{Endpoint: "://bad"}},
			},
			wantErr: `invalid otlp.endpoint "://bad"`,
		},
		{
			name: "an endpoint without an HTTP client",
			options: telemetry.Options{
				Registerer: prometheus.NewRegistry(),
				Config:     &telemetryv1alpha1.Config{OTLP: telemetryv1alpha1.OTLP{Endpoint: "http://collector:4318"}},
			},
			wantErr: "an HTTP client is required",
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			before := otel.GetMeterProvider()
			shutdown, err := telemetry.Setup(t.Context(), tc.options)
			require.ErrorContains(t, err, tc.wantErr)
			require.Nil(t, shutdown)
			require.Equal(t, before, otel.GetMeterProvider(), "a failed Setup changes nothing")
		})
	}
}

// recordSpans records every span of the process in memory until the test ends.
func recordSpans(t *testing.T) *tracetest.InMemoryExporter {
	t.Helper()
	exporter := tracetest.NewInMemoryExporter()
	provider := sdktrace.NewTracerProvider(sdktrace.WithSyncer(exporter))
	otel.SetTracerProvider(provider)
	t.Cleanup(func() {
		_ = provider.Shutdown(context.Background())
		otel.SetTracerProvider(noop.NewTracerProvider())
	})
	return exporter
}

func TestOneTraceAcrossTransportRouteAndHandler(t *testing.T) {
	r := require.New(t)
	// Setup installs the propagator that carries the trace from client to server.
	registry, _ := setup(t, nil, nil)
	exporter := recordSpans(t)

	var logged bytes.Buffer
	logger := slog.New(telemetry.NewLogHandler(slog.NewJSONHandler(&logged, nil)))

	mux := http.NewServeMux()
	const pattern = "POST /v1/scans/{id}"
	mux.Handle(pattern, telemetry.Route(pattern, http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		ctx, span := telemetry.Tracer().Start(req.Context(), "trivy.scan")
		logger.InfoContext(ctx, "scanning", "id", req.PathValue("id"))
		span.End()
		w.WriteHeader(http.StatusNoContent)
	})))
	server := httptest.NewServer(mux)
	t.Cleanup(server.Close)
	client := &http.Client{Transport: telemetry.Transport(&http.Transport{})}

	ctx, task := telemetry.Tracer().Start(t.Context(), "odg.scan_task")
	request, err := http.NewRequestWithContext(ctx, http.MethodPost, server.URL+"/v1/scans/42", http.NoBody)
	r.NoError(err)
	request.Host = "chosen-by-the-client.example"
	response, err := client.Do(request)
	r.NoError(err)
	r.NoError(response.Body.Close())
	r.Equal(http.StatusNoContent, response.StatusCode)
	task.End()

	spans := exporter.GetSpans()
	r.Len(spans, 4)
	byName := make(map[string]tracetest.SpanStub, len(spans))
	for _, span := range spans {
		byName[span.Name] = span
		r.Equal(task.SpanContext().TraceID(), span.SpanContext.TraceID(), "span %q belongs to the trace of the task", span.Name)
	}
	// The server span is named after the pattern, not after the URL.
	r.Contains(byName, "odg.scan_task")
	r.Contains(byName, "HTTP POST")
	r.Contains(byName, "POST /v1/scans/{id}")
	r.Contains(byName, "trivy.scan")

	r.False(byName["odg.scan_task"].Parent.IsValid())
	r.Equal(trace.SpanKindClient, byName["HTTP POST"].SpanKind)
	r.Equal(byName["odg.scan_task"].SpanContext.SpanID(), byName["HTTP POST"].Parent.SpanID())
	r.Equal(trace.SpanKindServer, byName["POST /v1/scans/{id}"].SpanKind)
	r.Equal(byName["HTTP POST"].SpanContext.SpanID(), byName["POST /v1/scans/{id}"].Parent.SpanID())
	r.True(byName["POST /v1/scans/{id}"].Parent.IsRemote())
	r.Equal(byName["POST /v1/scans/{id}"].SpanContext.SpanID(), byName["trivy.scan"].Parent.SpanID())

	// The log line of the handler names the trace and the innermost span.
	var line map[string]any
	r.NoError(json.Unmarshal(logged.Bytes(), &line))
	r.Equal(task.SpanContext().TraceID().String(), line[telemetry.LogKeyTraceID])
	r.Equal(byName["trivy.scan"].SpanContext.SpanID().String(), line[telemetry.LogKeySpanID])
	r.Equal("42", line["id"])

	// The HTTP metrics of both sides are exposed, without the host the client chose.
	got := families(t, registry)
	for _, name := range []string{"http_server_request_duration_seconds", "http_client_request_duration_seconds"} {
		family := got[name]
		r.NotNil(family, "%s is exposed", name)
		for _, series := range family.GetMetric() {
			names := make([]string, 0, len(series.GetLabel()))
			for _, label := range series.GetLabel() {
				names = append(names, label.GetName())
				r.NotContains(label.GetValue(), "chosen-by-the-client", "%s{%s}", name, label.GetName())
			}
			r.NotContains(names, "server_address", name)
			r.NotContains(names, "server_port", name)
			r.False(slices.ContainsFunc(names, func(n string) bool { return strings.HasPrefix(n, "otel_scope") }), name)
		}
	}
	route := labels(got["http_server_request_duration_seconds"].GetMetric()[0])
	r.Equal("/v1/scans/{id}", route["http_route"])
}

func TestLogHandler(t *testing.T) {
	r := require.New(t)
	exporter := recordSpans(t)

	var logged bytes.Buffer
	logger := slog.New(telemetry.NewLogHandler(slog.NewJSONHandler(&logged, nil))).With("component", "dispatcher")

	ctx, span := telemetry.Tracer().Start(t.Context(), "work")
	logger.InfoContext(ctx, "with span")
	logger.WithGroup("task").InfoContext(ctx, "grouped", "id", 1)
	span.End()
	logger.InfoContext(t.Context(), "without span")
	logger.Info("without context")
	r.Len(exporter.GetSpans(), 1)

	lines := strings.Split(strings.TrimSpace(logged.String()), "\n")
	r.Len(lines, 4)
	records := make([]map[string]any, len(lines))
	for i, line := range lines {
		r.NoError(json.Unmarshal([]byte(line), &records[i]))
		r.Equal("dispatcher", records[i]["component"])
	}

	r.Equal(span.SpanContext().TraceID().String(), records[0][telemetry.LogKeyTraceID])
	r.Equal(span.SpanContext().SpanID().String(), records[0][telemetry.LogKeySpanID])
	// Inside an open group the ids belong to that group, as every attribute added then.
	group, ok := records[1]["task"].(map[string]any)
	r.True(ok)
	r.Equal(span.SpanContext().TraceID().String(), group[telemetry.LogKeyTraceID])
	for _, record := range records[2:] {
		r.NotContains(record, telemetry.LogKeyTraceID)
		r.NotContains(record, telemetry.LogKeySpanID)
	}

	// The handler is as verbose as the one it wraps.
	quiet := telemetry.NewLogHandler(slog.NewJSONHandler(&bytes.Buffer{}, &slog.HandlerOptions{Level: slog.LevelWarn}))
	r.False(quiet.Enabled(ctx, slog.LevelInfo))
	r.True(quiet.Enabled(ctx, slog.LevelError))
}

func TestTraceparentRoundTrip(t *testing.T) {
	r := require.New(t)
	exporter := recordSpans(t)

	r.Empty(telemetry.Traceparent(t.Context()), "no span, no traceparent")

	ctx, cause := telemetry.Tracer().Start(t.Context(), "PUT /api/v2/scan-policies/{id}")
	stored := telemetry.Traceparent(ctx)
	cause.End()
	r.Regexp(`^00-[0-9a-f]{32}-[0-9a-f]{16}-01$`, stored)

	// Later, in another process: a child of what was stored.
	_, child := telemetry.Tracer().Start(telemetry.ContextWithTraceparent(t.Context(), stored), "odg.policy_expansion")
	child.End()
	// Or, for fan-out work, a trace of its own that links to it.
	_, linked := telemetry.Tracer().Start(t.Context(), "odg.scan_task", trace.WithNewRoot(),
		trace.WithLinks(trace.LinkFromContext(telemetry.ContextWithTraceparent(t.Context(), stored))))
	linked.End()
	// A value that is no traceparent starts a trace.
	for _, garbage := range []string{"", "not a traceparent"} {
		_, root := telemetry.Tracer().Start(telemetry.ContextWithTraceparent(t.Context(), garbage), "root")
		root.End()
	}

	spans := exporter.GetSpans()
	r.Len(spans, 5)
	r.Equal(cause.SpanContext().TraceID(), spans[1].SpanContext.TraceID())
	r.Equal(cause.SpanContext().SpanID(), spans[1].Parent.SpanID())
	r.True(spans[1].Parent.IsRemote())

	r.NotEqual(cause.SpanContext().TraceID(), spans[2].SpanContext.TraceID())
	r.False(spans[2].Parent.IsValid())
	r.Len(spans[2].Links, 1)
	r.Equal(cause.SpanContext().SpanID(), spans[2].Links[0].SpanContext.SpanID())

	for _, root := range spans[3:] {
		r.False(root.Parent.IsValid())
		r.NotEqual(cause.SpanContext().TraceID(), root.SpanContext.TraceID())
	}
}
