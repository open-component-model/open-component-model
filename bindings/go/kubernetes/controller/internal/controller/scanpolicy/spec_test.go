package scanpolicy

import (
	"encoding/json/jsontext"
	"encoding/json/v2"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	apiextensionsv1 "k8s.io/apiextensions-apiserver/pkg/apis/apiextensions/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	odgv2 "ocm.software/open-component-model/bindings/go/kubernetes/controller/api/odg/v2"
	"ocm.software/open-component-model/bindings/go/kubernetes/controller/api/v1alpha1"
	"ocm.software/open-component-model/bindings/go/runtime"
)

const repositoryJSON = `{"type":"OCIRepository/v1","baseUrl":"ghcr.io","subPath":"acme/ocm"}`

func componentInfo(repository string) *v1alpha1.ComponentInfo {
	return &v1alpha1.ComponentInfo{
		RepositorySpec: &apiextensionsv1.JSON{Raw: []byte(repository)},
		Component:      "example.org/app",
		Version:        "1.2.3",
	}
}

func TestIDAndTenant(t *testing.T) {
	require.Equal(t, "prod-eu-1.team-a.web", odgv2.PolicyID("prod-eu-1", "team-a", "web"))
	require.Equal(t, "prod-eu-1/team-a", odgv2.Tenant("prod-eu-1", "team-a"))
}

func TestSpecForComponent(t *testing.T) {
	releasedAfter := time.Date(2026, 1, 2, 3, 4, 5, 0, time.FixedZone("CET", 3600))

	tests := []struct {
		name string
		spec v1alpha1.ScanPolicySpec
		want odgv2.ScanPolicySpec
	}{
		{
			name: "without a selection the policy follows the component",
			spec: v1alpha1.ScanPolicySpec{Mode: v1alpha1.ScanModeBinary, Recursive: new(true)},
			want: odgv2.ScanPolicySpec{
				Versions:  odgv2.VersionSelector{Exact: []string{"1.2.3"}},
				Mode:      odgv2.ScanModeBinary,
				Recursive: new(true),
			},
		},
		{
			name: "an object stored without mode and recursive has their defaults",
			spec: v1alpha1.ScanPolicySpec{},
			want: odgv2.ScanPolicySpec{
				Versions:  odgv2.VersionSelector{Exact: []string{"1.2.3"}},
				Mode:      odgv2.ScanModeBinary,
				Recursive: new(true),
			},
		},
		{
			name: "an empty selection is no selection",
			spec: v1alpha1.ScanPolicySpec{Versions: &v1alpha1.ScanVersionSelector{}, Resources: &v1alpha1.ScanResourceSelector{}},
			want: odgv2.ScanPolicySpec{
				Versions:  odgv2.VersionSelector{Exact: []string{"1.2.3"}},
				Mode:      odgv2.ScanModeBinary,
				Recursive: new(true),
			},
		},
		{
			name: "released after alone narrows the version of the component",
			spec: v1alpha1.ScanPolicySpec{Versions: &v1alpha1.ScanVersionSelector{ReleasedAfter: new(metav1.NewTime(releasedAfter))}},
			want: odgv2.ScanPolicySpec{
				Versions:  odgv2.VersionSelector{Exact: []string{"1.2.3"}, ReleasedAfter: new(releasedAfter.UTC())},
				Mode:      odgv2.ScanModeBinary,
				Recursive: new(true),
			},
		},
		{
			name: "everything set",
			spec: v1alpha1.ScanPolicySpec{
				Versions:       &v1alpha1.ScanVersionSelector{Constraint: ">=1.0.0", Latest: 3, ReleasedAfter: new(metav1.NewTime(releasedAfter))},
				Resources:      &v1alpha1.ScanResourceSelector{Types: []string{"ociImage"}, Names: []string{"web", "worker"}},
				Recursive:      new(false),
				Scanners:       []string{"trivy", "grype"},
				Mode:           v1alpha1.ScanModeSBOMWithBinaryFallback,
				Interval:       &metav1.Duration{Duration: 90 * time.Minute},
				RescanInterval: &metav1.Duration{Duration: 24 * time.Hour},
				Suspend:        true,
			},
			// The names are those of the API: interval is how often the policy is
			// expanded, rescanInterval how often artifacts are scanned again.
			want: odgv2.ScanPolicySpec{
				Versions:       odgv2.VersionSelector{Constraint: ">=1.0.0", Latest: new(3), ReleasedAfter: new(releasedAfter.UTC())},
				Resources:      odgv2.ResourceSelector{Types: []string{"ociImage"}, Names: []string{"web", "worker"}},
				Recursive:      new(false),
				Scanners:       []string{"trivy", "grype"},
				Mode:           odgv2.ScanModeSbomWithBinaryFallback,
				Interval:       "1h30m0s",
				RescanInterval: "24h0m0s",
				Suspend:        new(true),
			},
		},
		{
			name: "a constraint alone leaves the versions to the service",
			spec: v1alpha1.ScanPolicySpec{Versions: &v1alpha1.ScanVersionSelector{Constraint: "1.x"}, Mode: v1alpha1.ScanModeSBOM},
			want: odgv2.ScanPolicySpec{
				Versions:  odgv2.VersionSelector{Constraint: "1.x"},
				Mode:      odgv2.ScanModeSbom,
				Recursive: new(true),
			},
		},
		{
			name: "an interval of zero is the default of the service",
			spec: v1alpha1.ScanPolicySpec{Interval: &metav1.Duration{}, RescanInterval: &metav1.Duration{}},
			want: odgv2.ScanPolicySpec{
				Versions:  odgv2.VersionSelector{Exact: []string{"1.2.3"}},
				Mode:      odgv2.ScanModeBinary,
				Recursive: new(true),
			},
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			r := require.New(t)
			got, err := specForComponent(&tc.spec, componentInfo(repositoryJSON))
			r.NoError(err)

			tc.want.Component = "example.org/app"
			tc.want.Repository = jsontext.Value(repositoryJSON)
			r.JSONEq(repositoryJSON, string(got.Repository))
			got.Repository = tc.want.Repository
			r.Equal(tc.want, got)
			r.True(got.Mode.Valid())

			// What is sent has the one form the service stores a spec in.
			sent, err := json.Marshal(got, runtime.JSONOptions)
			r.NoError(err)
			var read odgv2.ScanPolicySpec
			r.NoError(json.Unmarshal(sent, &read, json.RejectUnknownMembers(true)))
			again, err := json.Marshal(read, runtime.JSONOptions)
			r.NoError(err)
			r.JSONEq(string(sent), string(again))
		})
	}
}

func TestSpecForResource(t *testing.T) {
	tests := []struct {
		name     string
		resource v1alpha1.ResourceInfo
		want     map[string]string
	}{
		{
			name:     "name, version and extra identity",
			resource: v1alpha1.ResourceInfo{Name: "web", Type: "ociImage", Version: "1.2.3", ExtraIdentity: map[string]string{"architecture": "arm64"}},
			want:     map[string]string{"name": "web", "version": "1.2.3", "architecture": "arm64"},
		},
		{
			name:     "a resource without version is selected by its name",
			resource: v1alpha1.ResourceInfo{Name: "web", Type: "ociImage"},
			want:     map[string]string{"name": "web"},
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			r := require.New(t)
			// What selects versions and resources of a component has no meaning for one resource.
			spec := v1alpha1.ScanPolicySpec{
				Versions:  &v1alpha1.ScanVersionSelector{Constraint: ">=1.0.0", Latest: 5},
				Resources: &v1alpha1.ScanResourceSelector{Types: []string{"helmChart"}},
				Recursive: new(true),
				Scanners:  []string{"trivy"},
				Mode:      v1alpha1.ScanModeSBOM,
			}
			extra := tc.resource.ExtraIdentity

			got, err := specForResource(&spec, componentInfo(repositoryJSON), &tc.resource)
			r.NoError(err)
			r.JSONEq(repositoryJSON, string(got.Repository))
			got.Repository = nil
			r.Equal(odgv2.ScanPolicySpec{
				Component: "example.org/app",
				Versions:  odgv2.VersionSelector{Exact: []string{"1.2.3"}},
				Resources: odgv2.ResourceSelector{Identities: []map[string]string{tc.want}},
				Recursive: new(false),
				Scanners:  []string{"trivy"},
				Mode:      odgv2.ScanModeSbom,
			}, got)
			r.Equal(extra, tc.resource.ExtraIdentity, "the status of the resource is not changed")
		})
	}
}

func TestSpecFailures(t *testing.T) {
	spec := &v1alpha1.ScanPolicySpec{}
	resource := &v1alpha1.ResourceInfo{Name: "web"}

	tests := []struct {
		name      string
		component *v1alpha1.ComponentInfo
		resource  *v1alpha1.ResourceInfo
		spec      *v1alpha1.ScanPolicySpec
		wantErr   string
	}{
		{name: "no component status", resource: resource, wantErr: "the status names no component version"},
		{name: "no component name", component: &v1alpha1.ComponentInfo{Version: "1.0.0"}, resource: resource, wantErr: "the status names no component version"},
		{name: "no version", component: &v1alpha1.ComponentInfo{Component: "example.org/app"}, resource: resource, wantErr: "the status names no component version"},
		{name: "no repository", component: &v1alpha1.ComponentInfo{Component: "example.org/app", Version: "1.0.0"}, resource: resource, wantErr: "the status names no repository"},
		{name: "repository is no JSON", component: componentInfo(`{"type":`), resource: resource, wantErr: "invalid repository specification"},
		{name: "unknown mode", component: componentInfo(repositoryJSON), resource: resource, spec: &v1alpha1.ScanPolicySpec{Mode: "Fast"}, wantErr: `unknown mode "Fast"`},
		{name: "no resource status", component: componentInfo(repositoryJSON), wantErr: "the status of the resource names no resource"},
		{name: "no resource name", component: componentInfo(repositoryJSON), resource: &v1alpha1.ResourceInfo{Type: "ociImage"}, wantErr: "the status of the resource names no resource"},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			given := spec
			if tc.spec != nil {
				given = tc.spec
			}
			_, err := specForResource(given, tc.component, tc.resource)
			require.ErrorContains(t, err, tc.wantErr)
			if tc.resource != nil && tc.resource.Name != "" {
				_, err = specForComponent(given, tc.component)
				require.ErrorContains(t, err, tc.wantErr)
			}
		})
	}
}

// TestRepositoryIsPassedOnAsItIs pins that the controller does not interpret a
// repository specification: which types there are and what they are called is for the
// service to say, which stores the specification in its own form or refuses it.
func TestRepositoryIsPassedOnAsItIs(t *testing.T) {
	for name, raw := range map[string]string{
		"a legacy type":                `{"type":"OCIRegistry","baseUrl":"ghcr.io","subPath":"acme/ocm"}`,
		"a short type":                 `{"type":"oci","baseUrl":"ghcr.io"}`,
		"an archive":                   `{"type":"ctf","filePath":"/data/archive"}`,
		"a type of a plugin":           `{ "type": "S3Repository/v1", "bucket": "components", "nested": {"keep": [1, 2]} }`,
		"a specification without type": `{"baseUrl":"ghcr.io"}`,
		"a member of the wrong kind":   `{"type":"OCIRegistry","baseUrl":{"host":"ghcr.io"}}`,
	} {
		t.Run(name, func(t *testing.T) {
			r := require.New(t)
			got, err := specForComponent(&v1alpha1.ScanPolicySpec{}, componentInfo(raw))
			r.NoError(err, "what the service refuses is refused by the service")
			r.JSONEq(raw, string(got.Repository))
			r.NotContains(string(got.Repository), " ", "without the white space of the object")
		})
	}
}

func TestRepositoryForms(t *testing.T) {
	const (
		id      = "prod.team-a.web"
		legacy  = `{"type":"OCIRegistry","baseUrl":"ghcr.io","subPath":"acme/ocm"}`
		spaced  = `{ "subPath": "acme/ocm", "baseUrl": "ghcr.io", "type": "OCIRegistry" }`
		another = `{"type":"OCIRegistry","baseUrl":"ghcr.io","subPath":"acme/other"}`
	)
	r := require.New(t)
	var forms repositoryForms

	r.JSONEq(legacy, string(forms.asStored(id, jsontext.Value(legacy))), "nothing is known before the first put")
	r.False(sameRepository(jsontext.Value(legacy), jsontext.Value(repositoryJSON)), "the controller does not know that the two are one repository")

	forms.remember(id, jsontext.Value(legacy), jsontext.Value(repositoryJSON))
	r.True(sameRepository(forms.asStored(id, jsontext.Value(legacy)), jsontext.Value(repositoryJSON)), "the answer to the put said so")
	r.True(sameRepository(forms.asStored(id, jsontext.Value(spaced)), jsontext.Value(repositoryJSON)), "however the same specification is written")
	r.JSONEq(another, string(forms.asStored(id, jsontext.Value(another))), "another specification is not what was sent")
	r.JSONEq(legacy, string(forms.asStored("prod.team-a.other", jsontext.Value(legacy))), "what one policy taught says nothing about another")

	forms.remember(id, jsontext.Value(`{"type":`), jsontext.Value(repositoryJSON))
	r.True(sameRepository(forms.asStored(id, jsontext.Value(legacy)), jsontext.Value(repositoryJSON)), "what cannot be compared is not remembered")
	r.Equal(`{"type":`, string(forms.asStored(id, jsontext.Value(`{"type":`))))

	forms.forget(id)
	r.JSONEq(legacy, string(forms.asStored(id, jsontext.Value(legacy))))
	forms.forget(id)
}

func TestTimeOf(t *testing.T) {
	r := require.New(t)
	r.Nil(timeOf(nil))
	r.Nil(timeOf(&time.Time{}))

	at := time.Date(2026, 5, 6, 7, 8, 9, 123456789, time.FixedZone("CET", 3600))
	got := timeOf(&at)
	r.NotNil(got)
	r.True(got.Time.Equal(time.Date(2026, 5, 6, 6, 8, 9, 0, time.UTC)), "whole seconds, as the cluster stores a time")
}

func TestSameSpec(t *testing.T) {
	releasedAfter := time.Date(2026, 1, 2, 3, 4, 5, 0, time.UTC)
	full := func() odgv2.ScanPolicySpec {
		return odgv2.ScanPolicySpec{
			Repository: jsontext.Value(repositoryJSON),
			Component:  "example.org/app",
			Versions:   odgv2.VersionSelector{Constraint: ">=1.0.0", Exact: []string{"1.2.3"}, Latest: new(3), ReleasedAfter: &releasedAfter},
			Resources: odgv2.ResourceSelector{
				Types: []string{"ociImage"}, Names: []string{"web", "worker"},
				Identities: []map[string]string{{"name": "web", "architecture": "arm64"}},
			},
			Recursive:      new(false),
			Scanners:       []string{"trivy", "grype"},
			Mode:           odgv2.ScanModeSbom,
			Interval:       "1h30m0s",
			RescanInterval: "24h0m0s",
			Suspend:        new(true),
		}
	}

	t.Run("what says the same", func(t *testing.T) {
		tests := []struct {
			name   string
			change func(spec *odgv2.ScanPolicySpec)
		}{
			{name: "the spec itself", change: func(*odgv2.ScanPolicySpec) {}},
			{name: "a duration spelled otherwise", change: func(spec *odgv2.ScanPolicySpec) { spec.Interval, spec.RescanInterval = "90m", "24h" }},
			{name: "the repository with its members in another order", change: func(spec *odgv2.ScanPolicySpec) {
				spec.Repository = jsontext.Value(`{ "subPath": "acme/ocm", "baseUrl": "ghcr.io", "type": "OCIRepository/v1" }`)
			}},
			{name: "the same instant in another zone", change: func(spec *odgv2.ScanPolicySpec) {
				spec.Versions.ReleasedAfter = new(releasedAfter.In(time.FixedZone("CET", 3600)))
			}},
		}
		for _, tc := range tests {
			t.Run(tc.name, func(t *testing.T) {
				desired, stored := full(), full()
				tc.change(&stored)
				require.True(t, sameSpec(&desired, &stored))
				require.True(t, sameSpec(&stored, &desired))
			})
		}
	})

	t.Run("an absent member is its default", func(t *testing.T) {
		r := require.New(t)
		absent := odgv2.ScanPolicySpec{Repository: jsontext.Value(repositoryJSON), Component: "example.org/app"}
		defaults := odgv2.ScanPolicySpec{
			Repository: jsontext.Value(repositoryJSON), Component: "example.org/app",
			Mode: odgv2.ScanModeBinary, Recursive: new(true), Suspend: new(false),
			Versions:  odgv2.VersionSelector{Exact: []string{}},
			Resources: odgv2.ResourceSelector{Types: []string{}, Names: []string{}, Identities: []map[string]string{}},
			Scanners:  []string{},
		}
		r.True(sameSpec(&absent, &defaults))
		r.True(sameSpec(&defaults, &absent))
	})

	t.Run("what differs", func(t *testing.T) {
		tests := []struct {
			name   string
			change func(spec *odgv2.ScanPolicySpec)
		}{
			{name: "the component", change: func(spec *odgv2.ScanPolicySpec) { spec.Component = "example.org/other" }},
			{name: "the repository", change: func(spec *odgv2.ScanPolicySpec) {
				spec.Repository = jsontext.Value(`{"type":"OCIRepository/v1","baseUrl":"ghcr.io","subPath":"acme/other"}`)
			}},
			{name: "a repository that is no specification", change: func(spec *odgv2.ScanPolicySpec) { spec.Repository = jsontext.Value(`"ghcr.io"`) }},
			{name: "the repository under another name of its type", change: func(spec *odgv2.ScanPolicySpec) {
				spec.Repository = jsontext.Value(`{"type":"OCIRegistry","baseUrl":"ghcr.io","subPath":"acme/ocm"}`)
			}},
			{name: "the constraint", change: func(spec *odgv2.ScanPolicySpec) { spec.Versions.Constraint = ">=2.0.0" }},
			{name: "the versions", change: func(spec *odgv2.ScanPolicySpec) { spec.Versions.Exact = []string{"1.2.4"} }},
			{name: "latest", change: func(spec *odgv2.ScanPolicySpec) { spec.Versions.Latest = new(4) }},
			{name: "no latest", change: func(spec *odgv2.ScanPolicySpec) { spec.Versions.Latest = nil }},
			{name: "released after", change: func(spec *odgv2.ScanPolicySpec) { spec.Versions.ReleasedAfter = new(releasedAfter.Add(time.Second)) }},
			{name: "no released after", change: func(spec *odgv2.ScanPolicySpec) { spec.Versions.ReleasedAfter = nil }},
			{name: "the types", change: func(spec *odgv2.ScanPolicySpec) { spec.Resources.Types = []string{"blob"} }},
			{name: "the order of the names", change: func(spec *odgv2.ScanPolicySpec) { spec.Resources.Names = []string{"worker", "web"} }},
			{name: "an identity", change: func(spec *odgv2.ScanPolicySpec) {
				spec.Resources.Identities = []map[string]string{{"name": "web", "architecture": "amd64"}}
			}},
			{name: "recursive", change: func(spec *odgv2.ScanPolicySpec) { spec.Recursive = nil }},
			{name: "the scanners", change: func(spec *odgv2.ScanPolicySpec) { spec.Scanners = []string{"trivy"} }},
			{name: "the mode", change: func(spec *odgv2.ScanPolicySpec) { spec.Mode = "" }},
			{name: "the interval", change: func(spec *odgv2.ScanPolicySpec) { spec.Interval = "2h" }},
			{name: "no interval", change: func(spec *odgv2.ScanPolicySpec) { spec.Interval = "" }},
			{name: "an interval that is none", change: func(spec *odgv2.ScanPolicySpec) { spec.Interval = "often" }},
			{name: "the rescan interval", change: func(spec *odgv2.ScanPolicySpec) { spec.RescanInterval = "48h" }},
			{name: "suspend", change: func(spec *odgv2.ScanPolicySpec) { spec.Suspend = nil }},
		}
		for _, tc := range tests {
			t.Run(tc.name, func(t *testing.T) {
				desired, stored := full(), full()
				tc.change(&stored)
				require.False(t, sameSpec(&desired, &stored))
				require.False(t, sameSpec(&stored, &desired))
			})
		}
	})
}
