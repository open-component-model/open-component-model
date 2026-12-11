package resource

import (
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/opencontainers/go-digest"
	ocispec "github.com/opencontainers/image-spec/specs-go/v1"
	"github.com/oras-project/oras-go/v3/registry/remote/auth"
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
		r.Equal("nonexistent.invalid", identity[runtime.IdentityAttributeHostname])
		r.Equal("test", identity[runtime.IdentityAttributePath])
	})

	t.Run("digest processor identity", func(t *testing.T) {
		r := require.New(t)
		repo := NewResourceRepository(nil)
		identity, err := repo.GetResourceDigestProcessorCredentialConsumerIdentity(t.Context(), layerResource(t, ref))
		r.NoError(err)
		r.Equal("nonexistent.invalid", identity[runtime.IdentityAttributeHostname])
		r.Equal("test", identity[runtime.IdentityAttributePath])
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

func TestAccessToBaseURL(t *testing.T) {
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
					baseURL, err := accessToBaseURL(access)
					if wantErr != "" {
						r.ErrorContains(err, wantErr)
						r.ErrorContains(err, `field "ref"`)
						return
					}
					r.NoError(err)
					r.Equal(tt.wantURL, baseURL)
				})
			}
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

// oras lower-cases the registry it matches static credentials against, while the
// base URL host keeps the case the user wrote; host names must match regardless.
func TestCredentialFunc_HostCaseInsensitive(t *testing.T) {
	for _, host := range []string{"registry.example.com", "REGISTRY.EXAMPLE.COM", "Registry.Example.Com"} {
		t.Run(host, func(t *testing.T) {
			r := require.New(t)
			var saw bool
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
				if _, _, ok := req.BasicAuth(); ok {
					saw = true
					return
				}
				w.Header().Set("WWW-Authenticate", `Basic realm="test"`)
				w.WriteHeader(http.StatusUnauthorized)
			}))
			t.Cleanup(srv.Close)

			client := &auth.Client{
				Client:         srv.Client(),
				Cache:          auth.NewCache(),
				CredentialFunc: credentialFunc(host, &ocicredsv1.OCICredentials{Username: "user", Password: "pass"}),
			}
			req, err := http.NewRequestWithContext(t.Context(), http.MethodGet, srv.URL+"/v2/some/repo/manifests/latest", nil)
			r.NoError(err)
			// oras derives the credential lookup from the request host, not the dialled address.
			req.Host = host
			resp, err := client.Do(req)
			r.NoError(err)
			r.NoError(resp.Body.Close())
			r.True(saw, "request went out unauthenticated")
		})
	}
}

func TestResourceRepository_GetCredentialConsumerIdentity(t *testing.T) {
	dgst := digest.FromString("manifest").String()

	rawOCIImage := func(t *testing.T, imageRef string) *descriptor.Resource {
		t.Helper()
		raw := &runtime.Raw{}
		require.NoError(t, ociaccess.Scheme.Convert(&v1.OCIImage{
			Type:           runtime.NewVersionedType(v1.OCIImageType, v1.Version),
			ImageReference: imageRef,
		}, raw))
		return &descriptor.Resource{
			ElementMeta: descriptor.ElementMeta{
				ObjectMeta: descriptor.ObjectMeta{Name: "test", Version: "1.0.0"},
			},
			Type:   "ociArtifact",
			Access: raw,
		}
	}

	tests := []struct {
		name     string
		resource *descriptor.Resource
		want     runtime.Identity
	}{
		{
			name:     "OCIImage with nested subpath and tag",
			resource: rawOCIImage(t, "ghcr.io/my-org/team/app:v1.0.0"),
			want: runtime.Identity{
				runtime.IdentityAttributeType:     "OCIRegistry",
				runtime.IdentityAttributeHostname: "ghcr.io",
				runtime.IdentityAttributePath:     "my-org/team/app",
			},
		},
		{
			name:     "OCIImage with oci scheme and subpath",
			resource: rawOCIImage(t, "oci://ghcr.io/my-org/charts/demo:1.0.0"),
			want: runtime.Identity{
				runtime.IdentityAttributeType:     "OCIRegistry",
				runtime.IdentityAttributeScheme:   "oci",
				runtime.IdentityAttributeHostname: "ghcr.io",
				runtime.IdentityAttributePath:     "my-org/charts/demo",
			},
		},
		{
			name:     "OCIImage with https scheme, port, subpath and digest",
			resource: rawOCIImage(t, "https://registry.example.com:8443/org/img@"+dgst),
			want: runtime.Identity{
				runtime.IdentityAttributeType:     "OCIRegistry",
				runtime.IdentityAttributeScheme:   "https",
				runtime.IdentityAttributeHostname: "registry.example.com",
				runtime.IdentityAttributePort:     "8443",
				runtime.IdentityAttributePath:     "org/img",
			},
		},
		{
			name:     "OCIImage with host, port, tag and digest",
			resource: rawOCIImage(t, "localhost:5000/org/img:v1@"+dgst),
			want: runtime.Identity{
				runtime.IdentityAttributeType:     "OCIRegistry",
				runtime.IdentityAttributeHostname: "localhost",
				runtime.IdentityAttributePort:     "5000",
				runtime.IdentityAttributePath:     "org/img",
			},
		},
		{
			name:     "OCIImageLayer with http scheme, port and subpath",
			resource: layerResource(t, "http://localhost:5000/charts/demo@"+dgst),
			want: runtime.Identity{
				runtime.IdentityAttributeType:     "OCIRegistry",
				runtime.IdentityAttributeScheme:   "http",
				runtime.IdentityAttributeHostname: "localhost",
				runtime.IdentityAttributePort:     "5000",
				runtime.IdentityAttributePath:     "charts/demo",
			},
		},
	}

	repo := NewResourceRepository(nil)
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			r := require.New(t)
			got, err := repo.GetResourceCredentialConsumerIdentity(t.Context(), tt.resource)
			r.NoError(err)
			r.Equal(tt.want, got)

			gotDigest, err := repo.GetResourceDigestProcessorCredentialConsumerIdentity(t.Context(), tt.resource)
			r.NoError(err)
			r.Equal(tt.want, gotDigest)
		})
	}

	t.Run("path-scoped consumer identities match OCIImage lookup identity", func(t *testing.T) {
		r := require.New(t)
		lookup, err := repo.GetResourceCredentialConsumerIdentity(t.Context(), rawOCIImage(t, "ghcr.io/my-org/team/app:v1.0.0"))
		r.NoError(err)

		r.True(lookup.Match(runtime.Identity{
			runtime.IdentityAttributeType:     "OCIRegistry",
			runtime.IdentityAttributeHostname: "ghcr.io",
			runtime.IdentityAttributePath:     "my-org/**",
		}))
		r.True(lookup.Match(runtime.Identity{
			runtime.IdentityAttributeType:     "OCIRegistry",
			runtime.IdentityAttributeHostname: "ghcr.io",
			runtime.IdentityAttributePath:     "my-org/team/*",
		}))
		r.True(lookup.Match(runtime.Identity{
			runtime.IdentityAttributeType:     "OCIRegistry",
			runtime.IdentityAttributeHostname: "ghcr.io",
			runtime.IdentityAttributePath:     "my-org/team/app",
		}))
		r.True(lookup.Match(runtime.Identity{
			runtime.IdentityAttributeType:     "OCIRegistry",
			runtime.IdentityAttributeHostname: "ghcr.io",
		}))
		r.False(lookup.Match(runtime.Identity{
			runtime.IdentityAttributeType:     "OCIRegistry",
			runtime.IdentityAttributeHostname: "ghcr.io",
			runtime.IdentityAttributePath:     "other-org/**",
		}))
	})
}
