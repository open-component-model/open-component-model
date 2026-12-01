package transformation_test

import (
	"context"
	"encoding/json/v2"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"testing"

	godigest "github.com/opencontainers/go-digest"
	"github.com/opencontainers/image-spec/specs-go"
	ociImageSpecV1 "github.com/opencontainers/image-spec/specs-go/v1"
	"github.com/oras-project/oras-go/v3/content"
	"github.com/stretchr/testify/require"
	"helm.sh/helm/v4/pkg/registry"

	"ocm.software/open-component-model/bindings/go/blob/filesystem"
	"ocm.software/open-component-model/bindings/go/credentials"
	credv1 "ocm.software/open-component-model/bindings/go/credentials/spec/config/v1"
	v2 "ocm.software/open-component-model/bindings/go/descriptor/v2"
	"ocm.software/open-component-model/bindings/go/helm/spec/access"
	v1 "ocm.software/open-component-model/bindings/go/helm/spec/access/v1"
	"ocm.software/open-component-model/bindings/go/helm/transformation"
	"ocm.software/open-component-model/bindings/go/helm/transformation/spec/v1alpha1"
	ociaccess "ocm.software/open-component-model/bindings/go/oci/spec/access"
	ociv1 "ocm.software/open-component-model/bindings/go/oci/spec/access/v1"
	"ocm.software/open-component-model/bindings/go/oci/spec/layout"
	"ocm.software/open-component-model/bindings/go/oci/tar"
	"ocm.software/open-component-model/bindings/go/runtime"
)

const (
	registryUser     = "ocm"
	registryPassword = "secret"
)

// chartRegistry is a read-only OCI distribution endpoint serving one helm chart. With a
// user it answers every request without the matching basic auth with 401.
type chartRegistry struct {
	*httptest.Server
	manifest godigest.Digest
	blobs    map[string][]byte
	// manifests maps a tag or a digest to the manifest served for it.
	manifests map[string][]byte
}

// newOCIChartRegistry serves tgz (and prov, if non-nil) as the helm chart repo:tag. The config
// names the chart mychart 0.1.0, as Chart.yaml of the testdata chart does. A manifest
// annotation makes the manifest one that a conversion of the chart could not rebuild.
func newOCIChartRegistry(t *testing.T, repo, tag string, tgz, prov []byte, user string) *chartRegistry {
	t.Helper()
	config := []byte(`{"name":"mychart","version":"0.1.0","apiVersion":"v2"}`)
	layers := []ociImageSpecV1.Descriptor{{MediaType: registry.ChartLayerMediaType, Digest: godigest.FromBytes(tgz), Size: int64(len(tgz))}}
	blobs := map[string][]byte{godigest.FromBytes(config).String(): config, godigest.FromBytes(tgz).String(): tgz}
	if prov != nil {
		layers = append(layers, ociImageSpecV1.Descriptor{MediaType: registry.ProvLayerMediaType, Digest: godigest.FromBytes(prov), Size: int64(len(prov))})
		blobs[godigest.FromBytes(prov).String()] = prov
	}
	manifest, err := json.Marshal(ociImageSpecV1.Manifest{
		Versioned:   specs.Versioned{SchemaVersion: 2},
		MediaType:   ociImageSpecV1.MediaTypeImageManifest,
		Config:      ociImageSpecV1.Descriptor{MediaType: registry.ConfigMediaType, Digest: godigest.FromBytes(config), Size: int64(len(config))},
		Layers:      layers,
		Annotations: map[string]string{"org.opencontainers.image.created": "2020-01-01T00:00:00Z", "pushed.by": "helm"},
	}, runtime.JSONOptions)
	require.NoError(t, err)
	manifestDigest := godigest.FromBytes(manifest)
	reg := &chartRegistry{manifest: manifestDigest, blobs: blobs, manifests: map[string][]byte{tag: manifest, manifestDigest.String(): manifest}}

	reg.Server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		if u, p, ok := req.BasicAuth(); user != "" && (!ok || u != user || p != registryPassword) {
			w.Header().Set("WWW-Authenticate", `Basic realm="test"`)
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		if req.URL.Path == "/v2/" {
			w.WriteHeader(http.StatusOK)
			return
		}
		rest, ok := strings.CutPrefix(req.URL.Path, "/v2/"+repo+"/")
		if !ok {
			http.NotFound(w, req)
			return
		}
		var data []byte
		mediaType := "application/octet-stream"
		if ref, isManifest := strings.CutPrefix(rest, "manifests/"); isManifest {
			data, mediaType = reg.manifests[ref], ociImageSpecV1.MediaTypeImageManifest
		} else if ref, isBlob := strings.CutPrefix(rest, "blobs/"); isBlob {
			data = blobs[ref]
		}
		if data == nil {
			http.NotFound(w, req)
			return
		}
		w.Header().Set("Content-Type", mediaType)
		w.Header().Set("Docker-Content-Digest", godigest.FromBytes(data).String())
		w.Header().Set("Content-Length", strconv.Itoa(len(data)))
		if req.Method == http.MethodHead {
			return
		}
		_, _ = w.Write(data)
	}))
	t.Cleanup(reg.Close)
	return reg
}

func (c *chartRegistry) host() string {
	return strings.TrimPrefix(c.URL, "http://")
}

// recordingResolver records the identities it is asked for and answers only for want.
// With err set, it fails every lookup with err.
type recordingResolver struct {
	mu        sync.Mutex
	asked     []runtime.Identity
	want      runtime.Identity
	resolveTo runtime.Typed
	err       error
}

func (r *recordingResolver) Resolve(_ context.Context, identity runtime.Identity) (runtime.Typed, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.asked = append(r.asked, identity)
	if r.err != nil {
		return nil, r.err
	}
	if r.want != nil && identity.Equal(r.want) {
		return r.resolveTo, nil
	}
	return nil, credentials.ErrNotFound
}

func ociArtifactScheme() *runtime.Scheme {
	scheme := runtime.NewScheme()
	v2.MustAddToScheme(scheme)
	access.MustAddToScheme(scheme)
	scheme.MustRegisterWithAlias(&v1alpha1.GetHelmChartOCIArtifact{}, v1alpha1.GetHelmChartOCIArtifactV1alpha1)
	return scheme
}

func helmOCIResource(t *testing.T, helmRepository, helmChart string, digest *v2.Digest) *v2.Resource {
	t.Helper()
	data, err := json.Marshal(map[string]string{"helmRepository": helmRepository, "helmChart": helmChart}, runtime.JSONOptions)
	require.NoError(t, err)
	return &v2.Resource{
		ElementMeta: v2.ElementMeta{
			ObjectMeta: v2.ObjectMeta{
				Name:    "mychart",
				Version: "0.1.0",
				Labels:  []v2.Label{{Name: "keep.me", Value: []byte(`"yes"`)}},
			},
		},
		Type:     "helmChart",
		Relation: v2.ExternalRelation,
		Access:   &runtime.Raw{Type: runtime.NewVersionedType(v1.LegacyType, v1.LegacyTypeVersion), Data: data},
		Digest:   digest,
	}
}

func ociDigestOf(d godigest.Digest) *v2.Digest {
	return &v2.Digest{HashAlgorithm: "SHA-256", NormalisationAlgorithm: "ociArtifactDigest/v1", Value: d.Encoded()}
}

func TestGetHelmChartOCIArtifact_Transform(t *testing.T) {
	tgz, err := os.ReadFile(filepath.Join("..", "testdata", "provenance", "mychart-0.1.0.tgz"))
	require.NoError(t, err)
	prov, err := os.ReadFile(filepath.Join("..", "testdata", "provenance", "mychart-0.1.0.tgz.prov"))
	require.NoError(t, err)

	tests := []struct {
		name string
		// tag is the registry tag of the chart and the version of the access; "" is 0.1.0.
		tag  string
		prov []byte
		// digest returns the recorded digest of the resource; nil records none.
		digest func(reg *chartRegistry) *v2.Digest
		// repository returns the helm repository of the access; nil is the oci:// test registry.
		repository func(reg *chartRegistry) string
		// resolver is the credential provider; nil configures none.
		resolver credentials.Resolver
		wantErr  string
	}{
		{name: "without a recorded digest the manifest digest is recorded"},
		{name: "a .prov layer is kept", prov: prov},
		{name: "a tag spelled differently from Chart.yaml is named from Chart.yaml", tag: "v0.1.0"},
		{name: "a recorded digest is kept", digest: func(reg *chartRegistry) *v2.Digest { return ociDigestOf(reg.manifest) }},
		{
			// The copy itself would write SHA-256 and lowercase hex, so only a kept digest matches.
			name: "a recorded digest in another spelling is kept as written",
			digest: func(reg *chartRegistry) *v2.Digest {
				return &v2.Digest{HashAlgorithm: "sha256", NormalisationAlgorithm: "ociArtifactDigest/v1", Value: strings.ToUpper(reg.manifest.Encoded())}
			},
		},
		{
			name:    "a recorded digest the registry does not serve fails",
			digest:  func(*chartRegistry) *v2.Digest { return ociDigestOf(godigest.FromString("other")) },
			wantErr: "error resolving OCI chart reference",
		},
		{
			name: "a registry that serves another manifest for the recorded digest fails",
			digest: func(reg *chartRegistry) *v2.Digest {
				other := godigest.FromString("other")
				reg.manifests[other.String()] = reg.manifests["0.1.0"]
				return ociDigestOf(other)
			},
			wantErr: "digest mismatch",
		},
		{
			name: "a recorded generic blob digest is not replaced",
			digest: func(*chartRegistry) *v2.Digest {
				return &v2.Digest{HashAlgorithm: "SHA-256", NormalisationAlgorithm: "genericBlobDigest/v1", Value: godigest.FromBytes(tgz).Encoded()}
			},
			wantErr: "genericBlobDigest/v1",
		},
		{
			name:       "a helm repository that is not oci:// fails",
			repository: func(reg *chartRegistry) string { return "https://" + reg.host() + "/acme/charts" },
			wantErr:    "is not an oci:// repository",
		},
		{
			name: "a recorded digest with an unknown hash algorithm fails",
			digest: func(reg *chartRegistry) *v2.Digest {
				return &v2.Digest{HashAlgorithm: "MD5", NormalisationAlgorithm: "ociArtifactDigest/v1", Value: reg.manifest.Encoded()}
			},
			wantErr: "MD5",
		},
		{
			name: "a recorded digest with an invalid value fails",
			digest: func(*chartRegistry) *v2.Digest {
				return &v2.Digest{HashAlgorithm: "SHA-256", NormalisationAlgorithm: "ociArtifactDigest/v1", Value: "zz"}
			},
			wantErr: "invalid ociArtifactDigest/v1 digest",
		},
		{
			// A public chart copied while a credential graph is configured: the graph has no
			// entry for the registry, so the copy goes out without credentials.
			name:     "a credential lookup that finds nothing copies anonymously",
			resolver: &recordingResolver{},
		},
		{
			name:     "a failed credential lookup fails",
			resolver: &recordingResolver{err: errors.New("boom")},
			wantErr:  "boom",
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			r := require.New(t)
			tag := tt.tag
			if tag == "" {
				tag = "0.1.0"
			}
			reg := newOCIChartRegistry(t, "acme/charts/mychart", tag, tgz, tt.prov, "")
			var recorded *v2.Digest
			if tt.digest != nil {
				recorded = tt.digest(reg)
			}
			repository := "oci://" + reg.host() + "/acme/charts"
			if tt.repository != nil {
				repository = tt.repository(reg)
			}
			tempDir := t.TempDir()
			transform := &transformation.GetHelmChartOCIArtifact{
				Scheme:             ociArtifactScheme(),
				CredentialProvider: tt.resolver,
				HTTPConfig:         plainHTTPConfig(),
				TempDir:            tempDir,
			}

			result, err := transform.Transform(t.Context(), &v1alpha1.GetHelmChartOCIArtifact{
				Type: v1alpha1.GetHelmChartOCIArtifactV1alpha1,
				ID:   "get",
				Spec: &v1alpha1.GetHelmChartOCIArtifactSpec{
					Resource: helmOCIResource(t, repository, "mychart:"+tag, recorded),
				},
			})
			if tt.wantErr != "" {
				r.ErrorContains(err, tt.wantErr)
				entries, err := os.ReadDir(tempDir)
				r.NoError(err)
				r.Empty(entries, "a failed copy leaves no layout behind")
				return
			}
			r.NoError(err)
			if resolver, ok := tt.resolver.(*recordingResolver); ok {
				r.Len(resolver.asked, 1, "the credentials of the helm repository are looked up once")
			}
			out := result.(*v1alpha1.GetHelmChartOCIArtifact).Output
			r.NotNil(out)

			// The resource has the shape a converted chart has. A recorded digest is kept byte
			// for byte, as a signature may cover it; otherwise the manifest digest is recorded.
			r.Equal(access.HelmRepositoryType, out.Resource.Type)
			wantDigest := recorded
			if wantDigest == nil {
				wantDigest = ociDigestOf(reg.manifest)
			}
			r.Equal(wantDigest, out.Resource.Digest)
			r.Equal([]v2.Label{{Name: "keep.me", Value: []byte(`"yes"`)}}, out.Resource.Labels, "labels are kept, no label is added")
			var image ociv1.OCIImage
			r.NoError(ociaccess.Scheme.Convert(out.Resource.Access, &image))
			r.Equal("acme/charts/mychart:0.1.0", image.ImageReference)

			// The layout holds the source manifest and all its blobs byte for byte.
			r.Equal(layout.MediaTypeOCIImageLayoutTarGzipV1, out.File.MediaType)
			blob, err := filesystem.GetBlobFromOSPath(filePath(t, out.File.URI))
			r.NoError(err)
			store, err := tar.ReadOCILayout(t.Context(), blob)
			r.NoError(err)
			t.Cleanup(func() { _ = store.Close() })
			roots := store.MainArtifacts(t.Context())
			r.Len(roots, 1)
			r.Equal(reg.manifest, roots[0].Digest)
			tagged, err := store.Resolve(t.Context(), "0.1.0")
			r.NoError(err)
			r.Equal(reg.manifest, tagged.Digest)
			for d, want := range reg.blobs {
				got, err := content.FetchAll(t.Context(), store, ociImageSpecV1.Descriptor{Digest: godigest.Digest(d), Size: int64(len(want))})
				r.NoError(err, "blob %s is in the layout", d)
				r.Equal(want, got)
			}
		})
	}
}

// TestGetHelmChartOCIArtifact_CredentialsOfTheHelmRepository checks that the copy asks for the
// credentials of the helm repository, with its path, so a path-scoped entry keeps matching.
// An access token without a password goes out as the basic-auth password, as in the helm
// chart download, since registries such as GHCR are often set up with a token.
func TestGetHelmChartOCIArtifact_CredentialsOfTheHelmRepository(t *testing.T) {
	tgz, err := os.ReadFile(filepath.Join("..", "testdata", "provenance", "mychart-0.1.0.tgz"))
	require.NoError(t, err)

	tests := []struct {
		name       string
		properties map[string]string
	}{
		{name: "username and password", properties: map[string]string{"username": registryUser, "password": registryPassword}},
		{name: "username and access token", properties: map[string]string{"username": registryUser, "accessToken": registryPassword}},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			r := require.New(t)
			reg := newOCIChartRegistry(t, "acme/charts/mychart", "0.1.0", tgz, nil, registryUser)
			hostname, port, ok := strings.Cut(reg.host(), ":")
			r.True(ok)

			want := runtime.Identity{
				runtime.IdentityAttributeType:     "OCIRegistry",
				runtime.IdentityAttributeScheme:   "oci",
				runtime.IdentityAttributeHostname: hostname,
				runtime.IdentityAttributePort:     port,
				runtime.IdentityAttributePath:     "acme/charts",
			}
			resolver := &recordingResolver{want: want, resolveTo: &credv1.DirectCredentials{
				Type:       runtime.NewVersionedType(credv1.CredentialsType, credv1.Version),
				Properties: tc.properties,
			}}
			transform := &transformation.GetHelmChartOCIArtifact{Scheme: ociArtifactScheme(), CredentialProvider: resolver, HTTPConfig: plainHTTPConfig(), TempDir: t.TempDir()}

			result, err := transform.Transform(t.Context(), &v1alpha1.GetHelmChartOCIArtifact{
				Type: v1alpha1.GetHelmChartOCIArtifactV1alpha1,
				Spec: &v1alpha1.GetHelmChartOCIArtifactSpec{Resource: helmOCIResource(t, "oci://"+reg.host()+"/acme/charts", "mychart:0.1.0", nil)},
			})
			r.NoError(err)
			r.Equal(ociDigestOf(reg.manifest), result.(*v1alpha1.GetHelmChartOCIArtifact).Output.Resource.Digest)
			r.Len(resolver.asked, 1)
			r.True(resolver.asked[0].Equal(want), "asked for %v", resolver.asked[0])
		})
	}
}
