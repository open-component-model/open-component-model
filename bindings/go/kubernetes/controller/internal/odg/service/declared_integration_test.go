package service_test

import (
	"encoding/json/jsontext"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"ocm.software/open-component-model/bindings/go/kubernetes/controller/internal/odg/auth"
	"ocm.software/open-component-model/bindings/go/kubernetes/controller/internal/odg/scanners"
	"ocm.software/open-component-model/bindings/go/kubernetes/controller/internal/odg/service"
	"ocm.software/open-component-model/bindings/go/kubernetes/controller/internal/odg/store"
	"ocm.software/open-component-model/bindings/go/kubernetes/controller/internal/odg/store/storetest"
	"ocm.software/open-component-model/bindings/go/scan"
	scanservice "ocm.software/open-component-model/bindings/go/scan/service"
	scanv1alpha1 "ocm.software/open-component-model/bindings/go/scan/spec/config/v1alpha1"
	"ocm.software/open-component-model/bindings/go/triage"
)

// Test_Integration_ScannerDeclarationsAcrossRestarts pins what a process of the service
// that starts while a scanner is down knows of that scanner: what the scanner declared
// to a process before. The scanner is listed with its finding types, and the findings
// stored for it count in the summary; it is not healthy; and a scan that is asked for
// is planned for it all the same, to wait in the queue until the scanner is back.
func Test_Integration_ScannerDeclarationsAcrossRestarts(t *testing.T) {
	db := storetest.New(t)
	ctx := t.Context()
	policy, err := triage.NewPolicy(triage.DefaultConfig(), nil)
	require.NoError(t, err)
	_, err = db.Store.EnsureTriagePolicy(ctx, policy, "test")
	require.NoError(t, err)

	declared := scan.Capabilities{
		Name: "trivy", Version: "1.0.0", FindingTypes: []scan.FindingType{scan.FindingTypeVulnerability},
		ResourceTypes: []string{"ociImage"}, TargetKinds: []scan.TargetKind{scan.TargetKindOCILayout, scan.TargetKindSBOM},
	}
	var down atomic.Bool
	answering := scanservice.NewHandler(stub{declared}, 1, t.TempDir())
	endpoint := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if down.Load() {
			http.Error(w, "the scanner is down", http.StatusBadGateway)
			return
		}
		answering.ServeHTTP(w, r)
	}))
	t.Cleanup(endpoint.Close)

	// process is one process of the service: a registry that knows only what it was
	// answered itself, and the services on the shared database.
	process := func(t *testing.T) (*scanners.Registry, *world) {
		t.Helper()
		registry, err := scanners.New(&scanv1alpha1.Config{Scanners: []scanv1alpha1.Scanner{
			{Name: "trivy", Endpoint: endpoint.URL},
			{Name: "never", Endpoint: "http://127.0.0.1:1"},
		}}, &http.Client{})
		require.NoError(t, err)
		services, err := service.New(service.Options{Store: db.Store, Scanners: registry, TriagePolicy: db.Store.ActiveTriagePolicy})
		require.NoError(t, err)
		for _, name := range registry.Names() {
			_, ok := registry.Poll(ctx, name)
			require.True(t, ok)
		}
		return registry, &world{t: t, db: db, services: services, admin: auth.Anonymous()}
	}
	listed := func(t *testing.T, w *world) map[string]service.Scanner {
		t.Helper()
		all, err := w.services.Scanners.List(ctx, w.admin)
		require.NoError(t, err)
		byName := map[string]service.Scanner{}
		for _, scanner := range all {
			byName[scanner.Name] = scanner
		}
		require.Len(t, byName, 2)
		return byName
	}
	const component = "example.org/app"
	summary := func(t *testing.T, w *world) []service.SummaryEntry {
		t.Helper()
		summaries, err := w.services.Findings.Summary(ctx, w.admin, []store.ComponentVersion{{Name: component, Version: "1.0.0"}})
		require.NoError(t, err)
		require.Len(t, summaries, 1)
		return summaries[0].Entries
	}
	critical := []service.SummaryEntry{{
		Type: scan.FindingTypeVulnerability, Source: "trivy", Categorisation: "CRITICAL", Value: 8, ScanStatus: service.ScanStatusOK,
	}}

	// The first process is answered by the scanner, and records what it declared.
	_, first := process(t)
	resource := first.track(component, "img", 1)
	first.scanned(1, 9.8)
	_, err = db.Store.Reassess(ctx, store.AssessScope{ResourceIDs: []int64{resource}, Cause: store.AssessLink})
	require.NoError(t, err)
	trivy := listed(t, first)["trivy"]
	require.True(t, trivy.Status.Healthy, trivy.Status.LastError)
	require.NotNil(t, trivy.State.Declared, "the declaration of the scanner was not recorded")
	assert.Equal(t, critical, summary(t, first))

	// The scanner goes down, and a second process starts.
	down.Store(true)
	registry, second := process(t)

	t.Run("the scanner is listed with what it declared, and as not healthy", func(t *testing.T) {
		trivy := listed(t, second)["trivy"]
		assert.False(t, trivy.Status.Healthy)
		assert.NotEmpty(t, trivy.Status.LastError)
		assert.False(t, trivy.Status.Known(), "this process was never answered")
		assert.True(t, trivy.Status.SucceededAt.IsZero())
		assert.Equal(t, "1.0.0", trivy.Status.Capabilities.Version)
		assert.Equal(t, declared.FindingTypes, trivy.Status.Capabilities.FindingTypes)
		assert.Equal(t, declared.ResourceTypes, trivy.Status.Capabilities.ResourceTypes)
		assert.Equal(t, declared.TargetKinds, trivy.Status.Capabilities.TargetKinds)
		assert.True(t, trivy.Status.Capabilities.DBUpdatedAt.IsZero(), "the state of its database is not known")
	})

	t.Run("a scanner that never answered any process declares nothing", func(t *testing.T) {
		never := listed(t, second)["never"]
		assert.False(t, never.Status.Healthy)
		assert.Nil(t, never.State.Declared)
		assert.Empty(t, never.Status.Capabilities.FindingTypes)
	})

	t.Run("its stored findings count in the summary", func(t *testing.T) {
		assert.Equal(t, critical, summary(t, second))
	})

	t.Run("a scan is planned on what the scanner declared to the other process", func(t *testing.T) {
		status, ok := registry.Status("trivy")
		require.True(t, ok)
		assert.False(t, status.Known())
		assert.Equal(t, declared.FindingTypes, status.Capabilities.FindingTypes, "the registry recalled what is kept for the scanner")
		selected, err := registry.Select(scan.Resource{Name: "img", Type: "ociImage"}, policy, nil)
		require.NoError(t, err)
		assert.Equal(t, []string{"trivy"}, selected, "and never the scanner nothing is known of")
		selected, err = registry.Select(scan.Resource{Name: "chart", Type: "helmChart"}, policy, nil)
		require.NoError(t, err)
		assert.Empty(t, selected, "by the resource types it declared")

		tasks, err := second.services.Scans.Trigger(ctx, second.admin, service.TriggerInput{
			Resources: []scan.Resource{{ComponentName: component, ComponentVersion: "1.0.0", Name: "img", Type: "ociImage"}},
		})
		require.NoError(t, err)
		require.Len(t, tasks, 1, "a task for the scanner that is down, and none for the one that never answered")
		assert.Equal(t, "trivy", tasks[0].Scanner)
		assert.Equal(t, store.TaskPending, tasks[0].State, "it waits in the queue until the scanner is back")
		assert.EqualValues(t, 1, storetest.Value[int64](t, db, `SELECT count(*) FROM scan_tasks`))
	})

	t.Run("a pushed report is held to what the scanner declared to the other process", func(t *testing.T) {
		// A process of its own: nothing but the push makes it recall the declarations.
		pushedTo, third := process(t)
		status, ok := pushedTo.Status("trivy")
		require.True(t, ok)
		require.False(t, status.Known())
		require.Empty(t, status.Capabilities.FindingTypes, "nothing was recalled before the push")

		now := db.Now(t)
		report := func(result scan.PlatformResult) *scan.Report {
			return &scan.Report{Target: scan.TargetKindFile, Results: []scan.PlatformResult{result}, StartedAt: now, FinishedAt: now}
		}
		licences := scan.PlatformResult{Other: []scan.Finding{{
			Type: "finding/license",
			Data: jsontext.Value(`{"package_name":"openssl","package_version":"1.1.1","license":{"name":"Apache-2.0"}}`),
		}}}
		score := 9.8
		vulnerabilities := scan.PlatformResult{Vulnerabilities: []scan.VulnerabilityFinding{{
			PackageName: "openssl", PackageVersion: "1.1.1", CVE: "CVE-2024-0001", CVSSScore: &score,
		}}}

		_, err := third.services.Reports.Ingest(ctx, third.admin, service.IngestInput{Scanner: "trivy", Digest: digest(1), Report: report(licences)})
		require.ErrorIs(t, err, service.ErrInvalidArgument, "the scanner declared vulnerabilities only")
		require.ErrorContains(t, err, "which the scanner does not declare")
		assert.EqualValues(t, 0, storetest.Value[int64](t, db, `SELECT count(*) FROM findings WHERE type = 'finding/license'`))

		result, err := third.services.Reports.Ingest(ctx, third.admin, service.IngestInput{Scanner: "trivy", Digest: digest(1), Report: report(vulnerabilities)})
		require.NoError(t, err, "a report of what it declared is taken while it is down")
		assert.NotZero(t, result.ScanID)

		_, err = third.services.Reports.Ingest(ctx, third.admin, service.IngestInput{Scanner: "never", Digest: digest(1), Report: report(licences)})
		require.NoError(t, err, "a scanner nothing is known of, to any process, is held to no declaration")
	})

	t.Run("when the scanner answers this process, it is healthy again and declares the same", func(t *testing.T) {
		down.Store(false)
		status, ok := registry.Poll(ctx, "trivy")
		require.True(t, ok)
		require.True(t, status.Healthy, status.LastError)
		trivy := listed(t, second)["trivy"]
		assert.True(t, trivy.Status.Healthy)
		assert.True(t, trivy.Status.Known())
		assert.Equal(t, declared.FindingTypes, trivy.Status.Capabilities.FindingTypes)
		selected, err := registry.Select(scan.Resource{Name: "img", Type: "ociImage"}, policy, nil)
		require.NoError(t, err)
		assert.Equal(t, []string{"trivy"}, selected)
	})
}
