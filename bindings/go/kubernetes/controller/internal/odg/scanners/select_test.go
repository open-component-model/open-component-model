package scanners_test

import (
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"ocm.software/open-component-model/bindings/go/kubernetes/controller/internal/odg/scanners"
	"ocm.software/open-component-model/bindings/go/scan"
	"ocm.software/open-component-model/bindings/go/triage"
)

// licences is a finding configuration for licences that leaves out the internal
// components.
const licences = `
- type: finding/license
  categorisations:
    - {id: CLEAN, display_name: Clean, value: 0}
    - {id: BLOCKER, display_name: Blocker, value: 16, allowed_processing_time: 7, selector: {license_names: ["GPL-.*"]}}
  filter:
    - {semantics: exclude, component_name: example.org/internal/.*}
`

// triagePolicy is the built-in triage policy, which knows vulnerabilities only, with
// the given finding configurations added.
func triagePolicy(t *testing.T, extra string) triage.Policy {
	t.Helper()
	cfgs := triage.DefaultConfig()
	if extra != "" {
		more, err := triage.Load(strings.NewReader(extra))
		require.NoError(t, err)
		cfgs = append(cfgs, more...)
	}
	policy, err := triage.NewPolicy(cfgs, nil)
	require.NoError(t, err)
	return policy
}

func TestRegistrySelectsTheScannersOfAResource(t *testing.T) {
	// In the order of the configuration: trivy finds vulnerabilities in images and
	// blobs, license finds licences in anything, multi finds both in charts, and late
	// does not answer at first.
	trivy, license, multi, late := newStub("trivy"), newStub("license"), newStub("multi"), newStub("late")
	trivy.set(func(c *scan.Capabilities) { c.ResourceTypes = []string{"ociImage", "blob"} }, nil)
	license.set(func(c *scan.Capabilities) { c.FindingTypes = []scan.FindingType{scan.FindingTypeLicense} }, nil)
	multi.set(func(c *scan.Capabilities) {
		c.FindingTypes = []scan.FindingType{scan.FindingTypeLicense, scan.FindingTypeVulnerability}
		c.ResourceTypes = []string{"helmChart"}
	}, nil)
	late.set(nil, errors.New("starting"))
	services := []*scannerService{serveScanner(t, trivy), serveScanner(t, license), serveScanner(t, multi), serveScanner(t, late)}

	var trust, entries []string
	for i, name := range []string{"trivy", "license", "multi", "late"} {
		trust = append(trust, services[i].trusting(t))
		entries = append(entries, entry(name, services[i].URL))
	}
	hc, err := scanners.NewHTTPClient(configuration(t, trust...))
	require.NoError(t, err)
	// Every scanner is asked once; after that only when the test says so.
	registry, err := scanners.New(scanConfig(t, entries...), hc, scanners.WithPollInterval(time.Hour))
	require.NoError(t, err)
	running(t, registry)
	require.Equal(t, []string{"trivy", "license", "multi", "late"}, registry.Names())

	builtin, withLicences := triagePolicy(t, ""), triagePolicy(t, licences)
	resource := func(component, resourceType string) scan.Resource {
		return scan.Resource{ComponentName: component, ComponentVersion: "1.0.0", Name: "thing", Version: "1.0.0", Type: resourceType}
	}
	image, chart := resource("example.org/app", "ociImage"), resource("example.org/app", "helmChart")
	internalImage, internalChart := resource("example.org/internal/tool", "ociImage"), resource("example.org/internal/tool", "helmChart")

	cases := []struct {
		name      string
		resource  scan.Resource
		policy    triage.Policy
		requested []string
		want      []string
		wantErr   string
	}{
		{name: "by resource type and by what the policy assesses", resource: image, policy: builtin, want: []string{"trivy"}},
		{name: "a finding type the policy configures brings its scanner in", resource: image, policy: withLicences, want: []string{"trivy", "license"}},
		{name: "a scanner of several finding types needs one that is assessed", resource: chart, policy: builtin, want: []string{"multi"}},
		{name: "in the order of the configuration", resource: chart, policy: withLicences, want: []string{"license", "multi"}},
		{name: "a filter of the policy leaves a scanner out", resource: internalImage, policy: withLicences, want: []string{"trivy"}},
		{name: "but not one with another finding type that is assessed", resource: internalChart, policy: withLicences, want: []string{"multi"}},
		{name: "a type no scanner accepts", resource: resource("example.org/app", "directoryTree"), policy: builtin},
		{name: "a policy that assesses nothing", resource: image, policy: triage.Policy{}},
		{
			name: "requested: exactly those, in the order of the configuration", resource: image, policy: builtin,
			requested: []string{"license", "trivy"}, want: []string{"trivy", "license"},
		},
		{
			name: "requested: whatever the scanner said it scans", resource: chart, policy: triage.Policy{},
			requested: []string{"trivy"}, want: []string{"trivy"},
		},
		{
			name: "requested: also a scanner that never answered", resource: image, policy: builtin,
			requested: []string{"late"}, want: []string{"late"},
		},
		{
			name: "requested: each once", resource: image, policy: builtin,
			requested: []string{"trivy", "late", "trivy"}, want: []string{"trivy", "late"},
		},
		{
			name: "requested: a scanner that is not registered", resource: image, policy: builtin,
			requested: []string{"trivy", "grype"}, wantErr: `scanner "grype" is not registered`,
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got, err := registry.Select(tc.resource, tc.policy, tc.requested)
			if tc.wantErr != "" {
				require.ErrorContains(t, err, tc.wantErr)
				require.Nil(t, got)
				return
			}
			require.NoError(t, err)
			require.Equal(t, tc.want, got)
		})
	}

	t.Run("a scanner that never said what it scans is selected once it did", func(t *testing.T) {
		got, err := registry.Select(image, builtin, nil)
		require.NoError(t, err)
		require.Equal(t, []string{"trivy"}, got, "nothing is known about the late one")

		late.set(nil, nil)
		status, ok := registry.Poll(t.Context(), "late")
		require.True(t, ok)
		require.True(t, status.Known())
		got, err = registry.Select(image, builtin, nil)
		require.NoError(t, err)
		require.Equal(t, []string{"trivy", "late"}, got)
	})

	t.Run("a scanner that fails keeps being selected by what it said last", func(t *testing.T) {
		trivy.set(nil, errors.New("database is being refreshed"))
		status, ok := registry.Poll(t.Context(), "trivy")
		require.True(t, ok)
		require.False(t, status.Healthy)
		got, err := registry.Select(image, withLicences, nil)
		require.NoError(t, err)
		require.Contains(t, got, "trivy")
	})
}
