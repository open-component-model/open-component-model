package logging_test

import (
	"bytes"
	"errors"
	"fmt"
	"net/url"
	"testing"

	"github.com/go-logr/logr"
	"github.com/stretchr/testify/assert"
	"sigs.k8s.io/controller-runtime/pkg/log/zap"

	"ocm.software/open-component-model/bindings/go/kubernetes/controller/internal/logging"
)

const (
	rawURL  = "https://user:s3cr3t@example.com/charts?token=s3cr3t"
	safeURL = "https://example.com/charts"
)

func TestRedacted(t *testing.T) {
	failure := fmt.Errorf("fetch failed: %w", &url.Error{Op: "Get", URL: rawURL, Err: errors.New("refused")})

	for _, development := range []bool{true, false} {
		t.Run(fmt.Sprintf("development=%t", development), func(t *testing.T) {
			var logs bytes.Buffer
			logger := logging.Redacted(zap.New(zap.WriteTo(&logs), zap.UseDevMode(development))).
				WithName("test").
				WithValues("bound", rawURL)

			logger.Info("fetching "+rawURL, "url", rawURL, "cause", failure, "count", 3)
			logger.Error(failure, "reconcile failed", "url", rawURL)
			logger.V(1).Info("verbose "+rawURL, "url", rawURL)

			assert.NotContains(t, logs.String(), "s3cr3t")
			assert.Contains(t, logs.String(), safeURL)
			assert.Contains(t, logs.String(), "reconcile failed")
			// The reported caller is this test, not the redacting sink.
			assert.Contains(t, logs.String(), "logging/redact_test.go")
			assert.NotContains(t, logs.String(), "logging/redact.go")
		})
	}
}

func TestRedactedKeepsTheCallersValues(t *testing.T) {
	values := []any{"url", rawURL, "count", 3}
	var logs bytes.Buffer

	logging.Redacted(zap.New(zap.WriteTo(&logs))).Info("msg", values...)

	assert.Equal(t, []any{"url", rawURL, "count", 3}, values)
	assert.NotContains(t, logs.String(), "s3cr3t")
}

func TestRedactedWithoutSink(t *testing.T) {
	assert.NotPanics(t, func() {
		logging.Redacted(logr.Logger{}).Info("msg", "url", rawURL)
	})
}
