package odg_test

import (
	"context"
	"net/http"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.opentelemetry.io/otel"
	sdktrace "go.opentelemetry.io/otel/sdk/trace"
	"go.opentelemetry.io/otel/sdk/trace/tracetest"
	"go.opentelemetry.io/otel/trace"

	odgv2 "ocm.software/open-component-model/bindings/go/kubernetes/controller/api/odg/v2"
	"ocm.software/open-component-model/bindings/go/kubernetes/controller/internal/odg/server"
	"ocm.software/open-component-model/bindings/go/kubernetes/controller/internal/odg/store/storetest"
)

// rtRecordSpans makes every span of the process end up in memory until the test ends,
// and returns what reads them.
func rtRecordSpans(t *testing.T) func() tracetest.SpanStubs {
	t.Helper()
	exporter := tracetest.NewInMemoryExporter()
	provider := sdktrace.NewTracerProvider(sdktrace.WithSyncer(exporter))
	previous := otel.GetTracerProvider()
	otel.SetTracerProvider(provider)
	t.Cleanup(func() {
		otel.SetTracerProvider(previous)
		// The context of the test is done by now.
		assert.NoError(t, provider.Shutdown(context.WithoutCancel(t.Context())))
	})
	return exporter.GetSpans
}

// rtNamed returns the spans with a name.
func rtNamed(spans tracetest.SpanStubs, name string) tracetest.SpanStubs {
	var found tracetest.SpanStubs
	for _, span := range spans {
		if span.Name == name {
			found = append(found, span)
		}
	}
	return found
}

// rtAttribute returns an rtAttribute of a span as text.
func rtAttribute(span tracetest.SpanStub, key string) string {
	for _, pair := range span.Attributes {
		if string(pair.Key) == key {
			return pair.Value.String()
		}
	}
	return ""
}

// Test_Integration_Telemetry pins the traces and the metrics of scanning: one trace
// reaches from the request that changed a policy through its expansion and the task to
// the scanner; a task of a re-match wave is a trace of its own that links to the wave;
// and the metrics of the queue are scraped under the names the alerts use.
func Test_Integration_Telemetry(t *testing.T) {
	spans := rtRecordSpans(t)
	db := storetest.New(t)
	registry := rtStartRegistry(t)
	rtNewPublisher(t, registry).component(rtAppComponent, "1.0.0").blob("img", "the image of 1.0.0", true).publish()

	trivy := rtNewStub(t, "trivy")
	trivy.change(func(s *rtStub) {
		s.findings = rtEverywhere(rtCVE)
		s.capabilities.DBUpdatedAt = time.Date(2026, 11, 1, 6, 0, 0, 0, time.UTC)
	})
	running := rtStartScanning(t, db, rtQuickScheduler, rtQuickDispatcher, []string{"api", "scheduler", "dispatcher"},
		rtScanEntry(nil, rtScannerEntry("trivy", trivy.URL, nil)), rtPlainHTTPEntry(registry.address))
	succeeded := func(t *testing.T, want int) {
		t.Helper()
		eventually(t, func(c *assert.CollectT) {
			done, err := rtCountRows(db, `SELECT count(*) FROM scans WHERE status = 'succeeded'`)
			require.NoError(c, err)
			assert.Equal(c, want, done)
		}, "the scan did not succeed")
		rtQueueIsEmpty(t, db)
	}

	// The policy is put through the API: the span of that request is what the policy
	// is stored with.
	api, err := odgv2.NewClientWithResponses(running.URL, odgv2.WithHTTPClient(&http.Client{Timeout: wait}))
	require.NoError(t, err)
	put, err := api.PutScanPolicyWithResponse(t.Context(), "app", odgv2.PutScanPolicyRequest{
		Spec: rtPolicySpec(registry.specification(), rtAppComponent, nil),
	})
	require.NoError(t, err)
	require.Equal(t, http.StatusOK, put.StatusCode(), "%s", put.Body)
	succeeded(t, 1)

	t.Run("one trace reaches from the request that put the policy to the scanner", func(t *testing.T) {
		var request, expansion, task, served tracetest.SpanStubs
		eventually(t, func(c *assert.CollectT) {
			recorded := spans()
			request = rtNamed(recorded, "PUT /api/v2/scan-policies/{id}")
			expansion, task, served = rtNamed(recorded, "odg.policy_expansion"), rtNamed(recorded, "odg.scan_task"), rtNamed(recorded, "POST /v1/scans")
			assert.Len(c, request, 1)
			assert.Len(c, expansion, 1)
			assert.Len(c, task, 1)
			assert.Len(c, served, 1)
		}, "the spans of the scan did not end")
		assert.Equal(t, trace.SpanKindServer, request[0].SpanKind, "the span of the request the API served")
		traceID := request[0].SpanContext.TraceID()

		assert.Equal(t, traceID, expansion[0].SpanContext.TraceID())
		assert.Equal(t, request[0].SpanContext.SpanID(), expansion[0].Parent.SpanID(), "the expansion continues the request")
		assert.Equal(t, "app", rtAttribute(expansion[0], "odg.policy.id"))

		assert.Equal(t, traceID, task[0].SpanContext.TraceID())
		assert.Equal(t, expansion[0].SpanContext.SpanID(), task[0].Parent.SpanID(), "the task continues the expansion that enqueued it")
		assert.Equal(t, "content", rtAttribute(task[0], "odg.task.kind"))
		assert.Equal(t, "trivy", rtAttribute(task[0], "odg.scanner"))
		assert.Empty(t, task[0].Links)

		assert.Equal(t, traceID, served[0].SpanContext.TraceID(), "the scanner continues the trace of the request it serves")
		assert.Equal(t, trace.SpanKindServer, served[0].SpanKind)
		client := false
		for _, span := range spans() {
			if span.SpanKind == trace.SpanKindClient && span.SpanContext.SpanID() == served[0].Parent.SpanID() {
				client = span.SpanContext.TraceID() == traceID
			}
		}
		assert.True(t, client, "the request of the dispatcher to the scanner is a span of the trace")
		assert.NotEmpty(t, rtNamed(spans(), "scan.prepare"), "preparing the target is a span of the scan library")
	})

	t.Run("a task of a re-match wave is a trace of its own that links to the wave", func(t *testing.T) {
		trivy.refresh(time.Date(2026, 11, 2, 6, 0, 0, 0, time.UTC))
		succeeded(t, 2)

		var wave, matched tracetest.SpanStubs
		eventually(t, func(c *assert.CollectT) {
			recorded := spans()
			// The first wave was started when the service started, for nothing yet.
			wave = rtNamed(recorded, "odg.rematch_wave")
			matched = nil
			for _, span := range rtNamed(recorded, "odg.scan_task") {
				if rtAttribute(span, "odg.task.kind") == "match" {
					matched = append(matched, span)
				}
			}
			assert.Len(c, wave, 2)
			assert.Len(c, matched, 1)
		}, "the spans of the wave did not end")
		started := wave[len(wave)-1]

		assert.False(t, matched[0].Parent.IsValid(), "the task starts a trace")
		assert.NotEqual(t, started.SpanContext.TraceID(), matched[0].SpanContext.TraceID())
		requested := rtNamed(spans(), "PUT /api/v2/scan-policies/{id}")
		require.Len(t, requested, 1)
		assert.NotEqual(t, requested[0].SpanContext.TraceID(), matched[0].SpanContext.TraceID())
		require.Len(t, matched[0].Links, 1)
		assert.Equal(t, started.SpanContext.TraceID(), matched[0].Links[0].SpanContext.TraceID())
		assert.Equal(t, started.SpanContext.SpanID(), matched[0].Links[0].SpanContext.SpanID())
		assert.Equal(t, "rematch", rtAttribute(matched[0], "odg.task.cause"))
	})

	t.Run("the metrics of the queue are scraped under the names the alerts use", func(t *testing.T) {
		// A task nobody takes: the gauge of the queue has something to show.
		artifact := storetest.Value[int64](t, db, `SELECT id FROM artifacts LIMIT 1`)
		db.Exec(t, `INSERT INTO scan_tasks (kind, scanner, artifact_id, priority, not_before, cause)
			VALUES ('match', 'trivy', $1, 1, now() + interval '1 hour', 'trigger')`, artifact)

		eventually(t, func(c *assert.CollectT) {
			status, body, _ := running.get(server.PathMetrics)
			require.Equal(c, 200, status)
			pending, ok := rtScraped(body, "ocm_system_ocm_k8s_toolkit_scan_tasks", "kind", "match", "scanner", "trivy", "state", "pending")
			assert.True(c, ok, "the gauge of the queue")
			assert.InDelta(c, 1, pending, 0)
			content, ok := rtScraped(body, "ocm_system_ocm_k8s_toolkit_scans_total", "scanner", "trivy", "kind", "content", "status", "succeeded")
			assert.True(c, ok, "the counter of scans")
			assert.InDelta(c, 1, content, 0)
			matches, _ := rtScraped(body, "ocm_system_ocm_k8s_toolkit_scans_total", "scanner", "trivy", "kind", "match", "status", "succeeded")
			assert.InDelta(c, 1, matches, 0)
			durations, ok := rtScraped(body, "ocm_system_ocm_k8s_toolkit_scan_duration_seconds_count", "scanner", "trivy", "kind", "content", "status", "succeeded")
			assert.True(c, ok, "the histogram of scan durations")
			assert.InDelta(c, 1, durations, 0)
			expansions, _ := rtScraped(body, "ocm_system_ocm_k8s_toolkit_policy_expansions_total", "outcome", "ok")
			assert.InDelta(c, 1, expansions, 0)
			for _, gauge := range []string{
				"ocm_system_ocm_k8s_toolkit_policy_expansion_lag_seconds",
				"ocm_system_ocm_k8s_toolkit_summary_dirty_age_seconds",
				"ocm_system_ocm_k8s_toolkit_partition_default_rows",
				"ocm_system_ocm_k8s_toolkit_operations_running_age_seconds",
			} {
				_, ok := rtScraped(body, gauge)
				assert.True(c, ok, gauge)
			}
		}, "the metrics are not scraped")
	})
}
