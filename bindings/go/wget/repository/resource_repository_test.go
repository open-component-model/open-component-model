package repository_test

import (
	"crypto"
	"encoding/hex"
	"encoding/json/v2"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"

	_ "crypto/sha1"
	_ "crypto/sha256"
	_ "crypto/sha512"

	godigest "github.com/opencontainers/go-digest"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"ocm.software/open-component-model/bindings/go/blob"
	checksumhttpv1alpha1 "ocm.software/open-component-model/bindings/go/configuration/checksum/http/v1alpha1/spec"
	descruntime "ocm.software/open-component-model/bindings/go/descriptor/runtime"
	"ocm.software/open-component-model/bindings/go/runtime"
	"ocm.software/open-component-model/bindings/go/wget/repository"
	v1 "ocm.software/open-component-model/bindings/go/wget/spec/access/v1"
	credv1 "ocm.software/open-component-model/bindings/go/wget/spec/credentials/v1"
)

func wgetResource(t *testing.T, serverURL string, spec map[string]any) *descruntime.Resource {
	t.Helper()
	if spec["url"] == nil {
		spec["url"] = serverURL + "/resource"
	}
	raw, err := json.Marshal(spec, runtime.JSONOptions)
	require.NoError(t, err)

	r := &descruntime.Resource{}
	r.Name = "test-resource"
	r.Version = "1.0.0"
	r.Type = "blob"
	r.Access = &runtime.Raw{
		Type: runtime.NewVersionedType("wget", v1.Version),
		Data: raw,
	}
	return r
}

func TestDownloadResource(t *testing.T) {
	t.Parallel()

	t.Run("downloads resource with GET", func(t *testing.T) {
		t.Parallel()
		content := []byte("hello world")
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			assert.Equal(t, http.MethodGet, r.Method)
			w.Header().Set("Content-Type", "text/plain")
			_, _ = w.Write(content)
		}))
		defer server.Close()

		repo := repository.NewResourceRepository(repository.WithHTTPClient(server.Client()))
		resource := wgetResource(t, server.URL, map[string]any{
			"url": server.URL + "/resource",
		})

		b, err := repo.DownloadResource(t.Context(), resource, nil)
		require.NoError(t, err)
		require.NotNil(t, b)

		data := readBlob(t, b)
		assert.Equal(t, content, data)

		if ma, ok := b.(blob.MediaTypeAware); ok {
			mt, known := ma.MediaType()
			assert.True(t, known)
			assert.Equal(t, "text/plain", mt)
		}
	})

	t.Run("forwards credentials to the downloader", func(t *testing.T) {
		t.Parallel()
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			user, pass, ok := r.BasicAuth()
			assert.True(t, ok)
			assert.Equal(t, "myuser", user)
			assert.Equal(t, "mypass", pass)
			_, _ = w.Write([]byte("authenticated"))
		}))
		defer server.Close()

		repo := repository.NewResourceRepository(repository.WithHTTPClient(server.Client()))
		resource := wgetResource(t, server.URL, map[string]any{
			"url": server.URL + "/resource",
		})

		creds := &credv1.WgetCredentials{
			Type:     runtime.NewVersionedType(credv1.WgetCredentialsType, credv1.Version),
			Username: "myuser",
			Password: "mypass",
		}
		b, err := repo.DownloadResource(t.Context(), resource, creds)
		require.NoError(t, err)
		assert.Equal(t, []byte("authenticated"), readBlob(t, b))
	})

	t.Run("passes the max download size to the downloader", func(t *testing.T) {
		t.Parallel()
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			_, _ = w.Write([]byte("hello world")) // 11 bytes, limit is 10
		}))
		defer server.Close()

		repo := repository.NewResourceRepository(repository.WithHTTPClient(server.Client()),
			repository.WithMaxDownloadSize(10),
		)
		resource := wgetResource(t, server.URL, map[string]any{
			"url": server.URL + "/resource",
		})

		b, err := repo.DownloadResource(t.Context(), resource, nil)
		require.NoError(t, err)
		assert.ErrorContains(t, readError(t, b), "exceeds maximum allowed size")
	})

	t.Run("returns error for nil resource", func(t *testing.T) {
		t.Parallel()
		repo := repository.NewResourceRepository()
		_, err := repo.DownloadResource(t.Context(), nil, nil)
		require.Error(t, err)
		assert.Contains(t, err.Error(), "resource is required")
	})

	t.Run("returns error for nil access", func(t *testing.T) {
		t.Parallel()
		repo := repository.NewResourceRepository()
		resource := &descruntime.Resource{}
		resource.Name = "test"
		_, err := repo.DownloadResource(t.Context(), resource, nil)
		require.Error(t, err)
		assert.Contains(t, err.Error(), "resource access is required")
	})
}

func TestDownloadResource_DigestVerification(t *testing.T) {
	t.Parallel()

	const served = "hello world"

	// serve returns a repository and a resource for a server answering with body.
	serve := func(t *testing.T, body string) (*repository.ResourceRepository, *descruntime.Resource) {
		t.Helper()
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			_, _ = w.Write([]byte(body))
		}))
		t.Cleanup(server.Close)

		return repository.NewResourceRepository(repository.WithHTTPClient(server.Client())),
			wgetResource(t, server.URL, map[string]any{"url": server.URL + "/resource"})
	}

	t.Run("accepts content matching the resource digest", func(t *testing.T) {
		t.Parallel()
		repo, resource := serve(t, served)
		resource.Digest = &descruntime.Digest{
			HashAlgorithm:          "SHA-256",
			NormalisationAlgorithm: "genericBlobDigest/v1",
			Value:                  godigest.FromString(served).Encoded(),
		}

		b, err := repo.DownloadResource(t.Context(), resource, nil)
		require.NoError(t, err)
		assert.Equal(t, []byte(served), readBlob(t, b))
	})

	t.Run("rejects content that does not match the resource digest", func(t *testing.T) {
		t.Parallel()
		repo, resource := serve(t, "not what was promised")
		resource.Digest = &descruntime.Digest{
			HashAlgorithm:          "SHA-256",
			NormalisationAlgorithm: "genericBlobDigest/v1",
			Value:                  godigest.FromString(served).Encoded(),
		}

		// Verification is streaming, so the download itself still succeeds.
		b, err := repo.DownloadResource(t.Context(), resource, nil)
		require.NoError(t, err)

		rc, err := b.ReadCloser()
		require.NoError(t, err)
		_, err = io.ReadAll(rc)
		require.ErrorContains(t, err, "digest mismatch")
		require.ErrorContains(t, rc.Close(), "digest mismatch")
	})

	t.Run("serves content unverified when the resource carries no digest", func(t *testing.T) {
		t.Parallel()
		repo, resource := serve(t, served)
		resource.Digest = nil

		b, err := repo.DownloadResource(t.Context(), resource, nil)
		require.NoError(t, err)
		assert.Equal(t, []byte(served), readBlob(t, b))
	})

	t.Run("serves content unverified when the resource is excluded from signing", func(t *testing.T) {
		t.Parallel()
		repo, resource := serve(t, served)
		resource.Digest = &descruntime.Digest{
			HashAlgorithm:          descruntime.NoDigest,
			NormalisationAlgorithm: descruntime.ExcludeFromSignature,
			Value:                  descruntime.NoDigest,
		}

		b, err := repo.DownloadResource(t.Context(), resource, nil)
		require.NoError(t, err)
		assert.Equal(t, []byte(served), readBlob(t, b))
	})

	t.Run("reads without a HEAD request and keeps the metadata of the GET response", func(t *testing.T) {
		t.Parallel()
		var heads atomic.Int32
		// Like a presigned URL, the server answers GET only.
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.Method == http.MethodHead {
				heads.Add(1)
				w.WriteHeader(http.StatusForbidden)
				return
			}
			w.Header().Set("Content-Type", "text/plain")
			_, _ = w.Write([]byte(served))
		}))
		t.Cleanup(server.Close)
		repo := repository.NewResourceRepository(repository.WithHTTPClient(server.Client()))
		resource := wgetResource(t, server.URL, map[string]any{"url": server.URL + "/resource"})
		resource.Digest = &descruntime.Digest{
			HashAlgorithm:          "SHA-256",
			NormalisationAlgorithm: "genericBlobDigest/v1",
			Value:                  godigest.FromString(served).Encoded(),
		}

		b, err := repo.DownloadResource(t.Context(), resource, nil)
		require.NoError(t, err)
		assert.Equal(t, []byte(served), readBlob(t, b))
		assert.Zero(t, heads.Load())
		assert.Equal(t, int64(len(served)), b.(blob.SizeAware).Size())
		mediaType, ok := b.(blob.MediaTypeAware).MediaType()
		assert.True(t, ok)
		assert.Equal(t, "text/plain", mediaType)
	})

	t.Run("refuses content when the digest is present but unusable", func(t *testing.T) {
		t.Parallel()
		repo, resource := serve(t, served)
		resource.Digest = &descruntime.Digest{
			HashAlgorithm:          "MD5",
			NormalisationAlgorithm: "genericBlobDigest/v1",
			Value:                  godigest.FromString(served).Encoded(),
		}

		_, err := repo.DownloadResource(t.Context(), resource, nil)
		require.Error(t, err)
		assert.Contains(t, err.Error(), "unsupported hash algorithm")
	})

	t.Run("accepts content matching a SHA-512 resource digest", func(t *testing.T) {
		t.Parallel()
		r := require.New(t)
		repo, resource := serve(t, served)
		resource.Digest = &descruntime.Digest{
			HashAlgorithm:          "SHA-512",
			NormalisationAlgorithm: "genericBlobDigest/v1",
			Value:                  godigest.SHA512.FromString(served).Encoded(),
		}

		b, err := repo.DownloadResource(t.Context(), resource, nil)
		r.NoError(err)
		r.Equal([]byte(served), readBlob(t, b))
	})

	t.Run("rejects content that does not match a SHA-512 resource digest", func(t *testing.T) {
		t.Parallel()
		r := require.New(t)
		repo, resource := serve(t, "not what was promised")
		resource.Digest = &descruntime.Digest{
			HashAlgorithm:          "SHA-512",
			NormalisationAlgorithm: "genericBlobDigest/v1",
			Value:                  godigest.SHA512.FromString(served).Encoded(),
		}

		b, err := repo.DownloadResource(t.Context(), resource, nil)
		r.NoError(err)
		rc, err := b.ReadCloser()
		r.NoError(err)
		_, err = io.ReadAll(rc)
		r.ErrorContains(err, "digest mismatch")
		r.ErrorContains(rc.Close(), "digest mismatch")
	})
}

func TestUploadResource(t *testing.T) {
	t.Parallel()

	repo := repository.NewResourceRepository()
	_, err := repo.UploadResource(t.Context(), nil, nil, nil)
	require.Error(t, err)
	assert.Contains(t, err.Error(), "not supported")
}

func TestGetResourceCredentialConsumerIdentity(t *testing.T) {
	r := require.New(t)
	t.Parallel()

	repo := repository.NewResourceRepository()

	resource := &descruntime.Resource{}
	resource.Name = "test"
	resource.Version = "1.0.0"
	resource.Type = "blob"
	raw, err := json.Marshal(map[string]any{"url": "https://example.com:443/path/file.tar.gz"}, runtime.JSONOptions)
	r.NoError(err)
	resource.Access = &runtime.Raw{
		Type: runtime.NewVersionedType("wget", v1.Version),
		Data: raw,
	}

	identity, err := repo.GetResourceCredentialConsumerIdentity(t.Context(), resource)
	r.NoError(err)
	assert.Equal(t, "Wget", identity["type"])
	assert.Equal(t, "https", identity["scheme"])
	assert.Equal(t, "example.com", identity["hostname"])
	assert.Equal(t, "443", identity["port"])
	assert.Equal(t, "path/file.tar.gz", identity["path"])
}

func TestGetResourceRepositoryScheme(t *testing.T) {
	t.Parallel()

	repo := repository.NewResourceRepository()
	scheme := repo.GetResourceRepositoryScheme()
	require.NotNil(t, scheme)
	assert.True(t, scheme.IsRegistered(runtime.NewVersionedType("wget", v1.Version)))
	assert.True(t, scheme.IsRegistered(runtime.NewUnversionedType("wget")))
}

func readBlob(t *testing.T, b blob.ReadOnlyBlob) []byte {
	t.Helper()
	rc, err := b.ReadCloser()
	require.NoError(t, err)
	defer func(rc io.ReadCloser) {
		_ = rc.Close()
	}(rc)
	data, err := io.ReadAll(rc)
	require.NoError(t, err)
	return data
}

// readError fully reads b and returns the error of the read and of closing the
// reader: the download sends its request only when it is read.
func readError(t *testing.T, b blob.ReadOnlyBlob) error {
	t.Helper()
	rc, err := b.ReadCloser()
	require.NoError(t, err)
	_, readErr := io.ReadAll(rc)
	return errors.Join(readErr, rc.Close())
}

func TestProcessResourceDigest(t *testing.T) {
	t.Parallel()

	t.Run("computes digest by downloading the content once", func(t *testing.T) {
		t.Parallel()
		content := []byte("hello digest world")
		var hits int
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			hits++
			_, _ = w.Write(content)
		}))
		defer server.Close()

		repo := repository.NewResourceRepository(repository.WithHTTPClient(server.Client()),
			repository.WithChecksumConfig(&checksumhttpv1alpha1.Config{Mode: checksumhttpv1alpha1.ChecksumModeSkip}))
		resource := wgetResource(t, server.URL, map[string]any{"url": server.URL + "/resource"})

		processed, err := repo.ProcessResourceDigest(t.Context(), resource, nil)
		require.NoError(t, err)
		require.NotNil(t, processed.Digest)
		assert.Equal(t, "SHA-256", processed.Digest.HashAlgorithm)
		assert.Equal(t, "genericBlobDigest/v1", processed.Digest.NormalisationAlgorithm)
		assert.Equal(t, godigest.FromBytes(content).Encoded(), processed.Digest.Value)
		assert.Equal(t, 1, hits, "digest processing should download the content exactly once")
		assert.Nil(t, resource.Digest, "the input resource must not be mutated")
	})

	t.Run("verifies a matching pre-existing digest", func(t *testing.T) {
		t.Parallel()
		content := []byte("verify me")
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			_, _ = w.Write(content)
		}))
		defer server.Close()

		repo := repository.NewResourceRepository(repository.WithHTTPClient(server.Client()),
			repository.WithChecksumConfig(&checksumhttpv1alpha1.Config{Mode: checksumhttpv1alpha1.ChecksumModeSkip}))
		resource := wgetResource(t, server.URL, map[string]any{"url": server.URL + "/resource"})
		resource.Digest = &descruntime.Digest{
			HashAlgorithm:          "SHA-256",
			NormalisationAlgorithm: "genericBlobDigest/v1",
			Value:                  godigest.FromBytes(content).Encoded(),
		}

		_, err := repo.ProcessResourceDigest(t.Context(), resource, nil)
		require.NoError(t, err)
	})

	t.Run("fails on digest mismatch", func(t *testing.T) {
		t.Parallel()
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			_, _ = w.Write([]byte("actual content"))
		}))
		defer server.Close()

		repo := repository.NewResourceRepository(repository.WithHTTPClient(server.Client()),
			repository.WithChecksumConfig(&checksumhttpv1alpha1.Config{Mode: checksumhttpv1alpha1.ChecksumModeSkip}))
		resource := wgetResource(t, server.URL, map[string]any{"url": server.URL + "/resource"})
		resource.Digest = &descruntime.Digest{
			HashAlgorithm:          "SHA-256",
			NormalisationAlgorithm: "genericBlobDigest/v1",
			Value:                  godigest.FromBytes([]byte("different content")).Encoded(),
		}

		_, err := repo.ProcessResourceDigest(t.Context(), resource, nil)
		require.Error(t, err)
		assert.Contains(t, err.Error(), "digest mismatch")
	})

	t.Run("fails on unsupported hash algorithm", func(t *testing.T) {
		t.Parallel()
		content := []byte("verify me")
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			_, _ = w.Write(content)
		}))
		defer server.Close()

		repo := repository.NewResourceRepository(repository.WithHTTPClient(server.Client()),
			repository.WithChecksumConfig(&checksumhttpv1alpha1.Config{Mode: checksumhttpv1alpha1.ChecksumModeSkip}))
		resource := wgetResource(t, server.URL, map[string]any{"url": server.URL + "/resource"})
		resource.Digest = &descruntime.Digest{
			HashAlgorithm:          "SHA-512",
			NormalisationAlgorithm: "genericBlobDigest/v1",
			Value:                  godigest.FromBytes(content).Encoded(),
		}

		_, err := repo.ProcessResourceDigest(t.Context(), resource, nil)
		require.Error(t, err)
		assert.Contains(t, err.Error(), "unsupported hash algorithm")
	})

	t.Run("fails on unsupported normalisation algorithm", func(t *testing.T) {
		t.Parallel()
		content := []byte("verify me")
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			_, _ = w.Write(content)
		}))
		defer server.Close()

		repo := repository.NewResourceRepository(repository.WithHTTPClient(server.Client()),
			repository.WithChecksumConfig(&checksumhttpv1alpha1.Config{Mode: checksumhttpv1alpha1.ChecksumModeSkip}))
		resource := wgetResource(t, server.URL, map[string]any{"url": server.URL + "/resource"})
		resource.Digest = &descruntime.Digest{
			HashAlgorithm:          "SHA-256",
			NormalisationAlgorithm: "jsonNormalisation/v1",
			Value:                  godigest.FromBytes(content).Encoded(),
		}

		_, err := repo.ProcessResourceDigest(t.Context(), resource, nil)
		require.Error(t, err)
		assert.Contains(t, err.Error(), "unsupported normalisation algorithm")
	})
}

// TestProcessResourceDigest_ConfigDriven exercises the shared
// checksum.http.config.ocm.software config on the access-side digest processor:
//
//   - Require mode HEAD-pins the digest from the server-advertised
//     x-checksum-sha256 header without a body download,
//   - a per-host override replaces the default mode for URLs matching that
//     host key.
func TestProcessResourceDigest_ConfigDriven(t *testing.T) {
	t.Parallel()

	content := []byte("verify me via header")
	sha256 := godigest.FromBytes(content).Encoded()

	t.Run("default policy verifies the RFC-9530 header source", func(t *testing.T) {
		t.Parallel()
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			w.Header().Set("X-Checksum-Sha256", sha256)
			_, _ = w.Write(content)
		}))
		defer server.Close()

		cfg := &checksumhttpv1alpha1.Config{
			Mode: checksumhttpv1alpha1.ChecksumModeRequire,
		}
		repo := repository.NewResourceRepository(repository.WithHTTPClient(server.Client()),
			repository.WithChecksumConfig(cfg),
		)
		resource := wgetResource(t, server.URL, map[string]any{"url": server.URL + "/resource"})
		processed, err := repo.ProcessResourceDigest(t.Context(), resource, nil)
		require.NoError(t, err)
		require.NotNil(t, processed.Digest)
		assert.Equal(t, sha256, processed.Digest.Value)
	})

	t.Run("host override wins over default", func(t *testing.T) {
		t.Parallel()
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			w.Header().Set("X-Checksum-Sha256", sha256)
			_, _ = w.Write(content)
		}))
		defer server.Close()
		host := strings.TrimPrefix(server.URL, "http://")

		// The default would always download+hash (Skip mode); the
		// host-scoped override enforces Require. If the override
		// is applied, the verified download succeeds only because the server
		// actually advertises a matching header — proving the override took
		// precedence.
		cfg := &checksumhttpv1alpha1.Config{
			Mode: checksumhttpv1alpha1.ChecksumModeSkip,
			Hosts: map[string]*checksumhttpv1alpha1.ChecksumPolicy{
				host: {Mode: checksumhttpv1alpha1.ChecksumModeRequire},
			},
		}
		repo := repository.NewResourceRepository(repository.WithHTTPClient(server.Client()),
			repository.WithChecksumConfig(cfg),
		)
		processed, err := repo.ProcessResourceDigest(t.Context(),
			wgetResource(t, server.URL, map[string]any{"url": server.URL + "/resource"}), nil)
		require.NoError(t, err)
		assert.Equal(t, sha256, processed.Digest.Value)
	})
}

// TestProcessResourceDigest_AcceptsPrefixedPinnedDigest confirms the access-side
// digest processor treats a pinned `sha256:<hex>` value as equal to the bare-hex
// value the download produces. Matches verifyProvidedDigest's normalisation on
// the input path — without it, godigest.Encoded() callers (which pass the
// prefixed form) get spurious mismatches.
func TestProcessResourceDigest_AcceptsPrefixedPinnedDigest(t *testing.T) {
	t.Parallel()
	content := []byte("prefixed pinned")
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_, _ = w.Write(content)
	}))
	defer server.Close()

	repo := repository.NewResourceRepository(repository.WithHTTPClient(server.Client()),
		repository.WithChecksumConfig(&checksumhttpv1alpha1.Config{Mode: checksumhttpv1alpha1.ChecksumModeSkip}))
	resource := wgetResource(t, server.URL, map[string]any{"url": server.URL + "/resource"})
	resource.Digest = &descruntime.Digest{
		HashAlgorithm:          "SHA-256",
		NormalisationAlgorithm: "genericBlobDigest/v1",
		Value:                  "sha256:" + godigest.FromBytes(content).Encoded(),
	}

	_, err := repo.ProcessResourceDigest(t.Context(), resource, nil)
	require.NoError(t, err, "sha256:-prefixed pinned digest must match bare-hex computed digest")
}

// TestProcessResourceDigest_AccessFastPath exercises the no-download fast
// path: whenever checksum mode is Require, ProcessResourceDigest
// MUST pin the resource digest from what the source advertises without hashing
// the body itself. The server backing every subtest here refuses GET on the
// artifact path so a body download would fail the test — proving the
// processor really skips it.
func TestProcessResourceDigest_AccessFastPath(t *testing.T) {
	t.Parallel()
	content := []byte("access-side pin from source")
	sha256 := godigest.FromBytes(content).Encoded()
	sha512 := shaHex(content, crypto.SHA512)
	sha1 := shaHex(content, crypto.SHA1)

	// noBodyGET returns 500 on GET so a fast-path bug (falling through to
	// download) surfaces as an obvious failure, not silent SHA-256 recompute.
	noBodyGET := func(headers map[string]string) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			for k, v := range headers {
				w.Header().Set(k, v)
			}
			if r.Method != http.MethodHead {
				http.Error(w, "fast path must not download the body", http.StatusInternalServerError)
				return
			}
			w.WriteHeader(http.StatusOK)
		})
	}

	// checksumFileServer advertises no checksum header, serves sidecar at
	// /resource.sha256 (404 when empty) and content at /resource. It counts the
	// body requests of /resource and records the Authorization of the sidecar request.
	type checksumFileServer struct {
		*httptest.Server
		bodyGETs  atomic.Int32
		sidecarAu atomic.Value
	}
	newChecksumFileServer := func(t *testing.T, sidecar string) *checksumFileServer {
		t.Helper()
		s := &checksumFileServer{}
		s.Server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			switch {
			case r.URL.Path == "/resource.sha256":
				s.sidecarAu.Store(r.Header.Get("Authorization") + "|" + r.URL.RawQuery)
				if sidecar == "" {
					http.NotFound(w, r)
					return
				}
				_, _ = io.WriteString(w, sidecar)
			case r.URL.Path == "/resource" && r.Method != http.MethodHead:
				s.bodyGETs.Add(1)
				_, _ = w.Write(content)
			default:
				w.WriteHeader(http.StatusOK)
			}
		}))
		t.Cleanup(s.Close)
		return s
	}
	checksumRepo := func(srv *httptest.Server, mode checksumhttpv1alpha1.ChecksumMode) *repository.ResourceRepository {
		enabled := true
		return repository.NewResourceRepository(repository.WithHTTPClient(srv.Client()),
			repository.WithChecksumConfig(&checksumhttpv1alpha1.Config{Mode: mode, ChecksumFile: &enabled}))
	}

	t.Run("checksum file is opt-in and ignored by default", func(t *testing.T) {
		t.Parallel()
		srv := newChecksumFileServer(t, strings.Repeat("0", 64))
		repo := repository.NewResourceRepository(repository.WithHTTPClient(srv.Client()),
			repository.WithChecksumConfig(&checksumhttpv1alpha1.Config{Mode: checksumhttpv1alpha1.ChecksumModePrefer}))
		processed, err := repo.ProcessResourceDigest(t.Context(),
			wgetResource(t, srv.URL, map[string]any{"url": srv.URL + "/resource"}), nil)
		require.NoError(t, err)
		require.NotNil(t, processed.Digest)
		assert.Equal(t, sha256, processed.Digest.Value, "default config must hash the body instead of trusting .sha256")
		assert.Equal(t, int32(1), srv.bodyGETs.Load())
		assert.Nil(t, srv.sidecarAu.Load(), "the checksum file must not be requested when not opted in")
	})

	for _, mode := range []checksumhttpv1alpha1.ChecksumMode{checksumhttpv1alpha1.ChecksumModePrefer, checksumhttpv1alpha1.ChecksumModeRequire} {
		t.Run("SHA-256 checksum file pins without a body download/"+string(mode), func(t *testing.T) {
			t.Parallel()
			srv := newChecksumFileServer(t, strings.ToUpper(sha256)+"  resource\n")
			creds := &credv1.WgetCredentials{
				Type:     runtime.NewVersionedType(credv1.WgetCredentialsType, credv1.Version),
				Username: "user",
				Password: "pass",
			}
			resource := wgetResource(t, srv.URL, map[string]any{"url": srv.URL + "/resource?token=x"})
			repo := checksumRepo(srv.Server, mode)
			processed, err := repo.ProcessResourceDigest(t.Context(), resource, creds)
			require.NoError(t, err)
			require.NotNil(t, processed.Digest)
			assert.Equal(t, "SHA-256", processed.Digest.HashAlgorithm)
			assert.Equal(t, sha256, processed.Digest.Value)
			assert.Equal(t, "Basic dXNlcjpwYXNz|token=x", srv.sidecarAu.Load(),
				"the checksum file is requested with the artifact's credentials and query")
			resource.Digest = processed.Digest.DeepCopy()
			resource.Digest.Value = strings.Repeat("0", 64)
			_, err = repo.ProcessResourceDigest(t.Context(), resource, creds)
			require.ErrorContains(t, err, "does not match source-advertised")
			assert.Zero(t, srv.bodyGETs.Load(), "the artifact body must not be downloaded")
		})
	}

	t.Run("non-GET access does not use the checksum file", func(t *testing.T) {
		t.Parallel()
		srv := newChecksumFileServer(t, strings.Repeat("0", 64))
		resource := wgetResource(t, srv.URL, map[string]any{"verb": http.MethodPost})
		processed, err := checksumRepo(srv.Server, checksumhttpv1alpha1.ChecksumModePrefer).ProcessResourceDigest(t.Context(), resource, nil)
		require.NoError(t, err)
		require.NotNil(t, processed.Digest)
		assert.Equal(t, sha256, processed.Digest.Value)
		_, err = checksumRepo(srv.Server, checksumhttpv1alpha1.ChecksumModeRequire).ProcessResourceDigest(t.Context(), resource, nil)
		require.ErrorContains(t, err, "cannot peek HTTP method")
		assert.Equal(t, int32(1), srv.bodyGETs.Load())
		assert.Nil(t, srv.sidecarAu.Load(), "the checksum file must not be requested")
	})

	for name, sidecar := range map[string]string{
		"a missing checksum file falls back to downloading":   "",
		"a malformed checksum file falls back to downloading": "not-a-digest\n",
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			srv := newChecksumFileServer(t, sidecar)
			processed, err := checksumRepo(srv.Server, checksumhttpv1alpha1.ChecksumModePrefer).ProcessResourceDigest(t.Context(),
				wgetResource(t, srv.URL, map[string]any{"url": srv.URL + "/resource"}), nil)
			require.NoError(t, err)
			require.NotNil(t, processed.Digest)
			assert.Equal(t, sha256, processed.Digest.Value)
			assert.Equal(t, int32(1), srv.bodyGETs.Load())
		})
	}

	t.Run("SHA-256 header pins the resource digest without a body download", func(t *testing.T) {
		t.Parallel()
		server := httptest.NewServer(noBodyGET(map[string]string{"x-checksum-sha256": sha256}))
		defer server.Close()

		cfg := &checksumhttpv1alpha1.Config{
			Mode: checksumhttpv1alpha1.ChecksumModeRequire,
		}
		repo := repository.NewResourceRepository(repository.WithHTTPClient(server.Client()),
			repository.WithChecksumConfig(cfg),
		)
		processed, err := repo.ProcessResourceDigest(t.Context(),
			wgetResource(t, server.URL, map[string]any{"url": server.URL + "/resource"}), nil)
		require.NoError(t, err)
		require.NotNil(t, processed.Digest)
		assert.Equal(t, "SHA-256", processed.Digest.HashAlgorithm)
		assert.Equal(t, "genericBlobDigest/v1", processed.Digest.NormalisationAlgorithm)
		assert.Equal(t, sha256, processed.Digest.Value)
	})

	t.Run("SHA-512 header pins the resource digest without a body download", func(t *testing.T) {
		t.Parallel()
		server := httptest.NewServer(noBodyGET(map[string]string{"x-checksum-sha512": sha512}))
		defer server.Close()

		repo := repository.NewResourceRepository(repository.WithHTTPClient(server.Client()),
			repository.WithChecksumConfig(&checksumhttpv1alpha1.Config{Mode: checksumhttpv1alpha1.ChecksumModeRequire}),
		)
		processed, err := repo.ProcessResourceDigest(t.Context(),
			wgetResource(t, server.URL, map[string]any{"url": server.URL + "/resource"}), nil)
		require.NoError(t, err)
		require.NotNil(t, processed.Digest)
		assert.Equal(t, "SHA-512", processed.Digest.HashAlgorithm)
		assert.Equal(t, sha512, processed.Digest.Value)
	})

	t.Run("Require aborts when only a weak (SHA-1) digest is advertised", func(t *testing.T) {
		t.Parallel()
		// The access-side pin becomes the resource digest, which OCM/OCI
		// storage accepts only as SHA-256. A source advertising only SHA-1 has
		// no usable pin, so Require must abort rather than leak SHA-1 into the
		// descriptor (which would make the component un-transferable by value).

		server := httptest.NewServer(noBodyGET(map[string]string{"x-checksum-sha1": sha1}))
		defer server.Close()

		cfg := &checksumhttpv1alpha1.Config{
			Mode: checksumhttpv1alpha1.ChecksumModeRequire,
		}
		repo := repository.NewResourceRepository(repository.WithHTTPClient(server.Client()),
			repository.WithChecksumConfig(cfg),
		)
		_, err := repo.ProcessResourceDigest(t.Context(),
			wgetResource(t, server.URL, map[string]any{"url": server.URL + "/resource"}), nil)
		require.Error(t, err)
		assert.Contains(t, err.Error(), "no advertised checksum")
	})

	t.Run("Prefer falls back to SHA-256 download when only a weak digest is advertised", func(t *testing.T) {
		t.Parallel()
		// Under Prefer, a SHA-1/MD5-only source is treated as "not advertised"
		// on the access fast path, so the processor downloads the body and pins
		// SHA-256 — keeping the descriptor transferable by value.

		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("X-Checksum-Sha1", sha1)
			if r.Method != http.MethodHead {
				_, _ = w.Write(content)
			}
		}))
		defer server.Close()

		repo := repository.NewResourceRepository(repository.WithHTTPClient(server.Client()),
			repository.WithChecksumConfig(&checksumhttpv1alpha1.Config{Mode: checksumhttpv1alpha1.ChecksumModePrefer}),
		)
		processed, err := repo.ProcessResourceDigest(t.Context(),
			wgetResource(t, server.URL, map[string]any{"url": server.URL + "/resource"}), nil)
		require.NoError(t, err)
		require.NotNil(t, processed.Digest)
		assert.Equal(t, "SHA-256", processed.Digest.HashAlgorithm)
		assert.Equal(t, sha256, processed.Digest.Value)
	})

	t.Run("SHA-256 preferred over SHA-1 when both are advertised", func(t *testing.T) {
		t.Parallel()
		server := httptest.NewServer(noBodyGET(map[string]string{
			"x-checksum-sha1":   sha1,
			"x-checksum-sha256": sha256,
		}))
		defer server.Close()

		cfg := &checksumhttpv1alpha1.Config{
			Mode: checksumhttpv1alpha1.ChecksumModeRequire,
		}
		repo := repository.NewResourceRepository(repository.WithHTTPClient(server.Client()),
			repository.WithChecksumConfig(cfg),
		)
		processed, err := repo.ProcessResourceDigest(t.Context(),
			wgetResource(t, server.URL, map[string]any{"url": server.URL + "/resource"}), nil)
		require.NoError(t, err)
		require.Equal(t, "SHA-256", processed.Digest.HashAlgorithm)
		assert.Equal(t, sha256, processed.Digest.Value)
	})

	t.Run("missing advertised digest with onMissing=fail aborts without downloading", func(t *testing.T) {
		t.Parallel()
		server := httptest.NewServer(noBodyGET(nil))
		defer server.Close()

		cfg := &checksumhttpv1alpha1.Config{
			Mode: checksumhttpv1alpha1.ChecksumModeRequire,
		}
		repo := repository.NewResourceRepository(repository.WithHTTPClient(server.Client()),
			repository.WithChecksumConfig(cfg),
		)
		_, err := repo.ProcessResourceDigest(t.Context(),
			wgetResource(t, server.URL, map[string]any{"url": server.URL + "/resource"}), nil)
		require.Error(t, err)
		assert.Contains(t, err.Error(), "no advertised checksum")
	})

	t.Run("pinned digest of a matching algorithm passes; mismatch fails", func(t *testing.T) {
		t.Parallel()
		server := httptest.NewServer(noBodyGET(map[string]string{"x-checksum-sha256": sha256}))
		defer server.Close()

		cfg := &checksumhttpv1alpha1.Config{
			Mode: checksumhttpv1alpha1.ChecksumModeRequire,
		}
		repo := repository.NewResourceRepository(repository.WithHTTPClient(server.Client()),
			repository.WithChecksumConfig(cfg),
		)

		// Matching pin: succeeds.
		resource := wgetResource(t, server.URL, map[string]any{"url": server.URL + "/resource"})
		resource.Digest = &descruntime.Digest{
			HashAlgorithm:          "SHA-256",
			NormalisationAlgorithm: "genericBlobDigest/v1",
			Value:                  "sha256:" + sha256,
		}
		_, err := repo.ProcessResourceDigest(t.Context(), resource, nil)
		require.NoError(t, err, "matching sha256 pin must be accepted on the fast path")

		// Mismatched pin: hard error.
		resource.Digest.Value = strings.Repeat("0", 64)
		_, err = repo.ProcessResourceDigest(t.Context(), resource, nil)
		require.Error(t, err)
		assert.Contains(t, err.Error(), "does not match source-advertised")
	})
}

// TestDownloadResource_ChecksumPolicy proves the by-value transfer path
// (DownloadResource) enforces the configured checksum policy over the
// transferred bytes, not just the target-side SHA-256 re-hash.
func TestDownloadResource_ChecksumPolicy(t *testing.T) {
	t.Parallel()
	content := []byte("transfer me by value")
	sha256 := godigest.FromBytes(content).Encoded()

	t.Run("Require verifies the advertised checksum over the downloaded bytes", func(t *testing.T) {
		t.Parallel()
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("X-Checksum-Sha256", sha256)
			_, _ = w.Write(content)
		}))
		defer server.Close()

		repo := repository.NewResourceRepository(repository.WithHTTPClient(server.Client()),
			repository.WithChecksumConfig(&checksumhttpv1alpha1.Config{Mode: checksumhttpv1alpha1.ChecksumModeRequire}))
		b, err := repo.DownloadResource(t.Context(),
			wgetResource(t, server.URL, map[string]any{"url": server.URL + "/resource"}), nil)
		require.NoError(t, err)
		assert.Equal(t, content, readBlob(t, b))
	})

	t.Run("Require aborts a transfer whose advertised checksum mismatches the bytes", func(t *testing.T) {
		t.Parallel()
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("X-Checksum-Sha256", strings.Repeat("0", 64))
			_, _ = w.Write(content)
		}))
		defer server.Close()

		repo := repository.NewResourceRepository(repository.WithHTTPClient(server.Client()),
			repository.WithChecksumConfig(&checksumhttpv1alpha1.Config{Mode: checksumhttpv1alpha1.ChecksumModeRequire}))
		b, err := repo.DownloadResource(t.Context(),
			wgetResource(t, server.URL, map[string]any{"url": server.URL + "/resource"}), nil)
		require.NoError(t, err, "a mismatch can only be detected once the bytes are read")

		rc, err := b.ReadCloser()
		require.NoError(t, err)
		_, readErr := io.ReadAll(rc)
		require.Error(t, readErr)
		assert.Contains(t, readErr.Error(), "checksum verification failed")
		closeErr := rc.Close()
		require.Error(t, closeErr)
		assert.Contains(t, closeErr.Error(), "checksum verification failed")
	})

	t.Run("Require aborts a transfer when no checksum is advertised", func(t *testing.T) {
		t.Parallel()
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			_, _ = w.Write(content)
		}))
		defer server.Close()

		repo := repository.NewResourceRepository(repository.WithHTTPClient(server.Client()),
			repository.WithChecksumConfig(&checksumhttpv1alpha1.Config{Mode: checksumhttpv1alpha1.ChecksumModeRequire}))
		b, err := repo.DownloadResource(t.Context(),
			wgetResource(t, server.URL, map[string]any{"url": server.URL + "/resource"}), nil)
		require.NoError(t, err)

		rc, err := b.ReadCloser()
		require.NoError(t, err)
		n, err := rc.Read(make([]byte, len(content)))
		require.Error(t, err, "Require must not transfer bytes with no source-advertised checksum")
		assert.Contains(t, err.Error(), "checksum verification failed")
		assert.Zero(t, n)
		require.NoError(t, rc.Close())
	})

	t.Run("Skip performs no verification", func(t *testing.T) {
		t.Parallel()
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			_, _ = w.Write(content)
		}))
		defer server.Close()

		repo := repository.NewResourceRepository(repository.WithHTTPClient(server.Client()),
			repository.WithChecksumConfig(&checksumhttpv1alpha1.Config{Mode: checksumhttpv1alpha1.ChecksumModeSkip}))
		b, err := repo.DownloadResource(t.Context(),
			wgetResource(t, server.URL, map[string]any{"url": server.URL + "/resource"}), nil)
		require.NoError(t, err)
		assert.Equal(t, content, readBlob(t, b))
	})
}

// TestProcessResourceDigest_PeekRedirectSafety proves the HEAD fast path never
// forwards the Authorization header across an origin-changing redirect and
// mirrors the access spec's representation-selecting headers.
func TestProcessResourceDigest_PeekRedirectSafety(t *testing.T) {
	t.Parallel()
	content := []byte("peek redirect safety")
	sha256 := godigest.FromBytes(content).Encoded()

	t.Run("credentialed HEAD does not follow a redirect that would leak Authorization", func(t *testing.T) {
		t.Parallel()
		var leaked, downstreamHit bool
		var checksumFileGETs atomic.Int32
		// downstream records whether the redirect was followed and whether
		// Authorization survived it.
		downstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			downstreamHit = true
			if r.Header.Get("Authorization") != "" {
				leaked = true
			}
			w.Header().Set("X-Checksum-Sha256", sha256)
			w.WriteHeader(http.StatusOK)
		}))
		defer downstream.Close()

		origin := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.URL.Path == "/resource.sha256" {
				checksumFileGETs.Add(1)
			}
			http.Redirect(w, r, downstream.URL+"/elsewhere", http.StatusFound)
		}))
		defer origin.Close()

		enabled := true
		repo := repository.NewResourceRepository(repository.WithHTTPClient(downstream.Client()),
			repository.WithChecksumConfig(&checksumhttpv1alpha1.Config{
				Mode:         checksumhttpv1alpha1.ChecksumModeRequire,
				ChecksumFile: &enabled,
			}))
		creds := &credv1.WgetCredentials{
			Type:          runtime.NewVersionedType(credv1.WgetCredentialsType, credv1.Version),
			IdentityToken: "secret-token",
		}
		// The origin only redirects, never advertises a checksum; a
		// credential-safe peek must stop at the redirect and report "nothing
		// advertised", so Require aborts — and Authorization must never reach
		// the downstream origin.
		_, err := repo.ProcessResourceDigest(t.Context(),
			wgetResource(t, origin.URL, map[string]any{"url": origin.URL + "/resource"}), creds)
		require.Error(t, err)
		assert.Contains(t, err.Error(), "no advertised checksum")
		assert.False(t, leaked, "Authorization must not be forwarded across an origin-changing redirect")
		assert.False(t, downstreamHit, "a credentialed peek must refuse the redirect rather than follow it")
		assert.Zero(t, checksumFileGETs.Load(), "a refused HEAD redirect must skip the checksum-file request")
	})

	t.Run("HEAD mirrors representation-selecting headers from the access spec", func(t *testing.T) {
		t.Parallel()
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.Method != http.MethodHead {
				http.Error(w, "fast path must not download the body", http.StatusInternalServerError)
				return
			}
			// The advertised checksum is served only to the selected variant.
			if r.Header.Get("Accept") == "application/vnd.custom" {
				w.Header().Set("X-Checksum-Sha256", sha256)
			}
			w.WriteHeader(http.StatusOK)
		}))
		defer server.Close()

		repo := repository.NewResourceRepository(repository.WithHTTPClient(server.Client()),
			repository.WithChecksumConfig(&checksumhttpv1alpha1.Config{Mode: checksumhttpv1alpha1.ChecksumModeRequire}))
		resource := wgetResource(t, server.URL, map[string]any{
			"url":    server.URL + "/resource",
			"header": map[string][]string{"Accept": {"application/vnd.custom"}},
		})
		processed, err := repo.ProcessResourceDigest(t.Context(), resource, nil)
		require.NoError(t, err, "HEAD must carry the access spec's Accept header to select the variant")
		require.NotNil(t, processed.Digest)
		assert.Equal(t, sha256, processed.Digest.Value)
	})
}

// shaHex hashes b with the given algorithm and returns lowercase hex.
func shaHex(b []byte, h crypto.Hash) string {
	hh := h.New()
	_, _ = hh.Write(b)
	return hex.EncodeToString(hh.Sum(nil))
}
