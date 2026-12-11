package credentials

import (
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"sync/atomic"
	"testing"

	"github.com/oras-project/oras-go/v3/registry/remote/properties"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	credentialsv1 "ocm.software/open-component-model/bindings/go/oci/spec/credentials/v1"
	identityv1 "ocm.software/open-component-model/bindings/go/oci/spec/identity/v1"
	ociv1 "ocm.software/open-component-model/bindings/go/oci/spec/repository/v1/oci"
)

const testUserAgent = "ocm-test-agent"

func TestAuthClientTokenFlow(t *testing.T) {
	const (
		username = "testuser"
		password = "testpass"
		token    = "abc"
	)

	var tokenRequests, registryRequests atomic.Int32
	mux := http.NewServeMux()
	srv := httptest.NewServer(mux)
	t.Cleanup(srv.Close)

	mux.HandleFunc("/token", func(w http.ResponseWriter, r *http.Request) {
		tokenRequests.Add(1)
		// Basic credentials must use the distribution token flow (GET), not OAuth2 (POST).
		assert.Equal(t, http.MethodGet, r.Method)
		assert.Equal(t, testUserAgent, r.Header.Get("User-Agent"))
		u, p, ok := r.BasicAuth()
		assert.True(t, ok, "token request must carry basic auth")
		assert.Equal(t, username, u)
		assert.Equal(t, password, p)
		assert.Equal(t, "test", r.URL.Query().Get("service"))
		w.Header().Set("Content-Type", "application/json")
		_, err := w.Write([]byte(`{"token":"` + token + `"}`))
		assert.NoError(t, err)
	})
	mux.HandleFunc("/v2/", func(w http.ResponseWriter, r *http.Request) {
		registryRequests.Add(1)
		assert.Equal(t, testUserAgent, r.Header.Get("User-Agent"))
		if r.Header.Get("Authorization") != "Bearer "+token {
			w.Header().Set("WWW-Authenticate", `Bearer realm="`+srv.URL+`/token",service="test"`)
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		w.WriteHeader(http.StatusOK)
	})

	srvURL, err := url.Parse(srv.URL)
	require.NoError(t, err)
	host, port, err := net.SplitHostPort(srvURL.Host)
	require.NoError(t, err)

	client := AuthClient(srv.Client(),
		&identityv1.OCIRegistryIdentity{Hostname: host, Port: port},
		&credentialsv1.OCICredentials{Username: username, Password: password},
		testUserAgent,
	)

	get := func() {
		req, err := http.NewRequestWithContext(t.Context(), http.MethodGet, srv.URL+"/v2/", nil)
		require.NoError(t, err)
		resp, err := client.Do(req)
		require.NoError(t, err)
		require.NoError(t, resp.Body.Close())
		require.Equal(t, http.StatusOK, resp.StatusCode)
	}

	// The first request is challenged, fetches a token and retries with it.
	get()
	require.Equal(t, int32(1), tokenRequests.Load())
	require.Equal(t, int32(2), registryRequests.Load())

	// The second request reuses the cached token.
	get()
	require.Equal(t, int32(1), tokenRequests.Load())
	require.Equal(t, int32(3), registryRequests.Load())
}

func TestAuthClientPortMatching(t *testing.T) {
	creds := &credentialsv1.OCICredentials{Username: "user", Password: "pass"}

	tests := []struct {
		name     string
		baseURL  string
		matching []string
		other    []string
	}{
		{
			name:     "portless identity matches the hostname on any port",
			baseURL:  "ghcr.io",
			matching: []string{"ghcr.io", "ghcr.io:443", "ghcr.io:5000"},
			other:    []string{"other.io"},
		},
		{
			name:     "scheme without port yields a portless identity",
			baseURL:  "https://ghcr.io",
			matching: []string{"ghcr.io", "ghcr.io:443", "ghcr.io:5000"},
			other:    []string{"other.io"},
		},
		{
			name:     "identity with port matches only that port",
			baseURL:  "ghcr.io:5000",
			matching: []string{"ghcr.io:5000"},
			other:    []string{"ghcr.io", "ghcr.io:443"},
		},
		{
			name:     "portless IPv6 identity matches the address on any port",
			baseURL:  "[::1]",
			matching: []string{"[::1]", "[::1]:5000"},
			other:    []string{"[::2]"},
		},
		{
			name:     "IPv6 identity with port matches only that port",
			baseURL:  "[::1]:5000",
			matching: []string{"[::1]:5000"},
			other:    []string{"[::1]"},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			identity, err := identityv1.OCIRegistryIdentityFromOCIRepository(&ociv1.Repository{BaseUrl: tt.baseURL})
			require.NoError(t, err)
			client := AuthClient(http.DefaultClient, identity, creds, testUserAgent)

			for _, registry := range tt.matching {
				cred, err := client.CredentialFunc(t.Context(), properties.Resource{Registry: registry})
				require.NoError(t, err)
				require.Equal(t, MapCredentials(creds), cred, "expected credential for %q", registry)
			}
			for _, registry := range tt.other {
				cred, err := client.CredentialFunc(t.Context(), properties.Resource{Registry: registry})
				require.NoError(t, err)
				require.Empty(t, cred, "expected no credential for %q", registry)
			}
		})
	}
}
