package resource

import (
	"context"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/opencontainers/go-digest"
	ocispec "github.com/opencontainers/image-spec/specs-go/v1"
	"github.com/stretchr/testify/require"

	"ocm.software/open-component-model/bindings/go/blob"
	filesystemv1alpha1 "ocm.software/open-component-model/bindings/go/configuration/filesystem/v1alpha1/spec"
	descriptor "ocm.software/open-component-model/bindings/go/descriptor/runtime"
	httpv1alpha1 "ocm.software/open-component-model/bindings/go/http/spec/config/v1alpha1"
	ociaccess "ocm.software/open-component-model/bindings/go/oci/spec/access"
	v1 "ocm.software/open-component-model/bindings/go/oci/spec/access/v1"
	ocicredsv1 "ocm.software/open-component-model/bindings/go/oci/spec/credentials/v1"
	ociv1 "ocm.software/open-component-model/bindings/go/oci/spec/repository/v1/oci"
	"ocm.software/open-component-model/bindings/go/runtime"
)

func TestProcessResourceDigest_RawAccessType(t *testing.T) {
	// v2.Resource.Access is always *runtime.Raw when deserialized from a component
	// descriptor, so this path is exercised on every real resource coming from an OCI
	// registry.
	raw := &runtime.Raw{}
	require.NoError(t, ociaccess.Scheme.Convert(&v1.OCIImage{
		Type:           runtime.NewVersionedType(v1.OCIImageType, v1.Version),
		ImageReference: "nonexistent.invalid/test:v1.0.0",
	}, raw))

	res := &descriptor.Resource{
		ElementMeta: descriptor.ElementMeta{
			ObjectMeta: descriptor.ObjectMeta{Name: "test", Version: "1.0.0"},
		},
		Type:   "ociArtifact",
		Access: raw,
	}

	repo := NewResourceRepository(nil)
	_, err := repo.ProcessResourceDigest(t.Context(), res, nil)

	// Without the fix: error is "unsupported resource access type: *runtime.Raw"
	// With the fix:    error is a network/DNS failure reaching nonexistent.invalid
	require.Error(t, err)
	require.NotContains(t, err.Error(), "unsupported resource access type",
		"ProcessResourceDigest must convert *runtime.Raw access to typed before passing to the inner repository")
}

func TestAddOwnership_RawAccessType(t *testing.T) {
	// As with ProcessResourceDigest, a resource coming from a component descriptor
	// carries *runtime.Raw access. AddOwnership must convert it to the typed
	// spec before handing off to the inner repository's AddOwnership, which then
	// dispatches on the typed access to the by-reference path.
	raw := &runtime.Raw{}
	require.NoError(t, ociaccess.Scheme.Convert(&v1.OCIImage{
		Type:           runtime.NewVersionedType(v1.OCIImageType, v1.Version),
		ImageReference: "nonexistent.invalid/test:v1.0.0",
	}, raw))

	res := &descriptor.Resource{
		ElementMeta: descriptor.ElementMeta{
			ObjectMeta: descriptor.ObjectMeta{Name: "test", Version: "1.0.0"},
		},
		Type:   "ociArtifact",
		Access: raw,
	}

	repo := NewResourceRepository(nil)
	err := repo.AddOwnership(t.Context(), "ocm.software/test", "1.0.0", res, nil)

	// Conversion succeeded only if execution reached the inner AddOwnership by-reference
	// path and failed resolving the unreachable host. Assert that positively so a reworded
	// conversion error can't make this pass for the wrong reason.
	require.ErrorContains(t, err, "nonexistent.invalid",
		"AddOwnership must convert *runtime.Raw access to typed and reach the inner repository")
}

// rawOCIImageLayer builds the *runtime.Raw access a resource carries when read
// back from a component descriptor.
func rawOCIImageLayer(t *testing.T, reference string) *runtime.Raw {
	t.Helper()
	raw := &runtime.Raw{}
	require.NoError(t, ociaccess.Scheme.Convert(&v1.OCIImageLayer{
		Type:      runtime.NewVersionedType(v1.OCIImageLayerType, v1.Version),
		Reference: reference,
		MediaType: "application/octet-stream",
		Digest:    digest.FromString("layer"),
		Size:      5,
	}, raw))
	return raw
}

func layerResource(t *testing.T, reference string) *descriptor.Resource {
	t.Helper()
	return &descriptor.Resource{
		ElementMeta: descriptor.ElementMeta{
			ObjectMeta: descriptor.ObjectMeta{Name: "test", Version: "1.0.0"},
		},
		Type:   "helmChart",
		Access: rawOCIImageLayer(t, reference),
	}
}

// The repository registers OCIImageLayer in its scheme, so the plugin manager routes
// such resources here and every read path has to accept the type.
func TestOCIImageLayer_ReadPathsAccepted(t *testing.T) {
	ref := "nonexistent.invalid/test@" + digest.FromString("layer").String()

	t.Run("credential consumer identity", func(t *testing.T) {
		r := require.New(t)
		repo := NewResourceRepository(nil)
		identity, err := repo.GetResourceCredentialConsumerIdentity(t.Context(), layerResource(t, ref))
		r.NoError(err)
		r.Equal("nonexistent.invalid", identity["hostname"])
	})

	t.Run("digest processor identity", func(t *testing.T) {
		r := require.New(t)
		repo := NewResourceRepository(nil)
		identity, err := repo.GetResourceDigestProcessorCredentialConsumerIdentity(t.Context(), layerResource(t, ref))
		r.NoError(err)
		r.Equal("nonexistent.invalid", identity["hostname"])
	})

	t.Run("digest processing reaches the registry", func(t *testing.T) {
		r := require.New(t)
		repo := NewResourceRepository(nil)
		_, err := repo.ProcessResourceDigest(t.Context(), layerResource(t, ref), nil)
		// Asserting on the host, not on the absence of a rejection: reaching DNS is
		// what proves the access type was accepted.
		r.ErrorContains(err, "nonexistent.invalid")
	})

	t.Run("download reaches the registry on read", func(t *testing.T) {
		r := require.New(t)
		repo := NewResourceRepository(nil)
		b, err := repo.DownloadResource(t.Context(), layerResource(t, ref), nil)
		r.NoError(err)
		_, err = b.ReadCloser()
		r.ErrorContains(err, "nonexistent.invalid")
	})
}

// A layer addresses one existing blob and cannot be an upload destination, so the
// upload paths reject it up front rather than deep inside the inner repository.
func TestOCIImageLayer_RejectedAsUploadTarget(t *testing.T) {
	r := require.New(t)
	ref := "nonexistent.invalid/test@" + digest.FromString("layer").String()

	repo := NewResourceRepository(nil)
	_, err := repo.UploadResource(t.Context(), layerResource(t, ref), nil, nil)
	r.ErrorContains(err, "as upload target")

	_, err = repo.UploadResourceStream(t.Context(), layerResource(t, ref), nil, nil)
	r.ErrorContains(err, "as upload target")
}

// An access that spells the reference field wrong deserializes into an empty one,
// which has to be reported against the field the type actually uses.
func TestOCIImageLayer_MissingReferenceNamesField(t *testing.T) {
	r := require.New(t)
	repo := NewResourceRepository(nil)
	_, err := repo.ProcessResourceDigest(t.Context(), layerResource(t, ""), nil)
	r.ErrorContains(err, `set it in field "ref"`)
}

func TestCreateRepositoryWithFilesystemConfig(t *testing.T) {
	r := require.New(t)

	tempFolder := "/tmp/test"
	tests := []struct {
		name             string
		filesystemConfig *filesystemv1alpha1.Config
		expectError      bool
	}{
		{
			name: "with filesystem config",
			filesystemConfig: &filesystemv1alpha1.Config{
				TempFolder: &tempFolder,
			},
			expectError: false,
		},
		{
			name:        "without filesystem config",
			expectError: false,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			spec := &ociv1.Repository{
				BaseUrl: "localhost:5000",
			}
			credentials := ocicredsv1.OCICredentials{}

			repo, err := createRepository(spec, &credentials, tt.filesystemConfig, "test", http.DefaultClient, nil)

			if tt.expectError {
				r.Error(err, "expected error")
				r.Nil(repo, "repository should be nil")
			} else {
				r.NoError(err, "should not error")
				r.NotNil(repo, "repository should not be nil")
			}
		})
	}
}

func TestNewResourceRepositoryHTTPConfig_InsecureSkipVerify(t *testing.T) {
	var serverHit bool
	server := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		serverHit = true
		w.WriteHeader(http.StatusNotFound)
	}))
	t.Cleanup(server.Close)

	host := strings.TrimPrefix(server.URL, "https://")

	tests := []struct {
		name                 string
		httpConfig           *httpv1alpha1.Config
		expectHit            bool
		expectErrMsgContains string
	}{
		{
			name:                 "without config the self-signed cert is rejected",
			expectErrMsgContains: "certificate",
		},
		{
			name: "per-host insecureSkipVerify reaches the registry",
			httpConfig: &httpv1alpha1.Config{
				Hosts: map[string]*httpv1alpha1.HostConfig{
					host: {
						TLSConfig: httpv1alpha1.TLSConfig{
							InsecureSkipVerify: new(true),
						},
					},
				},
			},
			expectHit: true,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			serverHit = false

			raw := &runtime.Raw{}
			require.NoError(t, ociaccess.Scheme.Convert(
				&v1.OCIImage{
					Type:           runtime.NewVersionedType(v1.OCIImageType, v1.Version),
					ImageReference: "https://" + host + "/test/img:v1.0.0",
				},
				raw,
			))

			res := &descriptor.Resource{
				Type:   "ociArtifact",
				Access: raw,
				ElementMeta: descriptor.ElementMeta{
					ObjectMeta: descriptor.ObjectMeta{
						Name:    "test",
						Version: "1.0.0",
					},
				},
			}

			repo := NewResourceRepository(nil, WithHTTPConfig(tt.httpConfig))
			_, err := repo.DownloadResource(t.Context(), res, nil)
			if tt.expectErrMsgContains != "" {
				require.ErrorContains(t, err, tt.expectErrMsgContains)
			}
			require.Equal(t, tt.expectHit, serverHit, "expected HTTP request to reach test server")
		})
	}
}

func TestAccessToReference(t *testing.T) {
	for _, accessType := range []string{v1.OCIImageType, v1.OCIImageLayerType} {
		t.Run(accessType, func(t *testing.T) {
			for _, tt := range []struct {
				reference string
				wantURL   string
				wantErr   string
			}{
				{reference: "example.com/repo", wantURL: "example.com"},
				{reference: "example.com/repo:latest", wantURL: "example.com"},
				{reference: "example.com/repo@" + digest.FromString("layer").String(), wantURL: "example.com"},
				{reference: "http://localhost:5000/repo", wantURL: "http://localhost:5000"},
				{reference: "https://example.com/repo", wantURL: "https://example.com"},
				{reference: "nginx:latest", wantErr: "must include a registry"},
				{reference: "nginx", wantErr: "must include a registry"},
				{reference: "nginx@" + digest.FromString("layer").String(), wantErr: "must include a registry"},
				{reference: "", wantErr: "empty reference"},
			} {
				t.Run(tt.reference, func(t *testing.T) {
					r := require.New(t)
					var access runtime.Typed
					wantErr := tt.wantErr
					if accessType == v1.OCIImageType {
						access = &v1.OCIImage{ImageReference: tt.reference}
						wantErr = ""
					} else {
						access = &v1.OCIImageLayer{Reference: tt.reference}
					}
					ref, err := accessToReference(access)
					if wantErr != "" {
						r.ErrorContains(err, wantErr)
						r.ErrorContains(err, `field "ref"`)
						return
					}
					r.NoError(err)
					r.Equal(tt.wantURL, ref.RegistryWithScheme())
				})
			}
		})
	}
}

// TestGetResourceCredentialConsumerIdentity_Path asserts that an identity
// created from an ImageReference that contains a path, contains
// the path.
func TestGetResourceCredentialConsumerIdentity_Path(t *testing.T) {
	repo := NewResourceRepository(nil)
	for _, tt := range []struct {
		name   string
		access runtime.Typed
		want   runtime.Identity
	}{
		{
			name:   "image with tag",
			access: &v1.OCIImage{Type: runtime.NewVersionedType(v1.OCIImageType, v1.Version), ImageReference: "http://localhost:5000/project1/hello:1.0.0"},
			want:   runtime.Identity{"type": "OCIRegistry", "scheme": "http", "hostname": "localhost", "port": "5000", "path": "project1/hello"},
		},
		{
			name:   "image with digest",
			access: &v1.OCIImage{Type: runtime.NewVersionedType(v1.OCIImageType, v1.Version), ImageReference: "ghcr.io/org/app@" + digest.FromString("x").String()},
			want:   runtime.Identity{"type": "OCIRegistry", "hostname": "ghcr.io", "path": "org/app"},
		},
		{
			name:   "image layer",
			access: &v1.OCIImageLayer{Type: runtime.NewVersionedType(v1.OCIImageLayerType, v1.Version), Reference: "ghcr.io/org/app@" + digest.FromString("x").String()},
			want:   runtime.Identity{"type": "OCIRegistry", "hostname": "ghcr.io", "path": "org/app"},
		},
	} {
		t.Run(tt.name, func(t *testing.T) {
			identity, err := repo.GetResourceCredentialConsumerIdentity(t.Context(), &descriptor.Resource{Access: tt.access})
			require.NoError(t, err)
			require.Equal(t, tt.want, identity)

			digestIdentity, err := repo.GetResourceDigestProcessorCredentialConsumerIdentity(t.Context(), &descriptor.Resource{Access: tt.access})
			require.NoError(t, err)
			require.Equal(t, tt.want, digestIdentity)
		})
	}
}

// TestOCIImageLayer_RegistryEndpoint asserts that a layer is always resolved and fetched
// from the blob endpoint, whatever media type the access declares.
func TestOCIImageLayer_RegistryEndpoint(t *testing.T) {
	for _, tt := range []struct {
		name      string
		mediaType string
	}{
		{name: "layer", mediaType: ocispec.MediaTypeImageLayer},
		{name: "unspecified"},
		{name: "manifest", mediaType: ocispec.MediaTypeImageManifest},
	} {
		t.Run(tt.name, func(t *testing.T) {
			for _, suffix := range []string{"", "@" + digest.FromString("layer").String()} {
				t.Run(suffix, func(t *testing.T) {
					r := require.New(t)
					dig := digest.FromString("layer")
					requests := make(chan string, 8)
					server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
						requests <- req.Method + " " + req.URL.Path
						w.Header().Set("Content-Length", "5")
						w.Header().Set("Docker-Content-Digest", dig.String())
						mediaType := tt.mediaType
						if mediaType == "" {
							mediaType = "application/octet-stream"
						}
						w.Header().Set("Content-Type", mediaType)
						if req.Method == http.MethodGet {
							_, _ = io.WriteString(w, "layer")
						}
					}))
					t.Cleanup(server.Close)

					res := layerResource(t, server.URL+"/repo"+suffix)
					raw := &runtime.Raw{}
					r.NoError(ociaccess.Scheme.Convert(&v1.OCIImageLayer{
						Type:      runtime.NewVersionedType(v1.OCIImageLayerType, v1.Version),
						Reference: server.URL + "/repo" + suffix,
						Digest:    dig,
						Size:      5,
						MediaType: tt.mediaType,
					}, raw))
					res.Access = raw
					plain := &httpv1alpha1.Config{ProtocolConfig: httpv1alpha1.ProtocolConfig{PlainHTTP: new(true)}}
					repo := NewResourceRepository(nil, WithHTTPConfig(plain))
					processed, err := repo.ProcessResourceDigest(t.Context(), res, nil)
					r.NoError(err)
					r.Equal(dig.Encoded(), processed.Digest.Value)
					path := "/v2/repo/blobs/" + dig.String()
					r.Equal("HEAD "+path, <-requests)

					b, err := repo.DownloadResource(t.Context(), res, nil)
					r.NoError(err)
					r.Empty(requests, "the layer is fetched only when read")
					rc, err := b.ReadCloser()
					r.NoError(err)
					r.Equal("GET "+path, <-requests)
					data, err := io.ReadAll(rc)
					r.NoError(err)
					r.NoError(rc.Close())
					r.Equal("layer", string(data))

					wantMediaType := tt.mediaType
					if wantMediaType == "" {
						wantMediaType = "application/octet-stream"
					}
					mediaType, ok := b.(blob.MediaTypeAware).MediaType()
					r.True(ok)
					r.Equal(wantMediaType, mediaType, "the blob keeps the declared media type")
				})
			}
		})
	}
}

func TestNewResourceRepositoryHTTPConfig_PlainHTTP(t *testing.T) {
	var serverHit atomic.Bool
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		serverHit.Store(true)
		w.WriteHeader(http.StatusNotFound)
	}))
	t.Cleanup(server.Close)

	host := strings.TrimPrefix(server.URL, "http://")
	perHost := &httpv1alpha1.Config{
		Hosts: map[string]*httpv1alpha1.HostConfig{
			host: {ProtocolConfig: httpv1alpha1.ProtocolConfig{PlainHTTP: new(true)}},
		},
	}
	perHostFalse := &httpv1alpha1.Config{
		Hosts: map[string]*httpv1alpha1.HostConfig{
			host: {ProtocolConfig: httpv1alpha1.ProtocolConfig{PlainHTTP: new(false)}},
		},
	}

	tests := []struct {
		name       string
		reference  string
		httpConfig *httpv1alpha1.Config
		expectHit  bool
		wantErr    string
	}{
		{name: "without config the client speaks TLS to a plain server", reference: host + "/test/img:v1.0.0", wantErr: "server gave HTTP response to HTTPS client"},
		{name: "per-host plainHTTP reaches the registry", reference: host + "/test/img:v1.0.0", httpConfig: perHost, expectHit: true},
		{name: "explicit http reference without the host entry is rejected", reference: "http://" + host + "/test/img:v1.0.0", wantErr: "plain HTTP is not enabled"},
		{name: "explicit http reference with per-host plainHTTP reaches the registry", reference: "http://" + host + "/test/img:v1.0.0", httpConfig: perHost, expectHit: true},
		{name: "explicit http reference against per-host plainHTTP false is rejected", reference: "http://" + host + "/test/img:v1.0.0", httpConfig: perHostFalse, wantErr: "plain HTTP is not enabled"},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			r := require.New(t)
			serverHit.Store(false)

			raw := &runtime.Raw{}
			r.NoError(ociaccess.Scheme.Convert(
				&v1.OCIImage{
					Type:           runtime.NewVersionedType(v1.OCIImageType, v1.Version),
					ImageReference: tt.reference,
				},
				raw,
			))
			res := &descriptor.Resource{
				Type:   "ociArtifact",
				Access: raw,
				ElementMeta: descriptor.ElementMeta{
					ObjectMeta: descriptor.ObjectMeta{Name: "test", Version: "1.0.0"},
				},
			}

			repo := NewResourceRepository(nil, WithHTTPConfig(tt.httpConfig))
			_, err := repo.DownloadResource(t.Context(), res, nil)
			r.Error(err)
			r.Equal(tt.expectHit, serverHit.Load(), "expected HTTP request to reach test server")
			if tt.wantErr != "" {
				r.ErrorContains(err, tt.wantErr)
			}
		})
	}
}

// oras lower-cases the registry name it passes to the credential function, while the
// identity createRepository derives from the base URL keeps the case the user wrote;
// host names must match regardless.
func TestCreateRepository_CredentialHostCaseInsensitive(t *testing.T) {
	for _, host := range []string{"registry.example.com", "REGISTRY.EXAMPLE.COM", "Registry.Example.Com"} {
		t.Run(host, func(t *testing.T) {
			r := require.New(t)
			var sawAuth atomic.Bool
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
				if user, pass, ok := req.BasicAuth(); ok && user == "user" && pass == "pass" {
					sawAuth.Store(true)
					return
				}
				w.Header().Set("WWW-Authenticate", `Basic realm="test"`)
				w.WriteHeader(http.StatusUnauthorized)
			}))
			t.Cleanup(srv.Close)

			// Requests address host, so oras looks credentials up for it, but every
			// connection is dialled to the test server.
			transport := http.DefaultTransport.(*http.Transport).Clone()
			transport.DialContext = func(ctx context.Context, network, _ string) (net.Conn, error) {
				return (&net.Dialer{}).DialContext(ctx, network, srv.Listener.Addr().String())
			}
			client := &http.Client{Transport: transport}
			t.Cleanup(transport.CloseIdleConnections)

			plain := &httpv1alpha1.Config{ProtocolConfig: httpv1alpha1.ProtocolConfig{PlainHTTP: new(true)}}
			repo, err := createRepository(
				&ociv1.Repository{BaseUrl: host},
				&ocicredsv1.OCICredentials{Username: "user", Password: "pass"},
				nil, "test", client, plain,
			)
			r.NoError(err)
			r.NoError(repo.CheckHealth(t.Context()))
			r.True(sawAuth.Load(), "request went out unauthenticated")
		})
	}
}
