package digest

import (
	"encoding/json/jsontext"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"sync"
	"testing"
	"time"

	godigest "github.com/opencontainers/go-digest"
	"github.com/stretchr/testify/require"

	"ocm.software/open-component-model/bindings/go/blob/filesystem"
	"ocm.software/open-component-model/bindings/go/descriptor/runtime"
	helminternal "ocm.software/open-component-model/bindings/go/helm/internal"
	"ocm.software/open-component-model/bindings/go/helm/internal/oci"
	"ocm.software/open-component-model/bindings/go/helm/spec/access"
	helmv1 "ocm.software/open-component-model/bindings/go/helm/spec/access/v1"
	httpv1alpha1 "ocm.software/open-component-model/bindings/go/http/spec/config/v1alpha1"
	ocmruntime "ocm.software/open-component-model/bindings/go/runtime"
)

func TestResourceDigestNormalization(t *testing.T) {
	resolved := godigest.FromString("helm manifest")
	for _, test := range []struct {
		name          string
		normalization string
		existing      *runtime.Digest
		want          runtime.Digest
		wantError     string
	}{
		{
			name:          "new OCI chart",
			normalization: "ociArtifactDigest/v1",
			want:          runtime.Digest{HashAlgorithm: "SHA-256", NormalisationAlgorithm: "ociArtifactDigest/v1", Value: resolved.Encoded()},
		},
		{
			name:          "new HTTP chart",
			normalization: "ociArtifactDigest/v1",
			existing:      &runtime.Digest{},
			want:          runtime.Digest{HashAlgorithm: "SHA-256", NormalisationAlgorithm: "ociArtifactDigest/v1", Value: resolved.Encoded()},
		},
		{
			name:          "existing OCI chart",
			normalization: "ociArtifactDigest/v1",
			existing:      &runtime.Digest{HashAlgorithm: "SHA-256", NormalisationAlgorithm: "ociArtifactDigest/v1", Value: resolved.Encoded()},
		},
		{
			name:          "historical OCI chart",
			normalization: "ociArtifactDigest/v1",
			existing:      &runtime.Digest{HashAlgorithm: "SHA-256", NormalisationAlgorithm: "genericBlobDigest/v1", Value: resolved.Encoded()},
		},
		{
			name:          "partial historical OCI chart",
			normalization: "ociArtifactDigest/v1",
			existing:      &runtime.Digest{NormalisationAlgorithm: "genericBlobDigest/v1", Value: resolved.Encoded()},
			want:          runtime.Digest{HashAlgorithm: "SHA-256", NormalisationAlgorithm: "ociArtifactDigest/v1", Value: resolved.Encoded()},
		},
		{
			name:          "partial OCI hash spelling",
			normalization: "ociArtifactDigest/v1",
			existing:      &runtime.Digest{HashAlgorithm: "sha256", Value: resolved.Encoded()},
			want:          runtime.Digest{HashAlgorithm: "SHA-256", NormalisationAlgorithm: "ociArtifactDigest/v1", Value: resolved.Encoded()},
		},
		{
			name:          "wrong OCI normalization",
			normalization: "ociArtifactDigest/v1",
			existing:      &runtime.Digest{HashAlgorithm: "SHA-256", NormalisationAlgorithm: "jsonNormalisation/v1", Value: resolved.Encoded()},
			wantError:     "normalisation algorithm mismatch",
		},
		{
			name:          "partial OCI chart with wrong value",
			normalization: "ociArtifactDigest/v1",
			existing:      &runtime.Digest{HashAlgorithm: "SHA-256", Value: godigest.FromString("other manifest").Encoded()},
			wantError:     "digest value mismatch",
		},
		{
			name:          "wrong HTTP normalization",
			normalization: "genericBlobDigest/v1",
			existing:      &runtime.Digest{HashAlgorithm: "SHA-256", NormalisationAlgorithm: "ociArtifactDigest/v1", Value: resolved.Encoded()},
			wantError:     "normalisation algorithm mismatch",
		},
	} {
		t.Run(test.name, func(t *testing.T) {
			r := require.New(t)
			if test.existing == nil {
				var got runtime.Digest
				r.NoError(applyDigest(&got, resolved, test.normalization))
				r.Equal(test.want, got)
				return
			}
			before := *test.existing
			err := verifyDigest(test.existing, resolved, test.normalization)
			if test.wantError != "" {
				r.ErrorContains(err, test.wantError)
			} else {
				r.NoError(err)
			}
			if test.want.HashAlgorithm != "" {
				r.Equal(test.want, *test.existing)
			} else {
				r.Equal(before, *test.existing)
			}
		})
	}
}

// chartRepository serves the chart of testdata/provenance as version 0.1.0 of an HTTP
// repository. provStatus is the status the .prov request gets; 200 serves the file.
func chartRepository(t *testing.T, provStatus int) *httptest.Server {
	t.Helper()
	srv := httptest.NewServer(chartHandler(t, provStatus))
	t.Cleanup(srv.Close)
	return srv
}

// chartHandler serves the paths of chartRepository.
func chartHandler(t *testing.T, provStatus int) http.Handler {
	t.Helper()
	tgz, err := os.ReadFile(filepath.Join("..", "testdata", "provenance", "mychart-0.1.0.tgz"))
	require.NoError(t, err)
	prov, err := os.ReadFile(filepath.Join("..", "testdata", "provenance", "mychart-0.1.0.tgz.prov"))
	require.NoError(t, err)
	return http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		switch req.URL.Path {
		case "/index.yaml":
			_, _ = fmt.Fprint(w, "apiVersion: v1\nentries:\n  mychart:\n    - urls: [mychart-0.1.0.tgz]\n      name: mychart\n      version: 0.1.0\n      apiVersion: v2\n")
		case "/mychart-0.1.0.tgz":
			_, _ = w.Write(tgz)
		case "/mychart-0.1.0.tgz.prov":
			if provStatus != http.StatusOK {
				w.WriteHeader(provStatus)
				return
			}
			_, _ = w.Write(prov)
		default:
			http.NotFound(w, req)
		}
	})
}

// manifestDigest is the manifest digest of the testdata/provenance chart and its .prov
// as an OCI artifact created at created.
func manifestDigest(t *testing.T, created time.Time) string {
	t.Helper()
	dir := t.TempDir()
	chart := &helminternal.ChartData{Name: "mychart", Version: "0.1.0", ChartDir: dir}
	var err error
	chart.ChartBlob, err = filesystem.GetBlobFromOSPath(filepath.Join("..", "testdata", "provenance", "mychart-0.1.0.tgz"))
	require.NoError(t, err)
	chart.ProvBlob, err = filesystem.GetBlobFromOSPath(filepath.Join("..", "testdata", "provenance", "mychart-0.1.0.tgz.prov"))
	require.NoError(t, err)
	desc, err := oci.ManifestDescriptor(t.Context(), chart, created, dir)
	require.NoError(t, err)
	return desc.Digest.Encoded()
}

func helmResource(t *testing.T, repository, chart string) *runtime.Resource {
	t.Helper()
	r := &runtime.Resource{}
	r.Name = "mychart"
	r.Version = "0.1.0"
	r.Type = "helmChart"
	r.Access = &helmv1.Helm{
		Type:           ocmruntime.NewVersionedType(helmv1.LegacyType, helmv1.LegacyTypeVersion),
		HelmRepository: repository,
		HelmChart:      chart,
	}
	r.Labels = []runtime.Label{{Name: "other", Value: jsontext.Value(`"kept"`)}}
	return r
}

func createdLabels(labels []runtime.Label) []runtime.Label {
	var found []runtime.Label
	for _, l := range labels {
		if l.Name == helmv1.LabelOCICreated {
			found = append(found, l)
		}
	}
	return found
}

func TestProcessResourceDigest_HTTP_OCIDigest(t *testing.T) {
	now := time.Date(2026, 11, 30, 22, 15, 4, 0, time.UTC)
	preset := time.Date(2020, 1, 2, 3, 4, 5, 0, time.UTC)
	nowDigest := manifestDigest(t, now)
	presetDigest := manifestDigest(t, preset)
	tgz, err := os.ReadFile(filepath.Join("..", "testdata", "provenance", "mychart-0.1.0.tgz"))
	require.NoError(t, err)

	ociDigest := func(value string) *runtime.Digest {
		return &runtime.Digest{HashAlgorithm: hashAlgorithmSHA256, NormalisationAlgorithm: ociArtifactDigestV1, Value: value}
	}
	createdLabel := func(value string) runtime.Label {
		return runtime.Label{Name: helmv1.LabelOCICreated, Value: jsontext.Value(value)}
	}

	for _, tc := range []struct {
		name       string
		chart      string
		provStatus int
		digest     *runtime.Digest
		label      *runtime.Label
		// wantDigest is the digest of the result; nil when the resource must come back unchanged.
		wantDigest *runtime.Digest
		wantLabel  string
		wantErr    string
		notErr     string
	}{
		{
			name:       "no digest records the manifest digest and the date",
			chart:      "mychart:0.1.0",
			wantDigest: ociDigest(nowDigest),
			wantLabel:  `"2026-11-30T22:15:04Z"`,
		},
		{
			name:       "no digest with a preset date builds the manifest with that date",
			chart:      "mychart:0.1.0",
			label:      new(createdLabel(`"2020-01-02T03:04:05Z"`)),
			wantDigest: ociDigest(presetDigest),
			wantLabel:  `"2020-01-02T03:04:05Z"`,
		},
		{
			name:    "no digest with an unparsable date",
			chart:   "mychart:0.1.0",
			label:   new(createdLabel(`"yesterday"`)),
			wantErr: helmv1.LabelOCICreated,
		},
		{
			name:   "matching OCI digest with its date",
			chart:  "mychart:0.1.0",
			digest: ociDigest(presetDigest),
			label:  new(createdLabel(`"2020-01-02T03:04:05Z"`)),
		},
		{
			name:    "OCI digest with another value",
			chart:   "mychart:0.1.0",
			digest:  ociDigest(nowDigest),
			label:   new(createdLabel(`"2020-01-02T03:04:05Z"`)),
			wantErr: "digest value mismatch",
		},
		{
			name:    "OCI digest without its date",
			chart:   "mychart:0.1.0",
			digest:  ociDigest(presetDigest),
			wantErr: helmv1.LabelOCICreated,
			notErr:  "mismatch",
		},
		{
			name:   "generic blob digest of the chart is verified as before",
			chart:  "mychart:0.1.0",
			digest: &runtime.Digest{HashAlgorithm: hashAlgorithmSHA256, NormalisationAlgorithm: genericBlobDigestV1, Value: godigest.FromBytes(tgz).Encoded()},
		},
		{
			name:       "provenance file that cannot be fetched",
			chart:      "mychart:0.1.0",
			provStatus: http.StatusInternalServerError,
			wantErr:    ".prov",
		},
		{
			name:       "unversioned access is pinned",
			chart:      "mychart",
			wantDigest: ociDigest(nowDigest),
			wantLabel:  `"2026-11-30T22:15:04Z"`,
		},
		{
			name:    "unversioned access to a chart missing from the index",
			chart:   "missing",
			wantErr: `chart "missing" not found in repository index`,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r := require.New(t)
			provStatus := tc.provStatus
			if provStatus == 0 {
				provStatus = http.StatusOK
			}
			srv := chartRepository(t, provStatus)
			// Retries are off: the client would retry the .prov answer 500 with backoff.
			p := NewDigestProcessor(t.TempDir(), WithHTTPConfig(&httpv1alpha1.Config{
				ProtocolConfig: httpv1alpha1.ProtocolConfig{PlainHTTP: new(true)},
				Retry:          &httpv1alpha1.RetryConfig{MaxRetries: new(-1)},
			}))
			p.now = func() time.Time { return now.Add(500 * time.Millisecond) }

			resource := helmResource(t, srv.URL, tc.chart)
			resource.Digest = tc.digest
			if tc.label != nil {
				resource.Labels = append(resource.Labels, *tc.label)
			}
			before := resource.DeepCopy()

			result, err := p.ProcessResourceDigest(t.Context(), resource, nil)
			if tc.wantErr != "" {
				r.ErrorContains(err, tc.wantErr)
				r.Nil(result)
				if tc.notErr != "" {
					r.NotContains(err.Error(), tc.notErr)
				}
				return
			}
			r.NoError(err)
			r.Equal(before, resource, "the input resource must not be mutated")

			if tc.wantDigest == nil {
				r.Equal(before, result)
				return
			}
			r.Equal(tc.wantDigest, result.Digest)
			labels := createdLabels(result.Labels)
			r.Len(labels, 1)
			r.JSONEq(tc.wantLabel, string(labels[0].Value))
			r.True(labels[0].Signing, "the date is signed with the digest it belongs to")
			r.Contains(result.Labels, runtime.Label{Name: "other", Value: jsontext.Value(`"kept"`)})

			pinned := helmv1.Helm{}
			r.NoError(access.Scheme.Convert(result.Access, &pinned))
			r.Equal("0.1.0", pinned.GetVersion())
		})
	}
}

// A protected repository answers 401 to a request without auth, not 404. If the strict
// .prov request went out without credentials, every chart of such a repository would fail.
func TestProcessResourceDigest_HTTP_OCIDigestWithCredentials(t *testing.T) {
	now := time.Date(2026, 11, 30, 22, 15, 4, 0, time.UTC)
	creds := &ocmruntime.Raw{
		Type: ocmruntime.NewVersionedType("HelmHTTPCredentials", "v1"),
		Data: []byte(`{"type":"HelmHTTPCredentials/v1","username":"user","password":"secret"}`),
	}

	// protectedRepository records the paths that arrived with the right basic auth.
	protectedRepository := func(t *testing.T) (*httptest.Server, func() []string) {
		t.Helper()
		var mu sync.Mutex
		var authed []string
		next := chartHandler(t, http.StatusOK)
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
			if user, pass, ok := req.BasicAuth(); !ok || user != "user" || pass != "secret" {
				w.WriteHeader(http.StatusUnauthorized)
				return
			}
			mu.Lock()
			authed = append(authed, req.URL.Path)
			mu.Unlock()
			next.ServeHTTP(w, req)
		}))
		t.Cleanup(srv.Close)
		return srv, func() []string {
			mu.Lock()
			defer mu.Unlock()
			return slices.Clone(authed)
		}
	}
	newProcessor := func(t *testing.T) *DigestProcessor {
		t.Helper()
		p := NewDigestProcessor(t.TempDir(), WithHTTPConfig(&httpv1alpha1.Config{
			ProtocolConfig: httpv1alpha1.ProtocolConfig{PlainHTTP: new(true)},
			Retry:          &httpv1alpha1.RetryConfig{MaxRetries: new(-1)},
		}))
		p.now = func() time.Time { return now }
		return p
	}

	t.Run("every request carries the credentials", func(t *testing.T) {
		r := require.New(t)
		srv, authed := protectedRepository(t)

		result, err := newProcessor(t).ProcessResourceDigest(t.Context(), helmResource(t, srv.URL, "mychart:0.1.0"), creds)
		r.NoError(err)
		r.Equal(&runtime.Digest{HashAlgorithm: hashAlgorithmSHA256, NormalisationAlgorithm: ociArtifactDigestV1, Value: manifestDigest(t, now)}, result.Digest)
		r.Subset(authed(), []string{"/index.yaml", "/mychart-0.1.0.tgz", "/mychart-0.1.0.tgz.prov"})
	})

	t.Run("no credentials fail", func(t *testing.T) {
		r := require.New(t)
		srv, authed := protectedRepository(t)

		_, err := newProcessor(t).ProcessResourceDigest(t.Context(), helmResource(t, srv.URL, "mychart:0.1.0"), nil)
		r.Error(err)
		r.Empty(authed())
	})
}

// The controller verifies resources of existing component versions on every reconcile.
// A chart without a recorded digest must get the same digest each time.
func TestProcessResourceDigest_HTTP_VerifyOnly(t *testing.T) {
	tgz, err := os.ReadFile(filepath.Join("..", "testdata", "provenance", "mychart-0.1.0.tgz"))
	require.NoError(t, err)
	preset := time.Date(2020, 1, 2, 3, 4, 5, 0, time.UTC)

	newProcessor := func(t *testing.T, now time.Time) *DigestProcessor {
		t.Helper()
		p := NewDigestProcessor(t.TempDir(), WithVerifyOnly(), WithHTTPConfig(&httpv1alpha1.Config{
			ProtocolConfig: httpv1alpha1.ProtocolConfig{PlainHTTP: new(true)},
		}))
		p.now = func() time.Time { return now }
		return p
	}

	t.Run("no digest gets the chart digest on every call", func(t *testing.T) {
		r := require.New(t)
		srv := chartRepository(t, http.StatusOK)
		resource := helmResource(t, srv.URL, "mychart:0.1.0")
		start := time.Date(2026, 12, 1, 10, 0, 0, 0, time.UTC)

		first, err := newProcessor(t, start).ProcessResourceDigest(t.Context(), resource, nil)
		r.NoError(err)
		second, err := newProcessor(t, start.Add(2*time.Second)).ProcessResourceDigest(t.Context(), resource, nil)
		r.NoError(err)

		want := &runtime.Digest{HashAlgorithm: hashAlgorithmSHA256, NormalisationAlgorithm: genericBlobDigestV1, Value: godigest.FromBytes(tgz).Encoded()}
		r.Equal(want, first.Digest)
		r.Equal(first, second)
		r.Empty(createdLabels(first.Labels))
		r.Nil(resource.Digest, "the input resource must not be mutated")
	})

	t.Run("recorded OCI digest is still verified", func(t *testing.T) {
		r := require.New(t)
		srv := chartRepository(t, http.StatusOK)
		resource := helmResource(t, srv.URL, "mychart:0.1.0")
		resource.Labels = append(resource.Labels, runtime.Label{Name: helmv1.LabelOCICreated, Value: jsontext.Value(`"2020-01-02T03:04:05Z"`)})
		resource.Digest = &runtime.Digest{HashAlgorithm: hashAlgorithmSHA256, NormalisationAlgorithm: ociArtifactDigestV1, Value: manifestDigest(t, preset)}

		result, err := newProcessor(t, time.Now()).ProcessResourceDigest(t.Context(), resource, nil)
		r.NoError(err)
		r.Equal(resource, result)

		resource.Digest.Value = manifestDigest(t, preset.Add(time.Second))
		_, err = newProcessor(t, time.Now()).ProcessResourceDigest(t.Context(), resource, nil)
		r.ErrorContains(err, "digest value mismatch")
	})
}
