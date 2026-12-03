package service_test

import (
	"encoding/json/jsontext"
	"net/http"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"ocm.software/open-component-model/bindings/go/kubernetes/controller/internal/odg/auth"
	"ocm.software/open-component-model/bindings/go/kubernetes/controller/internal/odg/scanners"
	"ocm.software/open-component-model/bindings/go/kubernetes/controller/internal/odg/service"
	"ocm.software/open-component-model/bindings/go/kubernetes/controller/internal/odg/store"
	"ocm.software/open-component-model/bindings/go/kubernetes/controller/internal/odg/store/storetest"
	"ocm.software/open-component-model/bindings/go/scan"
	scanv1alpha1 "ocm.software/open-component-model/bindings/go/scan/spec/config/v1alpha1"
	"ocm.software/open-component-model/bindings/go/triage"
)

// A scanner that only pushes declares nothing: what is said of it is its name and the
// finding types the service has findings of from it. A report pushed through this
// process shows at once.
func Test_Integration_PushOnlyFindingTypes(t *testing.T) {
	db := storetest.New(t)
	ctx := t.Context()
	policy, err := triage.NewPolicy(triage.DefaultConfig(), nil)
	require.NoError(t, err)
	_, err = db.Store.EnsureTriagePolicy(ctx, policy, "test")
	require.NoError(t, err)
	registry, err := scanners.New(&scanv1alpha1.Config{Scanners: []scanv1alpha1.Scanner{{Name: "ci"}, {Name: "codescan"}}}, &http.Client{})
	require.NoError(t, err)
	services, err := service.New(service.Options{Store: db.Store, Scanners: registry, TriagePolicy: db.Store.ActiveTriagePolicy})
	require.NoError(t, err)
	admin := auth.Anonymous()

	_, err = db.Store.UpsertResource(ctx, "team-a", scan.Resource{
		ComponentName: "example.org/app", ComponentVersion: "1.0.0", Name: "img", Version: "1.0.0", Type: "ociImage", Digest: digest(1),
	}, store.OriginPolicy, jsontext.Value(`{"type":"OCIRepository/v1","baseUrl":"registry.example.org"}`), nil)
	require.NoError(t, err)

	listed := func() []service.PushOnlyScanner {
		t.Helper()
		pushing, err := services.Scanners.PushOnly(ctx, admin)
		require.NoError(t, err)
		return pushing
	}
	none := []scan.FindingType{}
	assert.Equal(t, []service.PushOnlyScanner{{Name: "ci", FindingTypes: none}, {Name: "codescan", FindingTypes: none}}, listed(),
		"in the order of the configuration, with nothing before the first report")

	score := 9.8
	now := db.Now(t)
	_, err = services.Reports.Ingest(ctx, admin, service.IngestInput{
		Scanner: "ci", Digest: digest(1),
		Report: &scan.Report{
			Target: scan.TargetKindFile, StartedAt: now, FinishedAt: now,
			Results: []scan.PlatformResult{{Vulnerabilities: []scan.VulnerabilityFinding{{
				PackageName: "openssl", PackageVersion: "1.1.1", CVE: "CVE-2024-0001", CVSSScore: &score,
			}}}},
		},
	})
	require.NoError(t, err)
	assert.Equal(t, []service.PushOnlyScanner{
		{Name: "ci", FindingTypes: []scan.FindingType{scan.FindingTypeVulnerability}},
		{Name: "codescan", FindingTypes: none},
	}, listed(), "what was just pushed is not answered from what was read before it")

	_, err = services.Scanners.PushOnly(ctx, auth.Principal{})
	require.ErrorIs(t, err, service.ErrPermissionDenied)
}

// Without a scanner that only pushes there is nobody to say anything about, and nothing
// is read.
func Test_Integration_NoPushOnlyScanner(t *testing.T) {
	w := newWorld(t)
	pushing, err := w.services.Scanners.PushOnly(t.Context(), w.admin)
	require.NoError(t, err)
	assert.Empty(t, pushing)
}
