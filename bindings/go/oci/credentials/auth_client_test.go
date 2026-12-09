package credentials

import (
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"sync/atomic"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	credentialsv1 "ocm.software/open-component-model/bindings/go/oci/spec/credentials/v1"
	identityv1 "ocm.software/open-component-model/bindings/go/oci/spec/identity/v1"
)

const testUserAgent = "ocm-test-agent"

func TestAuthClient(t *testing.T) {
	httpClient := &http.Client{}
	client := AuthClient(httpClient, &identityv1.OCIRegistryIdentity{Hostname: "example.com"}, &credentialsv1.OCICredentials{}, testUserAgent)

	require.NotNil(t, client)
	assert.NotNil(t, client.Cache)
	assert.NotNil(t, client.CredentialFunc)
	assert.NotNil(t, client.TokenFetcher)
	assert.Same(t, httpClient, client.Client)
	assert.Equal(t, []string{testUserAgent}, client.Header["User-Agent"])
}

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

	for _, name := range []string{"first request fetches token", "second request reuses cached token"} {
		t.Run(name, func(t *testing.T) {
			req, err := http.NewRequestWithContext(t.Context(), http.MethodGet, srv.URL+"/v2/", nil)
			require.NoError(t, err)
			resp, err := client.Do(req)
			require.NoError(t, err)
			t.Cleanup(func() { _ = resp.Body.Close() })
			assert.Equal(t, http.StatusOK, resp.StatusCode)
			assert.Equal(t, int32(1), tokenRequests.Load())
		})
	}
	// 401 challenge + authorized retry for the first request, cached token for the second.
	assert.Equal(t, int32(3), registryRequests.Load())
}
