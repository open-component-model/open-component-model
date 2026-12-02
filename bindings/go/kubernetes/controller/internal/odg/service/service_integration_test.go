package service_test

import (
	"context"
	"encoding/json/jsontext"
	"fmt"
	"net/http"
	"net/http/httptest"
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

func TestMain(m *testing.M) {
	storetest.Main(m)
}

// stub is a scanner service that only says what it reports.
type stub struct{ capabilities scan.Capabilities }

func (s stub) Capabilities(context.Context) (scan.Capabilities, error) { return s.capabilities, nil }

func (s stub) Scan(context.Context, scan.Request) (*scan.Report, error) {
	return nil, scan.ErrUnsupported
}

// world is the services of a test on a database of its own, with one scanner, "trivy",
// that reports vulnerabilities.
type world struct {
	t        *testing.T
	db       *storetest.DB
	services *service.Services
	admin    auth.Principal
}

func newWorld(t *testing.T) *world {
	t.Helper()
	db := storetest.New(t)
	ctx := t.Context()
	policy, err := triage.NewPolicy(triage.DefaultConfig(), nil)
	require.NoError(t, err)
	_, err = db.Store.EnsureTriagePolicy(ctx, policy, "test")
	require.NoError(t, err)

	endpoint := httptest.NewServer(scanservice.NewHandler(stub{scan.Capabilities{
		Name: "trivy", Version: "1.0.0", FindingTypes: []scan.FindingType{scan.FindingTypeVulnerability},
	}}, 1, t.TempDir()))
	t.Cleanup(endpoint.Close)
	registry, err := scanners.New(&scanv1alpha1.Config{Scanners: []scanv1alpha1.Scanner{{Name: "trivy", Endpoint: endpoint.URL}}}, &http.Client{})
	require.NoError(t, err)
	status, ok := registry.Poll(ctx, "trivy")
	require.True(t, ok)
	require.True(t, status.Healthy, status.LastError)

	services, err := service.New(service.Options{Store: db.Store, Scanners: registry, TriagePolicy: db.Store.ActiveTriagePolicy})
	require.NoError(t, err)
	return &world{t: t, db: db, services: services, admin: auth.Anonymous()}
}

func digest(n int) string {
	return fmt.Sprintf("sha256:%064x", n)
}

// track records a resource a policy selected once, linked to the n-th artifact, or to
// none for n = 0, and returns its id.
func (w *world) track(component, name string, artifact int) int64 {
	w.t.Helper()
	resource := scan.Resource{ComponentName: component, ComponentVersion: "1.0.0", Name: name, Version: "1.0.0", Type: "ociImage"}
	if artifact > 0 {
		resource.Digest = digest(artifact)
	}
	ref, err := w.db.Store.UpsertResource(w.t.Context(), "", resource, store.OriginPolicy, jsontext.Value(`{"type":"OCIRepository/v1","baseUrl":"registry.example.org"}`), nil)
	require.NoError(w.t, err)
	return ref.ID
}

// scanned commits a report of trivy for the n-th artifact with one vulnerability per
// score.
func (w *world) scanned(artifact int, scores ...float64) {
	w.t.Helper()
	ctx := w.t.Context()
	stored, err := w.db.Store.GetArtifact(ctx, digest(artifact))
	require.NoError(w.t, err)
	now := w.db.Now(w.t)
	result := scan.PlatformResult{}
	for i, score := range scores {
		result.Vulnerabilities = append(result.Vulnerabilities, scan.VulnerabilityFinding{
			PackageName: "openssl", PackageVersion: "1.1.1", CVE: fmt.Sprintf("CVE-2024-%04d", i+1), CVSSScore: &score,
		})
	}
	_, err = w.db.Store.CommitScan(ctx, store.CommitScanParams{
		ArtifactID: stored.ID, Scanner: "trivy", Kind: store.ScanKindContent, FindingTypes: []scan.FindingType{scan.FindingTypeVulnerability},
		Report: &scan.Report{Target: scan.TargetKindFile, Results: []scan.PlatformResult{result}, StartedAt: now, FinishedAt: now},
	})
	require.NoError(w.t, err)
}

// Test_Integration_Summary pins the compliance state the legacy surface shows per
// resource and finding type: unknown until a datasource of the type scanned the
// artifact, clean when nothing is to be done, and else the worst of what is open.
func Test_Integration_Summary(t *testing.T) {
	w := newWorld(t)
	ctx := t.Context()
	const component = "example.org/app"
	vulnerable := w.track(component, "vulnerable", 1)
	clean := w.track(component, "clean", 2)
	rescored := w.track(component, "rescored", 3)
	unscanned := w.track(component, "unscanned", 4)
	unresolved := w.track(component, "unresolved", 0)
	other := w.track("example.org/other", "img", 1)
	w.scanned(1, 9.8, 5.0)
	w.scanned(2)
	w.scanned(3, 7.5)
	for _, id := range []int64{vulnerable, clean, rescored, unscanned, unresolved, other} {
		_, err := w.db.Store.Reassess(ctx, store.AssessScope{ResourceIDs: []int64{id}, Cause: store.AssessLink})
		require.NoError(t, err)
	}
	_, err := w.services.Rescorings.Create(ctx, w.admin, []service.NewRescoring{{
		FindingType: scan.FindingTypeVulnerability, Subject: map[string]any{"package_name": "openssl", "cve": "CVE-2024-0001"},
		Scope:    triage.ScopeArtefact,
		Resource: scan.Resource{ComponentName: component, Name: "rescored"}, Severity: "NONE", Comment: "not reachable",
	}})
	require.NoError(t, err)

	summaries, err := w.services.Findings.Summary(ctx, w.admin, []store.ComponentVersion{{Name: component, Version: "1.0.0"}})
	require.NoError(t, err)
	got := map[int64][]service.SummaryEntry{}
	var order []int64
	for _, summary := range summaries {
		got[summary.Resource.ID] = summary.Entries
		order = append(order, summary.Resource.ID)
		assert.Equal(t, component, summary.Resource.ComponentName)
	}
	assert.Equal(t, []int64{vulnerable, clean, rescored, unscanned, unresolved}, order, "the resources of the component version, by id")

	unknown := []service.SummaryEntry{{
		Type: scan.FindingTypeVulnerability, Categorisation: service.SummaryUnknown, Value: service.SummaryUnknownValue, ScanStatus: service.ScanStatusNoData,
	}}
	cleanEntry := []service.SummaryEntry{{
		Type: scan.FindingTypeVulnerability, Categorisation: service.SummaryClean, Value: 0, ScanStatus: service.ScanStatusOK,
	}}
	assert.Equal(t, []service.SummaryEntry{{
		Type: scan.FindingTypeVulnerability, Source: "trivy", Categorisation: "CRITICAL", Value: 8, ScanStatus: service.ScanStatusOK,
	}}, got[vulnerable], "the worst of what is open, and who reported it")
	assert.Equal(t, cleanEntry, got[clean], "scanned, nothing found")
	assert.Equal(t, cleanEntry, got[rescored], "scanned, and what was found is rescored to nothing")
	assert.Equal(t, unknown, got[unscanned], "its artifact was never scanned")
	assert.Equal(t, unknown, got[unresolved], "its artifact is not known")

	t.Run("every version of a component, and nothing for a principal that sees none of it", func(t *testing.T) {
		all, err := w.services.Findings.Summary(ctx, w.admin, []store.ComponentVersion{{Name: component}, {Name: "example.org/other"}})
		require.NoError(t, err)
		assert.Len(t, all, 6)

		binding, err := auth.NewBinding("reader", "elsewhere/.*")
		require.NoError(t, err)
		none, err := w.services.Findings.Summary(ctx, auth.Principal{Bindings: []auth.Binding{binding}}, []store.ComponentVersion{{Name: component}})
		require.NoError(t, err)
		assert.Empty(t, none)

		_, err = w.services.Findings.Summary(ctx, auth.Principal{}, []store.ComponentVersion{{Name: component}})
		require.ErrorIs(t, err, service.ErrPermissionDenied)
		_, err = w.services.Findings.Summary(ctx, w.admin, []store.ComponentVersion{{}})
		require.ErrorIs(t, err, service.ErrInvalidArgument)
		empty, err := w.services.Findings.Summary(ctx, w.admin, nil)
		require.NoError(t, err)
		assert.Empty(t, empty)
	})
}

// Test_Integration_Select pins how a resource is used as a filter: what it gives narrows,
// what it leaves out does not.
func Test_Integration_Select(t *testing.T) {
	w := newWorld(t)
	ctx := t.Context()
	first := w.track("example.org/app", "img", 1)
	second := w.track("example.org/other", "img", 2)
	w.track("example.org/app", "base", 1)

	ids := func(selector scan.Resource) []int64 {
		matched, err := w.services.Inventory.Select(ctx, w.admin, selector)
		require.NoError(t, err)
		var ids []int64
		for i := range matched {
			ids = append(ids, matched[i].ID)
		}
		return ids
	}
	assert.Equal(t, []int64{first, second}, ids(scan.Resource{Name: "img", Type: "ociImage"}))
	assert.Equal(t, []int64{first}, ids(scan.Resource{Name: "img", Type: "ociImage", ComponentName: "example.org/app"}))
	assert.Equal(t, []int64{second}, ids(scan.Resource{Name: "img", Type: "ociImage", Digest: digest(2)}))
	assert.Equal(t, []int64{first, second}, ids(scan.Resource{Name: "img", Type: "ociImage", Kind: scan.KindResource, Version: "1.0.0"}))
	assert.Empty(t, ids(scan.Resource{Name: "img", Type: "ociImage", Kind: scan.KindSource}))
	assert.Empty(t, ids(scan.Resource{Name: "img", Type: "blob"}))
	assert.Empty(t, ids(scan.Resource{Name: "img", Type: "ociImage", ExtraIdentity: map[string]string{"architecture": "amd64"}}))

	_, err := w.services.Inventory.Select(ctx, w.admin, scan.Resource{Name: "img"})
	require.ErrorIs(t, err, service.ErrInvalidArgument)
}
