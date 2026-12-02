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
// as an OCI artifact.
func manifestDigest(t *testing.T) string {
	t.Helper()
	dir := t.TempDir()
	chart := &helminternal.ChartData{Name: "mychart", Version: "0.1.0", ChartDir: dir}
	var err error
	chart.ChartBlob, err = filesystem.GetBlobFromOSPath(filepath.Join("..", "testdata", "provenance", "mychart-0.1.0.tgz"))
	require.NoError(t, err)
	chart.ProvBlob, err = filesystem.GetBlobFromOSPath(filepath.Join("..", "testdata", "provenance", "mychart-0.1.0.tgz.prov"))
	require.NoError(t, err)
	desc, err := oci.ManifestDescriptor(t.Context(), chart, dir)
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

func TestProcessResourceDigest_HTTP_OCIDigest(t *testing.T) {
	chartManifest := manifestDigest(t)
	tgz, err := os.ReadFile(filepath.Join("..", "testdata", "provenance", "mychart-0.1.0.tgz"))
	require.NoError(t, err)

	ociDigest := func(value string) *runtime.Digest {
		return &runtime.Digest{HashAlgorithm: hashAlgorithmSHA256, NormalisationAlgorithm: ociArtifactDigestV1, Value: value}
	}
	for _, tc := range []struct {
		name       string
		chart      string
		provStatus int
		digest     *runtime.Digest
		// wantDigest is the digest of the result; nil when the resource must come back unchanged.
		wantDigest *runtime.Digest
		wantErr    string
	}{
		{
			name:       "no digest records the manifest digest",
			chart:      "mychart:0.1.0",
			wantDigest: ociDigest(chartManifest),
		},
		{
			name:   "matching OCI digest",
			chart:  "mychart:0.1.0",
			digest: ociDigest(chartManifest),
		},
		{
			name:    "OCI digest with another value",
			chart:   "mychart:0.1.0",
			digest:  ociDigest(godigest.FromString("other").Encoded()),
			wantErr: "digest value mismatch",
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
			wantDigest: ociDigest(chartManifest),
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

			resource := helmResource(t, srv.URL, tc.chart)
			resource.Digest = tc.digest
			before := resource.DeepCopy()

			result, err := p.ProcessResourceDigest(t.Context(), resource, nil)
			if tc.wantErr != "" {
				r.ErrorContains(err, tc.wantErr)
				r.Nil(result)
				return
			}
			r.NoError(err)
			r.Equal(before, resource, "the input resource must not be mutated")

			if tc.wantDigest == nil {
				r.Equal(before, result)
				return
			}
			r.Equal(tc.wantDigest, result.Digest)
			r.Equal(before.Labels, result.Labels, "the digest adds no label")

			pinned := helmv1.Helm{}
			r.NoError(access.Scheme.Convert(result.Access, &pinned))
			r.Equal("0.1.0", pinned.GetVersion())
		})
	}
}

// A protected repository answers 401 to a request without auth, not 404. If the strict
// .prov request went out without credentials, every chart of such a repository would fail.
func TestProcessResourceDigest_HTTP_OCIDigestWithCredentials(t *testing.T) {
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
		return NewDigestProcessor(t.TempDir(), WithHTTPConfig(&httpv1alpha1.Config{
			ProtocolConfig: httpv1alpha1.ProtocolConfig{PlainHTTP: new(true)},
			Retry:          &httpv1alpha1.RetryConfig{MaxRetries: new(-1)},
		}))
	}

	t.Run("every request carries the credentials", func(t *testing.T) {
		r := require.New(t)
		srv, authed := protectedRepository(t)

		result, err := newProcessor(t).ProcessResourceDigest(t.Context(), helmResource(t, srv.URL, "mychart:0.1.0"), creds)
		r.NoError(err)
		r.Equal(&runtime.Digest{HashAlgorithm: hashAlgorithmSHA256, NormalisationAlgorithm: ociArtifactDigestV1, Value: manifestDigest(t)}, result.Digest)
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
// A chart without a recorded digest must get the same digest on every call.
func TestProcessResourceDigest_HTTP_OCIDigestIsStable(t *testing.T) {
	r := require.New(t)
	srv := chartRepository(t, http.StatusOK)
	resource := helmResource(t, srv.URL, "mychart:0.1.0")
	newProcessor := func() *DigestProcessor {
		return NewDigestProcessor(t.TempDir(), WithHTTPConfig(&httpv1alpha1.Config{
			ProtocolConfig: httpv1alpha1.ProtocolConfig{PlainHTTP: new(true)},
		}))
	}

	first, err := newProcessor().ProcessResourceDigest(t.Context(), resource, nil)
	r.NoError(err)
	second, err := newProcessor().ProcessResourceDigest(t.Context(), resource, nil)
	r.NoError(err)

	r.Equal(first, second)
	r.Nil(resource.Digest, "the input resource must not be mutated")
}
