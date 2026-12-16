package internal_test

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	descriptor "ocm.software/open-component-model/bindings/go/descriptor/runtime"
	"ocm.software/open-component-model/bindings/go/helm/internal"
	helmaccess "ocm.software/open-component-model/bindings/go/helm/spec/access"
	"ocm.software/open-component-model/bindings/go/http/redact"
	ociresource "ocm.software/open-component-model/bindings/go/oci/repository/resource"
	ociaccessv1 "ocm.software/open-component-model/bindings/go/oci/spec/access/v1"
	ocicredentialsspecv1 "ocm.software/open-component-model/bindings/go/oci/spec/identity/v1"
	"ocm.software/open-component-model/bindings/go/runtime"
)

func TestCredentialConsumerIdentity(t *testing.T) {
	t.Parallel()

	helmType := runtime.NewUnversionedType(helmaccess.LegacyHelmChartConsumerType).String()
	ociType := ocicredentialsspecv1.Type.String()

	tests := []struct {
		name             string
		repository       string
		chart            string
		expectedIdentity runtime.Identity
		expectedErr      string
	}{
		{
			name:       "HTTPS repository identifies the repository, not the chart",
			repository: "https://charts.example.com/stable",
			chart:      "mychart",
			expectedIdentity: runtime.Identity{
				"type":     helmType,
				"scheme":   "https",
				"hostname": "charts.example.com",
				"path":     "stable",
			},
		},
		{
			name:       "HTTP repository with port",
			repository: "http://charts.example.com:8080/repo",
			chart:      "mychart",
			expectedIdentity: runtime.Identity{
				"type":     helmType,
				"scheme":   "http",
				"hostname": "charts.example.com",
				"port":     "8080",
				"path":     "repo",
			},
		},
		{
			name:       "OCI repository joins the chart name into the path",
			repository: "oci://registry.example.com/charts",
			chart:      "mychart",
			expectedIdentity: runtime.Identity{
				"type":     ociType,
				"scheme":   "oci",
				"hostname": "registry.example.com",
				"path":     "charts/mychart",
			},
		},
		{
			name:       "OCI repository with trailing slash and port",
			repository: "oci://registry.example.com:5000/charts/",
			chart:      "mychart",
			expectedIdentity: runtime.Identity{
				"type":     ociType,
				"scheme":   "oci",
				"hostname": "registry.example.com",
				"port":     "5000",
				"path":     "charts/mychart",
			},
		},
		{
			name:       "OCI repository on an IPv6 host",
			repository: "oci://[::1]:5000/charts",
			chart:      "mychart",
			expectedIdentity: runtime.Identity{
				"type":     ociType,
				"scheme":   "oci",
				"hostname": "::1",
				"port":     "5000",
				"path":     "charts/mychart",
			},
		},
		{
			name:       "OCI repository without path uses the chart name as path",
			repository: "oci://registry.example.com",
			chart:      "mychart",
			expectedIdentity: runtime.Identity{
				"type":     ociType,
				"scheme":   "oci",
				"hostname": "registry.example.com",
				"path":     "mychart",
			},
		},
		{
			name:       "OCI reference with tag and no chart name (helm input) strips the tag",
			repository: "oci://registry.example.com/charts/mychart:1.0.0",
			expectedIdentity: runtime.Identity{
				"type":     ociType,
				"scheme":   "oci",
				"hostname": "registry.example.com",
				"path":     "charts/mychart",
			},
		},
		{
			name:       "OCI reference with tag and digest strips both",
			repository: "oci://registry.example.com/charts/mychart:1.0.0@sha256:0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef",
			expectedIdentity: runtime.Identity{
				"type":     ociType,
				"scheme":   "oci",
				"hostname": "registry.example.com",
				"path":     "charts/mychart",
			},
		},
		{
			name:       "OCI repository without chart name falls back to the repository path",
			repository: "oci://registry.example.com/charts",
			expectedIdentity: runtime.Identity{
				"type":     ociType,
				"scheme":   "oci",
				"hostname": "registry.example.com",
				"path":     "charts",
			},
		},
		{
			name:       "OCI repository without path and chart name has no path",
			repository: "oci://registry.example.com",
			expectedIdentity: runtime.Identity{
				"type":     ociType,
				"scheme":   "oci",
				"hostname": "registry.example.com",
			},
		},
		{
			name:        "returns error for an invalid OCI repository name",
			repository:  "oci://registry.example.com/Charts",
			chart:       "mychart",
			expectedErr: "error parsing OCI chart reference",
		},
		{
			name:        "returns error for empty repository (local helm input)",
			repository:  "",
			expectedErr: "no helm repository specified",
		},
		{
			name:        "returns error for invalid URL",
			repository:  "://invalid",
			expectedErr: "error parsing helm repository URL to identity",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			identity, err := internal.CredentialConsumerIdentity(redact.SecretURL(tt.repository), tt.chart)

			if tt.expectedErr != "" {
				require.ErrorContains(t, err, tt.expectedErr)
				assert.Nil(t, identity)
				return
			}

			require.NoError(t, err)
			assert.Equal(t, tt.expectedIdentity, identity)
		})
	}
}

func TestCredentialConsumerIdentityOCIChartMatching(t *testing.T) {
	t.Parallel()

	identity, err := internal.CredentialConsumerIdentity("oci://registry.example.com/charts", "mychart")
	require.NoError(t, err)

	tests := []struct {
		path    string
		matches bool
	}{
		{path: "charts/mychart", matches: true},
		{path: "charts/*", matches: true},
		{path: "charts/**", matches: true},
		{path: "{charts,charts/**}", matches: true}, // pathprefix: charts
		{path: "", matches: true},
		{path: "charts", matches: false},
		{path: "charts/other", matches: false},
	}
	for _, tt := range tests {
		t.Run(tt.path, func(t *testing.T) {
			t.Parallel()
			entry := runtime.Identity{"hostname": "registry.example.com"}
			entry.SetType(ocicredentialsspecv1.Type)
			if tt.path != "" {
				entry[runtime.IdentityAttributePath] = tt.path
			}
			assert.Equal(t, tt.matches, identity.Match(entry))
		})
	}
}

// The OCI identity of an oci:// chart must equal the one the OCI resource
// repository resolves for the same reference.
func TestCredentialConsumerIdentityEqualsOCIImageIdentity(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name       string
		repository string
		chart      string
		imageRef   string
	}{
		{
			name:       "helm access",
			repository: "oci://registry.example.com/charts",
			chart:      "mychart",
			imageRef:   "oci://registry.example.com/charts/mychart:1.0.0",
		},
		{
			name:       "helm input with port and digest",
			repository: "oci://registry.example.com:5000/charts/mychart:1.0.0@sha256:0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef",
			imageRef:   "oci://registry.example.com:5000/charts/mychart:1.0.0",
		},
	}

	ociRepo := ociresource.NewResourceRepository(nil)
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			helmIdentity, err := internal.CredentialConsumerIdentity(redact.SecretURL(tt.repository), tt.chart)
			require.NoError(t, err)

			ociIdentity, err := ociRepo.GetResourceCredentialConsumerIdentity(t.Context(), &descriptor.Resource{
				Access: &ociaccessv1.OCIImage{
					Type:           runtime.NewVersionedType(ociaccessv1.LegacyType, ociaccessv1.LegacyTypeVersion),
					ImageReference: tt.imageRef,
				},
			})
			require.NoError(t, err)

			assert.Equal(t, ociIdentity, helmIdentity)
		})
	}
}
