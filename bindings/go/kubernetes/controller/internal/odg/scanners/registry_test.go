package scanners_test

import (
	"context"
	"fmt"
	"net/http"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"ocm.software/open-component-model/bindings/go/kubernetes/controller/internal/odg/scanners"
	"ocm.software/open-component-model/bindings/go/scan"
)

// entry is a scanner entry of scan.config for a scanner service.
func entry(name, endpoint string, settings ...string) string {
	e := fmt.Sprintf("      - name: %s\n        endpoint: %s\n", name, endpoint)
	for _, setting := range settings {
		e += "        " + setting + "\n"
	}
	return e
}

// running runs the registry for the test and waits until every scanner was asked once.
func running(t *testing.T, registry *scanners.Registry) {
	t.Helper()
	ctx, stop := context.WithCancel(t.Context())
	ended := make(chan error, 1)
	go func() { ended <- registry.Run(ctx) }()
	t.Cleanup(func() {
		stop()
		select {
		case err := <-ended:
			assert.NoError(t, err)
		case <-time.After(wait):
			t.Error("the registry did not stop")
		}
	})
	select {
	case <-registry.Polled():
	case <-time.After(wait):
		require.FailNow(t, "the scanners were not asked")
	}
}

func TestRegistryDescribesTheConfiguredScanners(t *testing.T) {
	cfg := scanConfig(t,
		entry("trivy", "http://trivy-scanner:8080"),
		entry("license", "https://license-scanner:8443", "concurrency: 8", "timeout: 30m", "sbomFrom: trivy", "resyncInterval: 24h"),
	)
	registry, err := scanners.New(cfg, http.DefaultClient)
	require.NoError(t, err)

	require.Equal(t, []string{"trivy", "license"}, registry.Names(), "in the order of the configuration")

	trivy, ok := registry.Get("trivy")
	require.True(t, ok)
	require.NotNil(t, trivy.Client)
	trivy.Client = nil
	require.Equal(t, scanners.Scanner{
		Name: "trivy", Endpoint: "http://trivy-scanner:8080", Concurrency: 4, Timeout: 15 * time.Minute,
	}, trivy, "what is not configured has the default of scan.config")

	license, ok := registry.Get("license")
	require.True(t, ok)
	license.Client = nil
	require.Equal(t, scanners.Scanner{
		Name: "license", Endpoint: "https://license-scanner:8443", Concurrency: 8, Timeout: 30 * time.Minute,
		SBOMFrom: "trivy", ResyncInterval: 24 * time.Hour,
	}, license)

	client, ok := registry.Client("license")
	require.True(t, ok)
	require.NotNil(t, client)
	require.Equal(t, "trivy", registry.SBOMFrom("license"))
	require.Empty(t, registry.SBOMFrom("trivy"))
	require.True(t, registry.SBOMOnly("license"), "a scanner with an sbomFrom never gets content")
	require.False(t, registry.SBOMOnly("trivy"))

	t.Run("nothing is known about a scanner before it was asked", func(t *testing.T) {
		status, ok := registry.Status("trivy")
		require.True(t, ok)
		require.Equal(t, scanners.Status{}, status)
		require.False(t, status.Known())
		require.Empty(t, registry.Accepting("ociImage"))
		listed := registry.List()
		require.Len(t, listed, 2)
		require.Equal(t, "trivy", listed[0].Name)
		require.Equal(t, scanners.Status{}, listed[0].Status)
	})

	t.Run("a scanner that is not configured", func(t *testing.T) {
		_, ok := registry.Get("grype")
		require.False(t, ok)
		_, ok = registry.Client("grype")
		require.False(t, ok)
		_, ok = registry.Status("grype")
		require.False(t, ok)
		_, ok = registry.Poll(t.Context(), "grype")
		require.False(t, ok)
		require.Empty(t, registry.SBOMFrom("grype"))
		require.False(t, registry.SBOMOnly("grype"))
	})
}

func TestRegistryWithoutScanners(t *testing.T) {
	for name, cfg := range map[string]func(*testing.T) *scanners.Registry{
		"no scanner is configured": func(t *testing.T) *scanners.Registry {
			t.Helper()
			registry, err := scanners.New(scanConfig(t), http.DefaultClient)
			require.NoError(t, err)
			return registry
		},
		"there is no scan configuration": func(t *testing.T) *scanners.Registry {
			t.Helper()
			registry, err := scanners.New(nil, http.DefaultClient)
			require.NoError(t, err)
			return registry
		},
	} {
		t.Run(name, func(t *testing.T) {
			registry := cfg(t)
			require.Empty(t, registry.Names())
			require.Empty(t, registry.List())
			select {
			case <-registry.Polled():
			default:
				require.FailNow(t, "with nobody to ask, everybody was asked")
			}
			running(t, registry)
		})
	}

	_, err := scanners.New(scanConfig(t), nil)
	require.ErrorContains(t, err, "an HTTP client is required")
}

func TestRegistryPollsCapabilities(t *testing.T) {
	trivy, license := newStub("trivy"), newStub("license")
	updated := time.Date(2026, 11, 30, 6, 0, 0, 0, time.UTC)
	trivy.set(func(c *scan.Capabilities) {
		c.DBUpdatedAt = updated
		c.ResourceTypes = []string{"ociImage", "blob"}
	}, nil)
	license.set(func(c *scan.Capabilities) {
		c.FindingTypes = []scan.FindingType{scan.FindingTypeLicense}
		c.TargetKinds = []scan.TargetKind{scan.TargetKindSBOM}
	}, nil)
	trivyService, licenseService := serveScanner(t, trivy), serveScanner(t, license)

	hc, err := scanners.NewHTTPClient(configuration(t, trivyService.trusting(t), licenseService.trusting(t)))
	require.NoError(t, err)
	registry, err := scanners.New(scanConfig(t,
		entry("trivy", trivyService.URL),
		entry("license", licenseService.URL),
		entry("gone", "http://127.0.0.1:1"),
	), hc, scanners.WithPollInterval(20*time.Millisecond), scanners.WithPollTimeout(5*time.Second))
	require.NoError(t, err)
	started := time.Now()
	running(t, registry)

	status := func(name string) scanners.Status {
		s, ok := registry.Status(name)
		require.True(t, ok)
		return s
	}

	t.Run("a scanner that answers is healthy and known by what it said", func(t *testing.T) {
		s := status("trivy")
		require.True(t, s.Healthy)
		require.Empty(t, s.LastError)
		require.True(t, s.Known())
		require.Equal(t, "trivy", s.Capabilities.Name)
		require.True(t, updated.Equal(s.Capabilities.DBUpdatedAt))
		require.False(t, s.CheckedAt.Before(started))
		require.Equal(t, s.CheckedAt, s.SucceededAt)
	})

	t.Run("a scanner that cannot be reached is not healthy, and nothing is known about it", func(t *testing.T) {
		s := status("gone")
		require.False(t, s.Healthy)
		require.NotEmpty(t, s.LastError)
		require.False(t, s.Known())
		require.False(t, s.CheckedAt.IsZero())
		require.True(t, s.SucceededAt.IsZero())
	})

	t.Run("scanners are selected by what they said they scan", func(t *testing.T) {
		require.Equal(t, []string{"trivy", "license"}, registry.Accepting("ociImage"), "a scanner that names no resource type scans any")
		require.Equal(t, []string{"license"}, registry.Accepting("helmChart"))
		require.True(t, registry.SBOMOnly("license"), "it said that SBOMs are all it accepts")
		require.False(t, registry.SBOMOnly("trivy"))
		require.False(t, registry.SBOMOnly("gone"))
	})

	t.Run("it is asked again and again: a refreshed database is noticed", func(t *testing.T) {
		refreshed := updated.Add(6 * time.Hour)
		trivy.set(func(c *scan.Capabilities) { c.DBUpdatedAt = refreshed }, nil)
		require.EventuallyWithT(t, func(c *assert.CollectT) {
			assert.True(c, refreshed.Equal(status("trivy").Capabilities.DBUpdatedAt))
		}, wait, 10*time.Millisecond)
	})

	t.Run("a scanner that stops answering keeps the capabilities it reported, and recovers", func(t *testing.T) {
		trivy.set(nil, errTest)
		require.EventuallyWithT(t, func(c *assert.CollectT) {
			assert.False(c, status("trivy").Healthy)
		}, wait, 10*time.Millisecond)
		broken := status("trivy")
		require.Contains(t, broken.LastError, "503")
		require.Equal(t, "trivy", broken.Capabilities.Name)
		require.True(t, broken.Known())
		require.True(t, broken.CheckedAt.After(broken.SucceededAt))
		require.Contains(t, registry.Accepting("blob"), "trivy", "what a scanner can do does not change because it is unreachable for a moment")

		trivy.set(nil, nil)
		require.EventuallyWithT(t, func(c *assert.CollectT) {
			recovered := status("trivy")
			assert.True(c, recovered.Healthy)
			assert.Empty(c, recovered.LastError)
		}, wait, 10*time.Millisecond)
	})

	t.Run("a scanner can be asked at once", func(t *testing.T) {
		license.set(func(c *scan.Capabilities) { c.Version = "2.0.0" }, nil)
		s, ok := registry.Poll(t.Context(), "license")
		require.True(t, ok)
		require.Equal(t, "2.0.0", s.Capabilities.Version)
	})

	t.Run("every scanner is listed with its status", func(t *testing.T) {
		listed := registry.List()
		require.Len(t, listed, 3)
		require.Equal(t, []string{"trivy", "license", "gone"}, []string{listed[0].Name, listed[1].Name, listed[2].Name})
		require.True(t, listed[1].Status.Healthy)
		require.False(t, listed[2].Status.Healthy)
	})
}

// TestRegistryDoesNotWaitForAScannerThatHangs pins the bound of the first round: a
// process starts no later than the poll timeout, whatever its scanners do.
func TestRegistryDoesNotWaitForAScannerThatHangs(t *testing.T) {
	release := make(chan struct{})
	hanging := serveHanging(t, release)

	hc, err := scanners.NewHTTPClient(configuration(t))
	require.NoError(t, err)
	registry, err := scanners.New(scanConfig(t, entry("slow", hanging)), hc,
		scanners.WithPollInterval(time.Hour), scanners.WithPollTimeout(100*time.Millisecond))
	require.NoError(t, err)
	running(t, registry)

	status, ok := registry.Status("slow")
	require.True(t, ok)
	require.False(t, status.Healthy)
	require.Contains(t, status.LastError, "context deadline exceeded")
}

func TestRegistryStopsWithItsContext(t *testing.T) {
	scanner := newStub("stub")
	s := serveScanner(t, scanner)
	hc, err := scanners.NewHTTPClient(configuration(t, s.trusting(t)))
	require.NoError(t, err)
	registry, err := scanners.New(scanConfig(t, entry("stub", s.URL)), hc, scanners.WithPollInterval(10*time.Millisecond))
	require.NoError(t, err)

	ctx, stop := context.WithCancel(t.Context())
	ended := make(chan error, 1)
	go func() { ended <- registry.Run(ctx) }()
	select {
	case <-registry.Polled():
	case <-time.After(wait):
		require.FailNow(t, "the scanner was not asked")
	}
	before, _ := registry.Status("stub")
	require.True(t, before.Healthy)

	stop()
	select {
	case err := <-ended:
		require.NoError(t, err)
	case <-time.After(wait):
		require.FailNow(t, "the registry did not stop")
	}
	after, _ := registry.Status("stub")
	require.True(t, after.Healthy, "a request the shutdown cut off says nothing about the scanner")
}
