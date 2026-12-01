package scanners_test

import (
	"context"
	"net/http"
	"net/http/httptest"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"ocm.software/open-component-model/bindings/go/kubernetes/controller/internal/odg/scanners"
	"ocm.software/open-component-model/bindings/go/scan/service"
)

// client returns the client of the scanner service the way a registry builds it.
func client(t *testing.T, s *scannerService, httpEntries ...string) *service.Client {
	t.Helper()
	hc, err := scanners.NewHTTPClient(configuration(t, httpEntries...))
	require.NoError(t, err)
	c, err := service.NewClient(s.URL, hc, service.WithUserAgent(scanners.UserAgent))
	require.NoError(t, err)
	return c
}

func TestHTTPClientTrustsWhatHTTPConfigTrusts(t *testing.T) {
	s := serveScanner(t, newStub("stub"))

	t.Run("with the certificate of the scanner host configured the scanner is reached over TLS", func(t *testing.T) {
		ctx, cancel := context.WithTimeout(t.Context(), wait)
		defer cancel()
		capabilities, err := client(t, s, s.trusting(t)).Capabilities(ctx)
		require.NoError(t, err)
		require.Equal(t, "stub", capabilities.Name)
	})

	t.Run("without it the certificate is not trusted", func(t *testing.T) {
		ctx, cancel := context.WithTimeout(t.Context(), wait)
		defer cancel()
		_, err := client(t, s).Capabilities(ctx)
		require.ErrorContains(t, err, "certificate")
		require.ErrorIs(t, err, service.ErrNoAnswer, "nothing was answered: the request may be repeated")
	})
}

// TestHTTPClientOneConnectionPerScan pins what lets a Kubernetes Service spread scans
// over scanner replicas: every request has a connection of its own, over HTTP/1.1.
func TestHTTPClientOneConnectionPerScan(t *testing.T) {
	s := serveScanner(t, newStub("stub"))
	c := client(t, s, s.trusting(t))
	ctx, cancel := context.WithTimeout(t.Context(), wait)
	defer cancel()

	for range 2 {
		report, accepted, err := c.Scan(ctx, request())
		require.NoError(t, err)
		require.Nil(t, accepted)
		require.Len(t, report.Results, 1)
	}

	scans := s.arrived(http.MethodPost, "/v1/scans")
	require.Len(t, scans, 2)
	assert.NotEqual(t, scans[0].remoteAddr, scans[1].remoteAddr, "two scans in a row arrive on two connections")
	for _, scan := range scans {
		assert.Equal(t, 1, scan.protoMajor, "the service offers HTTP/2, the client speaks HTTP/1.1")
		assert.Equal(t, "ocm-odg", scan.userAgent)
	}
}

// TestHTTPClientOverlappingScans is the load that fails sporadically under HTTP/2 with
// "cannot rewind body after connection loss": uploads are streamed and overlap.
func TestHTTPClientOverlappingScans(t *testing.T) {
	workers, scansPerWorker := 8, 100
	if testing.Short() {
		scansPerWorker = 10
	}
	s := serveScanner(t, newStub("stub"))
	c := client(t, s, s.trusting(t))
	ctx, cancel := context.WithTimeout(t.Context(), 2*time.Minute)
	defer cancel()

	var failed atomic.Int64
	var group sync.WaitGroup
	for range workers {
		group.Go(func() {
			for range scansPerWorker {
				if _, _, err := c.Scan(ctx, request()); err != nil {
					failed.Add(1)
					t.Errorf("scan failed: %v", err)
				}
			}
		})
	}
	group.Wait()

	scans := s.arrived(http.MethodPost, "/v1/scans")
	require.Zero(t, failed.Load())
	require.Len(t, scans, workers*scansPerWorker)
	connections := make(map[string]struct{}, len(scans))
	for _, scan := range scans {
		connections[scan.remoteAddr] = struct{}{}
		require.Equal(t, 1, scan.protoMajor)
	}
	require.Len(t, connections, workers*scansPerWorker, "every scan had a connection of its own")
}

// TestHTTPClientIsNotBoundByTransportTimeouts pins that the request timeouts of
// http.config, which are sized for registries, do not cut off a scan: a scan cut off by
// the transport looks like a scanner that did not answer and would be repeated without
// end.
func TestHTTPClientIsNotBoundByTransportTimeouts(t *testing.T) {
	for name, settings := range map[string]func(s *scannerService) string{
		"an overall timeout":              func(s *scannerService) string { return s.trusting(t, "    timeout: 50ms\n") },
		"a response header timeout":       func(s *scannerService) string { return s.trusting(t, "    responseHeaderTimeout: 50ms\n") },
		"an overall timeout for the host": func(s *scannerService) string { return s.trusting(t) + "        timeout: 50ms\n" },
		"an overall timeout and no hosts": func(*scannerService) string {
			return "  - type: http.config.ocm.software/v1alpha1\n    timeout: 50ms\n    insecureSkipVerify: true\n"
		},
	} {
		t.Run(name, func(t *testing.T) {
			scanner := newStub("stub")
			scanner.delay = 300 * time.Millisecond
			s := serveScanner(t, scanner)
			c := client(t, s, settings(s))
			ctx, cancel := context.WithTimeout(t.Context(), wait)
			defer cancel()

			_, _, err := c.Scan(ctx, request())
			require.NoError(t, err)
		})
	}

	scanner := newStub("stub")
	scanner.delay = 300 * time.Millisecond
	s := serveScanner(t, scanner)
	c := client(t, s, s.trusting(t))

	t.Run("the context of the request is the bound", func(t *testing.T) {
		short, cancel := context.WithTimeout(t.Context(), 50*time.Millisecond)
		defer cancel()
		_, _, err := c.Scan(short, request())
		require.ErrorIs(t, err, context.DeadlineExceeded)
	})
}

func TestHTTPClientDoesNotRetry(t *testing.T) {
	var hits atomic.Int64
	busy := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		hits.Add(1)
		http.Error(w, `{"error":{"code":"not_ready","message":"warming up"}}`, http.StatusServiceUnavailable)
	}))
	t.Cleanup(busy.Close)

	hc, err := scanners.NewHTTPClient(configuration(t))
	require.NoError(t, err)
	c, err := service.NewClient(busy.URL, hc)
	require.NoError(t, err)
	ctx, cancel := context.WithTimeout(t.Context(), wait)
	defer cancel()

	_, err = c.Capabilities(ctx)
	var answered *service.Error
	require.ErrorAs(t, err, &answered)
	require.Equal(t, http.StatusServiceUnavailable, answered.Status)
	require.EqualValues(t, 1, hits.Load(), "whether a request is repeated is the decision of the caller")
}

func TestHTTPClientRejectsInvalidHTTPConfig(t *testing.T) {
	_, err := scanners.NewHTTPClient(configuration(t, "  - type: http.config.ocm.software/v1alpha1\n    timeout: -1s\n"))
	require.Error(t, err)
}
