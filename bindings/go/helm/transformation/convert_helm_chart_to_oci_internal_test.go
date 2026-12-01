package transformation

import (
	"bytes"
	"encoding/json/jsontext"
	"encoding/json/v2"
	"log/slog"
	"os"
	"path/filepath"
	"testing"
	"time"

	ociImageSpecV1 "github.com/opencontainers/image-spec/specs-go/v1"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"ocm.software/open-component-model/bindings/go/blob/filesystem"
	filesystemaccess "ocm.software/open-component-model/bindings/go/blob/filesystem/spec/access"
	filev1alpha1 "ocm.software/open-component-model/bindings/go/blob/filesystem/spec/access/v1alpha1"
	descv2 "ocm.software/open-component-model/bindings/go/descriptor/v2"
	"ocm.software/open-component-model/bindings/go/helm/internal"
	"ocm.software/open-component-model/bindings/go/helm/internal/oci"
	"ocm.software/open-component-model/bindings/go/helm/spec/access"
	"ocm.software/open-component-model/bindings/go/helm/spec/access/v1"
	"ocm.software/open-component-model/bindings/go/helm/transformation/spec/v1alpha1"
	ocitar "ocm.software/open-component-model/bindings/go/oci/tar"
	"ocm.software/open-component-model/bindings/go/runtime"
)

func TestReferenceFromHelmAccess(t *testing.T) {
	tests := []struct {
		name        string
		helmAccess  v1.Helm
		expected    string
		expectError bool
		errContains string
	}{
		{
			name: "OCI repo with chart name and version field",
			helmAccess: v1.Helm{
				HelmRepository: "oci://ghcr.io/charts",
				HelmChart:      "mychart",
				Version:        "1.0.0",
			},
			expected: "charts/mychart:1.0.0",
		},
		{
			name: "OCI repo with version in chart name (colon-separated)",
			helmAccess: v1.Helm{
				HelmRepository: "oci://ghcr.io/charts",
				HelmChart:      "mychart:2.0.0",
			},
			expected: "charts/mychart:2.0.0",
		},
		{
			name: "HTTPS repo with chart name and version",
			helmAccess: v1.Helm{
				HelmRepository: "https://example.com",
				HelmChart:      "mychart",
				Version:        "0.1.0",
			},
			expected: "mychart:0.1.0",
		},
		{
			name: "chart name without version produces reference without tag",
			helmAccess: v1.Helm{
				HelmRepository: "oci://ghcr.io/charts",
				HelmChart:      "mychart",
			},
			expected: "charts/mychart",
		},
		{
			name: "version field takes precedence over version in chart name",
			helmAccess: v1.Helm{
				HelmRepository: "oci://ghcr.io/charts",
				HelmChart:      "mychart:1.0.0",
				Version:        "2.0.0",
			},
			expected: "charts/mychart:2.0.0",
		},
		{
			name: "nested repository path",
			helmAccess: v1.Helm{
				HelmRepository: "oci://ghcr.io/org/charts",
				HelmChart:      "mychart",
				Version:        "1.0.0",
			},
			expected: "org/charts/mychart:1.0.0",
		},
		{
			name: "empty HelmRepository still produces reference from chart name",
			helmAccess: v1.Helm{
				HelmRepository: "",
				HelmChart:      "mychart",
				Version:        "1.0.0",
			},
			expected: "mychart:1.0.0",
		},
		{
			name: "empty HelmChart returns error",
			helmAccess: v1.Helm{
				HelmRepository: "oci://ghcr.io/charts",
				HelmChart:      "",
				Version:        "1.0.0",
			},
			expectError: true,
			errContains: "chart name is required",
		},
		{
			name: "both empty returns error",
			helmAccess: v1.Helm{
				HelmRepository: "",
				HelmChart:      "",
			},
			expectError: true,
			errContains: "chart name is required",
		},
		{
			name: "trailing slash on repository is normalized",
			helmAccess: v1.Helm{
				HelmRepository: "oci://ghcr.io/charts/",
				HelmChart:      "mychart",
				Version:        "1.0.0",
			},
			expected: "charts/mychart:1.0.0",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			ref, err := imageReferenceFromHelmAccess(tt.helmAccess)
			if tt.expectError {
				require.Error(t, err)
				if tt.errContains != "" {
					assert.Contains(t, err.Error(), tt.errContains)
				}
			} else {
				require.NoError(t, err)
				assert.Equal(t, tt.expected, ref)
			}
		})
	}
}

func TestConvertHelmChartToOCI_KeepsRecordedDigest(t *testing.T) {
	created := time.Date(2026, 11, 30, 22, 15, 4, 0, time.UTC)
	now := time.Date(2026, 12, 1, 8, 0, 0, 0, time.UTC)
	createdLabel := descv2.Label{Name: v1.LabelOCICreated, Value: jsontext.Value(`"2026-11-30T22:15:04Z"`)}
	otherLabel := descv2.Label{Name: "other", Value: jsontext.Value(`"kept"`)}

	chartPath, err := filepath.Abs(filepath.Join("..", "testdata", "provenance", "mychart-0.1.0.tgz"))
	require.NoError(t, err)
	provPath := chartPath + ".prov"
	expected := func(t *testing.T, at time.Time) *descv2.Digest {
		t.Helper()
		r := require.New(t)
		chartBlob, err := filesystem.GetBlobFromOSPath(chartPath)
		r.NoError(err)
		provBlob, err := filesystem.GetBlobFromOSPath(provPath)
		r.NoError(err)
		// Name and version come from Chart.yaml, as the digest processor reads them.
		desc, err := oci.ManifestDescriptor(t.Context(), &internal.ChartData{
			Name: "mychart", Version: "0.1.0", ChartBlob: chartBlob, ProvBlob: provBlob,
		}, at, t.TempDir())
		r.NoError(err)
		return &descv2.Digest{HashAlgorithm: "SHA-256", NormalisationAlgorithm: "ociArtifactDigest/v1", Value: desc.Digest.Encoded()}
	}

	atCreated := expected(t, created)
	atNow := expected(t, now)
	otherValue := *atCreated
	otherValue.Value = "0000000000000000000000000000000000000000000000000000000000000000"

	tests := []struct {
		name        string
		helmChart   string
		digest      *descv2.Digest
		labels      []descv2.Label
		wantCreated string
		wantDigest  *descv2.Digest
		errContains []string
		errExcludes string
	}{
		{
			name:        "recorded digest and label are kept",
			helmChart:   "mychart:0.1.0",
			digest:      atCreated,
			labels:      []descv2.Label{createdLabel, otherLabel},
			wantCreated: "2026-11-30T22:15:04Z",
			wantDigest:  atCreated,
		},
		{
			name:        "access version spelled differently from Chart.yaml",
			helmChart:   "mychart:v0.1.0",
			digest:      atCreated,
			labels:      []descv2.Label{createdLabel},
			wantCreated: "2026-11-30T22:15:04Z",
			wantDigest:  atCreated,
		},
		{
			name:        "recorded digest with another value",
			helmChart:   "mychart:0.1.0",
			digest:      &otherValue,
			labels:      []descv2.Label{createdLabel},
			errContains: []string{"converted chart does not match the recorded digest of resource mychart", "expected SHA-256:0000"},
		},
		{
			name:        "recorded genericBlobDigest/v1 is replaced",
			helmChart:   "mychart:0.1.0",
			digest:      &descv2.Digest{HashAlgorithm: "SHA-256", NormalisationAlgorithm: "genericBlobDigest/v1", Value: "abc"},
			wantCreated: "2026-12-01T08:00:00Z",
			wantDigest:  atNow,
		},
		{
			name:        "recorded ociArtifactDigest/v1 without label",
			helmChart:   "mychart:0.1.0",
			digest:      atCreated,
			errContains: []string{v1.LabelOCICreated},
			errExcludes: "match",
		},
		{
			name:        "no digest and no label",
			helmChart:   "mychart:0.1.0",
			digest:      nil,
			labels:      []descv2.Label{otherLabel},
			wantCreated: "2026-12-01T08:00:00Z",
			wantDigest:  atNow,
		},
		{
			name:        "no digest with label",
			helmChart:   "mychart:0.1.0",
			digest:      nil,
			labels:      []descv2.Label{createdLabel},
			wantCreated: "2026-11-30T22:15:04Z",
			wantDigest:  atCreated,
		},
		{
			name:        "unparsable label",
			helmChart:   "mychart:0.1.0",
			digest:      nil,
			labels:      []descv2.Label{{Name: v1.LabelOCICreated, Value: jsontext.Value(`"yesterday"`)}},
			errContains: []string{v1.LabelOCICreated},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			r := require.New(t)
			outputDir := t.TempDir()
			inputLabels := append([]descv2.Label(nil), tt.labels...)

			transform := &ConvertHelmChartToOCI{Scheme: convertTestScheme(), now: func() time.Time { return now }}
			spec := convertSpec(t, chartPath, provPath, outputDir, tt.helmChart, copyDigest(tt.digest), tt.labels)

			result, err := transform.Transform(t.Context(), spec)
			if len(tt.errContains) > 0 {
				r.Error(err)
				for _, s := range tt.errContains {
					r.ErrorContains(err, s)
				}
				if tt.errExcludes != "" {
					r.NotContains(err.Error(), tt.errExcludes)
				}
				entries, err := os.ReadDir(outputDir)
				r.NoError(err)
				r.Empty(entries, "no output file is left behind on failure")
				return
			}
			r.NoError(err)

			output, ok := result.(*v1alpha1.ConvertHelmToOCI)
			r.True(ok)
			r.Equal(tt.wantDigest, output.Output.Resource.Digest)

			var got []descv2.Label
			for _, l := range output.Output.Resource.Labels {
				if l.Name == v1.LabelOCICreated {
					got = append(got, l)
				}
			}
			r.Len(got, 1)
			r.JSONEq(`"`+tt.wantCreated+`"`, string(got[0].Value))
			// A new digest signs the date; a kept digest keeps its label as it is.
			r.Equal(tt.digest == nil || tt.digest.NormalisationAlgorithm != "ociArtifactDigest/v1", got[0].Signing)
			for _, l := range inputLabels {
				if l.Name != v1.LabelOCICreated {
					r.Contains(output.Output.Resource.Labels, l)
				}
			}

			ociPath, err := filesystem.FilePathFromURI(output.Output.File.URI)
			r.NoError(err)
			manifest := readManifest(t, ociPath)
			r.Equal(tt.wantCreated, manifest.Annotations[ociImageSpecV1.AnnotationCreated])
		})
	}
}

// copyDigest keeps the table values apart from the resource the conversion may change.
func copyDigest(d *descv2.Digest) *descv2.Digest {
	if d == nil {
		return nil
	}
	c := *d
	return &c
}

func convertTestScheme() *runtime.Scheme {
	scheme := runtime.NewScheme()
	descv2.MustAddToScheme(scheme)
	filesystemaccess.MustAddToScheme(scheme)
	access.MustAddToScheme(scheme)
	scheme.MustRegisterWithAlias(&v1alpha1.ConvertHelmToOCI{}, v1alpha1.ConvertHelmToOCIV1alpha1)
	return scheme
}

func convertSpec(
	t *testing.T, chartPath, provPath, outputDir, helmChart string, digest *descv2.Digest, labels []descv2.Label,
) *v1alpha1.ConvertHelmToOCI {
	t.Helper()
	r := require.New(t)
	rawAccess := runtime.Raw{}
	r.NoError(access.Scheme.Convert(&v1.Helm{
		Type:           runtime.NewVersionedType(v1.LegacyType, v1.LegacyTypeVersion),
		HelmRepository: "https://example.com",
		HelmChart:      helmChart,
	}, &rawAccess))
	chartURI, err := filesystem.URIFromFilePath(chartPath)
	r.NoError(err)
	provURI, err := filesystem.URIFromFilePath(provPath)
	r.NoError(err)
	return &v1alpha1.ConvertHelmToOCI{
		Type: runtime.NewVersionedType(v1alpha1.ConvertHelmToOCIType, v1alpha1.Version),
		ID:   "convert",
		Spec: &v1alpha1.ConvertHelmToOCISpec{
			ChartFile: filev1alpha1.File{URI: chartURI},
			ProvFile:  &filev1alpha1.File{URI: provURI},
			Resource: &descv2.Resource{
				ElementMeta: descv2.ElementMeta{
					ObjectMeta: descv2.ObjectMeta{Name: "mychart", Version: "0.1.0", Labels: labels},
				},
				Type:   "helmChart",
				Access: &rawAccess,
				Digest: digest,
			},
			OutputPath: outputDir,
		},
	}
}

func readManifest(t *testing.T, ociPath string) ociImageSpecV1.Manifest {
	t.Helper()
	r := require.New(t)
	layoutBlob, err := filesystem.GetBlobFromOSPath(ociPath)
	r.NoError(err)
	store, err := ocitar.ReadOCILayout(t.Context(), layoutBlob)
	r.NoError(err)
	defer func() { r.NoError(store.Close()) }()
	r.Len(store.Index.Manifests, 1)
	manifestRaw, err := store.Fetch(t.Context(), store.Index.Manifests[0])
	r.NoError(err)
	defer func() { r.NoError(manifestRaw.Close()) }()
	var manifest ociImageSpecV1.Manifest
	r.NoError(json.UnmarshalRead(manifestRaw, &manifest))
	return manifest
}

// TestConvertHelmChartToOCI_DigestCoveredBySignature checks that the conversion does not
// replace or fill in a digest that a signature covers, and that it replaces an uncovered
// one with a warning.
func TestConvertHelmChartToOCI_DigestCoveredBySignature(t *testing.T) {
	const warning = "cannot keep the recorded digest and replaces it"
	now := time.Date(2026, 12, 1, 8, 0, 0, 0, time.UTC)
	chartPath, err := filepath.Abs(filepath.Join("..", "testdata", "provenance", "mychart-0.1.0.tgz"))
	require.NoError(t, err)
	provPath := chartPath + ".prov"
	generic := &descv2.Digest{
		HashAlgorithm:          "SHA-256",
		NormalisationAlgorithm: "genericBlobDigest/v1",
		Value:                  "0000000000000000000000000000000000000000000000000000000000000000",
	}

	convert := func(t *testing.T, digest *descv2.Digest, labels []descv2.Label, covered bool) (*v1alpha1.ConvertHelmToOCI, string, error) {
		t.Helper()
		var logs bytes.Buffer
		previous := slog.Default()
		slog.SetDefault(slog.New(slog.NewTextHandler(&logs, &slog.HandlerOptions{Level: slog.LevelWarn})))
		defer slog.SetDefault(previous)

		outputDir := t.TempDir()
		spec := convertSpec(t, chartPath, provPath, outputDir, "mychart:0.1.0", copyDigest(digest), labels)
		spec.Spec.DigestCoveredBySignature = covered
		transform := &ConvertHelmChartToOCI{Scheme: convertTestScheme(), now: func() time.Time { return now }}
		result, err := transform.Transform(t.Context(), spec)
		if err != nil {
			leftovers, globErr := filepath.Glob(filepath.Join(outputDir, "*"))
			require.NoError(t, globErr)
			require.Empty(t, leftovers, "a refused conversion must not leave a layout behind")
			return nil, logs.String(), err
		}
		return result.(*v1alpha1.ConvertHelmToOCI), logs.String(), nil
	}

	failing := []struct {
		name     string
		digest   *descv2.Digest
		recorded string
	}{
		{name: "another digest", digest: generic, recorded: "a genericBlobDigest/v1 digest"},
		{name: "no digest", recorded: "carries no digest"},
		{name: "an empty digest", digest: &descv2.Digest{}, recorded: "carries no digest"},
	}
	for _, tt := range failing {
		t.Run("covered, "+tt.name+" fails", func(t *testing.T) {
			r := require.New(t)
			_, logs, err := convert(t, tt.digest, nil, true)
			r.ErrorContains(err, `"mychart"`)
			r.ErrorContains(err, tt.recorded)
			r.ErrorContains(err, "covered by a signature")
			r.ErrorContains(err, "ociArtifactDigest/v1")
			r.ErrorContains(err, "--copy-resources")
			r.NotContains(logs, warning)
		})
	}

	t.Run("not covered, another digest is replaced with a warning", func(t *testing.T) {
		r := require.New(t)
		out, logs, err := convert(t, generic, nil, false)
		r.NoError(err)
		r.Equal("ociArtifactDigest/v1", out.Output.Resource.Digest.NormalisationAlgorithm)
		r.Contains(logs, warning)
		r.Contains(logs, "resource=mychart")
		r.Contains(logs, "normalisationAlgorithm=genericBlobDigest/v1")
	})

	t.Run("not covered, no digest is filled in without a warning", func(t *testing.T) {
		r := require.New(t)
		out, logs, err := convert(t, nil, nil, false)
		r.NoError(err)
		r.Equal("ociArtifactDigest/v1", out.Output.Resource.Digest.NormalisationAlgorithm)
		r.NotContains(logs, warning)
	})

	t.Run("covered, a digest of the manifest is kept", func(t *testing.T) {
		r := require.New(t)
		first, _, err := convert(t, nil, nil, false)
		r.NoError(err)
		recorded := first.Output.Resource.Digest

		out, logs, err := convert(t, recorded, first.Output.Resource.Labels, true)
		r.NoError(err)
		r.Equal(recorded, out.Output.Resource.Digest)
		r.NotContains(logs, warning)
	})
}
