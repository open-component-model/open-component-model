package apiclient_test

import (
	"context"
	"encoding/pem"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"testing"

	"github.com/stretchr/testify/require"

	genericv1 "ocm.software/open-component-model/bindings/go/configuration/generic/v1/spec"
	"ocm.software/open-component-model/bindings/go/credentials"
	credentialsv1 "ocm.software/open-component-model/bindings/go/credentials/spec/config/v1"
	odgv2 "ocm.software/open-component-model/bindings/go/kubernetes/controller/api/odg/v2"
	"ocm.software/open-component-model/bindings/go/kubernetes/controller/internal/ocmplugins"
	"ocm.software/open-component-model/bindings/go/kubernetes/controller/internal/odg/apiclient"
	clientv1alpha1 "ocm.software/open-component-model/bindings/go/kubernetes/controller/internal/odg/spec/client/v1alpha1"
	identityv1 "ocm.software/open-component-model/bindings/go/kubernetes/controller/internal/odg/spec/identity/v1"
	"ocm.software/open-component-model/bindings/go/plugin/manager"
	"ocm.software/open-component-model/bindings/go/runtime"
)

const userAgent = "ocm-test-client"

// seen is what the service saw of a request.
type seen struct {
	Method, Path, RawQuery string
	Authorization          []string
	UserAgent              string
}

// recorder answers every list of scan policies with an empty page and keeps what it saw.
type recorder struct {
	mu       sync.Mutex
	requests []seen
}

func (r *recorder) ServeHTTP(w http.ResponseWriter, req *http.Request) {
	r.mu.Lock()
	r.requests = append(r.requests, seen{
		Method: req.Method, Path: req.URL.Path, RawQuery: req.URL.RawQuery,
		Authorization: req.Header.Values("Authorization"), UserAgent: req.Header.Get("User-Agent"),
	})
	r.mu.Unlock()
	w.Header().Set("Content-Type", "application/json")
	_, _ = w.Write([]byte(`{"policies":[],"next_page_token":""}`))
}

func (r *recorder) last(t *testing.T) seen {
	t.Helper()
	r.mu.Lock()
	defer r.mu.Unlock()
	require.NotEmpty(t, r.requests)
	return r.requests[len(r.requests)-1]
}

func (r *recorder) count() int {
	r.mu.Lock()
	defer r.mu.Unlock()
	return len(r.requests)
}

// resolver resolves the credentials given for one identity and counts how often it is asked.
type resolver struct {
	identity   runtime.Identity
	properties map[string]string
	err        error
	asked      int
}

func (r *resolver) Resolve(_ context.Context, identity runtime.Identity) (runtime.Typed, error) {
	r.asked++
	if r.err != nil {
		return nil, r.err
	}
	if !identity.Equal(r.identity) {
		return nil, credentials.ErrNotFound
	}
	return &credentialsv1.DirectCredentials{
		Type:       runtime.NewVersionedType(credentialsv1.CredentialsType, credentialsv1.Version),
		Properties: r.properties,
	}, nil
}

// forEndpoint returns a resolver with the given properties for the ODG identity of the endpoint.
func forEndpoint(t *testing.T, endpoint string, properties map[string]string) *resolver {
	t.Helper()
	identity, err := identityv1.ODG(endpoint)
	require.NoError(t, err)
	return &resolver{identity: identity, properties: properties}
}

func config(endpoint string) *clientv1alpha1.Config {
	return &clientv1alpha1.Config{Endpoint: endpoint, ClusterID: "kind"}
}

// list sends one request with the client and returns what the service saw of it.
func list(t *testing.T, client odgv2.ClientWithResponsesInterface, service *recorder) seen {
	t.Helper()
	response, err := client.ListScanPoliciesWithResponse(t.Context(), &odgv2.ListScanPoliciesParams{OriginCluster: new("kind")})
	require.NoError(t, err)
	require.Equal(t, http.StatusOK, response.StatusCode())
	require.NotNil(t, response.JSON200)
	return service.last(t)
}

func TestNew(t *testing.T) {
	t.Run("without credentials a request carries no token", func(t *testing.T) {
		r := require.New(t)
		service := &recorder{}
		server := httptest.NewServer(service)
		t.Cleanup(server.Close)

		for name, creds := range map[string]credentials.Resolver{
			"no resolver":             nil,
			"nothing for the service": &resolver{},
			"a credential for another service": forEndpoint(t, "http://elsewhere.example.org:8082", map[string]string{
				identityv1.CredentialBearerToken: "token-of-another-service",
			}),
		} {
			client, err := apiclient.New(t.Context(), config(server.URL), nil, creds, userAgent)
			r.NoError(err, name)
			got := list(t, client, service)
			r.Empty(got.Authorization, name)
			r.Equal(userAgent, got.UserAgent, name)
			r.Equal(http.MethodGet, got.Method)
			r.Equal("/api/v2/scan-policies", got.Path)
			r.Equal("origin_cluster=kind", got.RawQuery)
		}
	})

	t.Run("a token from the credentials", func(t *testing.T) {
		r := require.New(t)
		service := &recorder{}
		server := httptest.NewServer(service)
		t.Cleanup(server.Close)

		creds := forEndpoint(t, server.URL, map[string]string{identityv1.CredentialBearerToken: "value-from-the-configuration"})
		// A trailing slash and a path of the endpoint are no part of the identity.
		client, err := apiclient.New(t.Context(), config(server.URL+"/"), nil, creds, userAgent)
		r.NoError(err)

		for range 3 {
			got := list(t, client, service)
			r.Equal([]string{"Bearer value-from-the-configuration"}, got.Authorization)
			r.Equal(userAgent, got.UserAgent)
			r.Equal("/api/v2/scan-policies", got.Path)
		}
		r.Equal(1, creds.asked, "the credential is resolved once, not per request")
	})

	t.Run("a token file is read again for every request", func(t *testing.T) {
		r := require.New(t)
		service := &recorder{}
		server := httptest.NewServer(service)
		t.Cleanup(server.Close)

		path := filepath.Join(t.TempDir(), "token")
		r.NoError(os.WriteFile(path, []byte("first-projected-value\n"), 0o600))
		creds := forEndpoint(t, server.URL, map[string]string{identityv1.CredentialBearerTokenFile: path})
		client, err := apiclient.New(t.Context(), config(server.URL), nil, creds, userAgent)
		r.NoError(err)

		r.Equal([]string{"Bearer first-projected-value"}, list(t, client, service).Authorization)

		// The kubelet rotates a projected token in place.
		r.NoError(os.WriteFile(path, []byte("second-projected-value"), 0o600))
		r.Equal([]string{"Bearer second-projected-value"}, list(t, client, service).Authorization)
		r.Equal(1, creds.asked)

		// Without the token no request is sent: a 401 would hide the cause.
		sent := service.count()
		r.NoError(os.WriteFile(path, []byte(" \n"), 0o600))
		_, err = client.ListScanPoliciesWithResponse(t.Context(), nil)
		r.ErrorContains(err, "is empty")
		r.NoError(os.Remove(path))
		_, err = client.ListScanPoliciesWithResponse(t.Context(), nil)
		r.ErrorIs(err, os.ErrNotExist)
		r.Equal(sent, service.count())

		r.NoError(os.WriteFile(path, []byte("third-projected-value"), 0o600))
		r.Equal([]string{"Bearer third-projected-value"}, list(t, client, service).Authorization)
	})

	t.Run("a transport wrapper sees the request as it is sent", func(t *testing.T) {
		r := require.New(t)
		service := &recorder{}
		server := httptest.NewServer(service)
		t.Cleanup(server.Close)

		var wrapped []seen
		creds := forEndpoint(t, server.URL, map[string]string{identityv1.CredentialBearerToken: "value-from-the-configuration"})
		client, err := apiclient.New(t.Context(), config(server.URL), nil, creds, userAgent,
			apiclient.WithTransportWrapper(func(next http.RoundTripper) http.RoundTripper {
				return roundTripper(func(req *http.Request) (*http.Response, error) {
					wrapped = append(wrapped, seen{Path: req.URL.Path, Authorization: req.Header.Values("Authorization")})
					return next.RoundTrip(req)
				})
			}))
		r.NoError(err)

		got := list(t, client, service)
		r.Equal(userAgent, got.UserAgent, "the wrapper is around the client, not instead of it")
		r.Equal([]seen{{Path: "/api/v2/scan-policies", Authorization: []string{"Bearer value-from-the-configuration"}}}, wrapped)
	})
}

type roundTripper func(*http.Request) (*http.Response, error)

func (f roundTripper) RoundTrip(req *http.Request) (*http.Response, error) {
	return f(req)
}

func TestNewRejects(t *testing.T) {
	const endpoint = "http://odg.example.org:8082"
	failing := errors.New("the credential repository is away")

	tests := []struct {
		name    string
		cfg     *clientv1alpha1.Config
		generic string
		creds   credentials.Resolver
		wantErr string
	}{
		{name: "no configuration", wantErr: "configuration of the Open Delivery Gear client is required"},
		{name: "no endpoint", cfg: &clientv1alpha1.Config{ClusterID: "kind"}, wantErr: "endpoint is required"},
		{name: "no cluster id", cfg: &clientv1alpha1.Config{Endpoint: endpoint}, wantErr: "clusterID is required"},
		{
			name: "invalid http configuration",
			cfg:  config(endpoint),
			generic: `
type: generic.config.ocm.software/v1
configurations:
  - type: http.config.ocm.software/v1alpha1
    timeout: -5s
`,
			wantErr: "invalid http configuration",
		},
		{name: "credentials that cannot be resolved", cfg: config(endpoint), creds: &resolver{err: failing}, wantErr: "the credential repository is away"},
		{
			name:    "a credential without a token",
			cfg:     config(endpoint),
			creds:   forEndpoint(t, endpoint, map[string]string{"username": "someone"}),
			wantErr: "one of the properties bearerToken and bearerTokenFile is required",
		},
		{
			name: "a token and a token file",
			cfg:  config(endpoint),
			creds: forEndpoint(t, endpoint, map[string]string{
				identityv1.CredentialBearerToken:     "value-from-the-configuration",
				identityv1.CredentialBearerTokenFile: "/var/run/secrets/token",
			}),
			wantErr: "set one of the properties bearerToken and bearerTokenFile, not both",
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			var generic *genericv1.Config
			if tc.generic != "" {
				generic = new(genericv1.Config)
				require.NoError(t, genericv1.Scheme.Decode(strings.NewReader(tc.generic), generic))
			}
			client, err := apiclient.New(t.Context(), tc.cfg, generic, tc.creds, userAgent)
			require.ErrorContains(t, err, tc.wantErr)
			require.Nil(t, client)
		})
	}
}

// TestConfiguredAsTheManagerDoes builds the client from an OCM configuration the way a
// binary does: the token from a credentials.config entry for the ODG identity, resolved
// by the credential graph, and the trust in the certificate of the service from an
// http.config entry for its host.
func TestConfiguredAsTheManagerDoes(t *testing.T) {
	r := require.New(t)
	service := &recorder{}
	server := httptest.NewTLSServer(service)
	t.Cleanup(server.Close)

	dir := t.TempDir()
	rootCA := filepath.Join(dir, "ca.pem")
	r.NoError(os.WriteFile(rootCA, pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: server.Certificate().Raw}), 0o600))
	tokenFile := filepath.Join(dir, "token")
	r.NoError(os.WriteFile(tokenFile, []byte("projected-value"), 0o600))

	host := strings.TrimPrefix(server.URL, "https://")
	hostname, port, found := strings.Cut(host, ":")
	r.True(found)

	entries := func(trust bool) *genericv1.Config {
		document := `
type: generic.config.ocm.software/v1
configurations:
  - type: odg.client.config.ocm.software/v1alpha1
    endpoint: ` + server.URL + `
    clusterID: kind
  - type: credentials.config.ocm.software/v1
    consumers:
      - identity:
          type: ODG/v1
          hostname: ` + hostname + `
          port: "` + port + `"
        credentials:
          - type: Credentials/v1
            properties:
              bearerTokenFile: ` + strconv.Quote(tokenFile) + `
`
		if trust {
			document += `  - type: http.config.ocm.software/v1alpha1
    hosts:
      "` + host + `":
        rootCAsPEMFile: ` + strconv.Quote(rootCA) + `
`
		}
		generic := new(genericv1.Config)
		r.NoError(genericv1.Scheme.Decode(strings.NewReader(document), generic))
		return generic
	}

	build := func(generic *genericv1.Config) odgv2.ClientWithResponsesInterface {
		cfg, err := clientv1alpha1.LookupConfig(generic)
		r.NoError(err)
		plugins := manager.NewPluginManager(t.Context())
		r.NoError(plugins.CredentialTypeRegistry.RegisterInternalCredentialTypeSchemeProvider(identityv1.Provider{}))
		graph, err := ocmplugins.NewCredentialGraph(t.Context(), generic, plugins)
		r.NoError(err)
		client, err := apiclient.New(t.Context(), cfg, generic, graph, userAgent)
		r.NoError(err)
		return client
	}

	got := list(t, build(entries(true)), service)
	r.Equal([]string{"Bearer projected-value"}, got.Authorization)
	r.Equal(userAgent, got.UserAgent)

	// Without the entry the certificate of the service is not trusted.
	sent := service.count()
	_, err := build(entries(false)).ListScanPoliciesWithResponse(t.Context(), nil)
	r.ErrorContains(err, "certificate")
	r.Equal(sent, service.count())
}

// TestDependencies pins what the package may link: it is a part of the manager and of
// the aggregated API server, which are clients of the contract. Neither the database
// driver, nor the parts of the service, nor its telemetry (which links gRPC) belong
// into them.
func TestDependencies(t *testing.T) {
	output, err := exec.CommandContext(t.Context(), "go", "list", "-deps", ".").Output()
	require.NoError(t, err)
	for dependency := range strings.Lines(string(output)) {
		dependency = strings.TrimSpace(dependency)
		for _, forbidden := range []string{
			"jackc/pgx",
			"/internal/odg/store", "/internal/odg/scheduler", "/internal/odg/dispatch", "/internal/odg/service",
			"/internal/odg/telemetry", "/internal/odg/server",
			"google.golang.org/grpc",
			"controller-runtime", "/bindings/go/plugin/manager",
		} {
			require.NotContains(t, dependency, forbidden, "package apiclient must stay a client of the contract")
		}
		require.False(t, strings.HasPrefix(dependency, strings.Join([]string{"k8s", "io/"}, ".")), "package apiclient links %s", dependency)
	}
}
