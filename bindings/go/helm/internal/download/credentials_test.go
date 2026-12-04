package download

import (
	"encoding/base64"
	"encoding/pem"
	"fmt"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"sync"
	"testing"

	"github.com/stretchr/testify/require"

	helmcredsv1 "ocm.software/open-component-model/bindings/go/helm/spec/credentials/v1"
	ocmhttp "ocm.software/open-component-model/bindings/go/http"
	httpv1alpha1 "ocm.software/open-component-model/bindings/go/http/spec/config/v1alpha1"
)

const (
	testUser     = "victim"
	testPassword = "VICTIM-SHARED-REPOSITORY-PASSWORD"
)

// TestNewReadOnlyChartFromRemote_CredentialsStayOnTheRepositoryRegistry covers an index.yaml,
// served by the repository the credentials were resolved for, that places the chart on another
// OCI registry. That registry must be reached without them.
func TestNewReadOnlyChartFromRemote_CredentialsStayOnTheRepositoryRegistry(t *testing.T) {
	for name, opts := range map[string]func(caPEM string) []Option{
		"default client": func(caPEM string) []Option { return []Option{WithCACert(caPEM)} },
		"http config": func(caPEM string) []Option {
			return []Option{WithHTTPConfig(&httpv1alpha1.Config{TLSConfig: httpv1alpha1.TLSConfig{RootCAsPEM: caPEM}})}
		},
	} {
		t.Run(name, func(t *testing.T) {
			r := require.New(t)
			seen, registryHost, _ := challengingRegistry(t)
			repo := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
				if user, pass, ok := req.BasicAuth(); !ok || user != testUser || pass != testPassword {
					http.Error(w, "unauthorized", http.StatusUnauthorized)
					return
				}
				_, _ = fmt.Fprintf(w, "apiVersion: v1\nentries:\n  mychart:\n  - name: mychart\n    version: 0.1.0\n    apiVersion: v2\n    urls:\n    - oci://%s/charts/mychart:0.1.0\n", registryHost)
			}))
			t.Cleanup(repo.Close)

			// httptest signs every TLS server with the same certificate.
			opts := append([]Option{WithCredentials(&helmcredsv1.HelmHTTPCredentials{Username: testUser, Password: testPassword})}, opts(certPEM(repo))...)
			_, err := NewReadOnlyChartFromRemote(t.Context(), repo.URL+"/mychart:0.1.0", t.TempDir(), opts...)
			r.Error(err, "the registry answers 401 to every request")
			r.NotEmpty(seen.all(), "the chart pull must have reached the registry")
			for _, auth := range seen.all() {
				r.Empty(auth, "the repository's credentials must not reach another registry")
			}
		})
	}
}

func TestNewRegistryClient(t *testing.T) {
	tests := []struct {
		name               string
		username, password string
		wantAuth           string
	}{
		{
			name:     "credentials are sent to the registry",
			username: testUser,
			password: testPassword,
			wantAuth: "Basic " + basicAuthHeader(testUser, testPassword),
		},
		{
			name: "no credentials leave the registry unauthenticated",
		},
		{
			name:     "a username without a password is not sent",
			username: testUser,
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			r := require.New(t)
			// The registry client falls back to the logins saved on this machine; none exist here.
			t.Setenv("HELM_CONFIG_HOME", t.TempDir())
			t.Setenv("DOCKER_CONFIG", t.TempDir())
			seen, host, client := challengingRegistry(t)

			regClient, err := newRegistryClient(client, tc.username, tc.password, false)
			r.NoError(err)
			_, err = regClient.Resolve(host + "/charts/mychart:0.1.0")
			r.Error(err, "the registry answers 401 to every request")
			r.NotEmpty(seen.all(), "the registry client must have reached the host")
			r.Equal(tc.wantAuth, seen.last())
		})
	}
}

func TestSameRegistry(t *testing.T) {
	tests := []struct {
		name         string
		helmRepo     string
		resolvedRepo string
		want         bool
	}{
		{name: "oci repository", helmRepo: "oci://registry.example.com/charts/mychart:1.0.0", resolvedRepo: "oci://registry.example.com/charts/mychart:1.0.0", want: true},
		{name: "index and oci chart on one host", helmRepo: "https://repo.example.com/charts/mychart:1.0.0", resolvedRepo: "oci://repo.example.com/charts/mychart:1.0.0", want: true},
		{name: "chart on another registry", helmRepo: "https://repo.example.com/charts/mychart:1.0.0", resolvedRepo: "oci://upstream.invalid/charts/mychart:1.0.0"},
		{name: "a port distinguishes registries", helmRepo: "https://repo.example.com:8443/charts/mychart:1.0.0", resolvedRepo: "oci://repo.example.com:9999/charts/mychart:1.0.0"},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			r := require.New(t)
			got, err := sameRegistry(tc.helmRepo, tc.resolvedRepo)
			r.NoError(err)
			r.Equal(tc.want, got)
		})
	}
}

func TestRegistryHost(t *testing.T) {
	tests := []struct {
		name string
		ref  string
		want string
	}{
		{name: "https url", ref: "https://repo.example.com/charts", want: "repo.example.com"},
		{name: "https url with port", ref: "https://repo.example.com:8443/charts", want: "repo.example.com:8443"},
		{name: "oci reference", ref: "oci://registry.example.com/charts/mychart:1.0.0", want: "registry.example.com"},
		{name: "bare oci reference", ref: "registry.example.com/charts/mychart:1.0.0", want: "registry.example.com"},
		{name: "bare oci reference with port", ref: "registry.example.com:5000/charts/mychart:1.0.0", want: "registry.example.com:5000"},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			r := require.New(t)
			got, err := registryHost(tc.ref)
			r.NoError(err)
			r.Equal(tc.want, got)
		})
	}
}

// challengingRegistry serves a TLS registry that answers every request with a basic-auth
// challenge — which is what makes an oras client resolve and send credentials — and records
// the Authorization header each request carried. It returns those records, the registry's
// host:port, and a client trusting its certificate.
func challengingRegistry(t *testing.T) (*authLog, string, *http.Client) {
	t.Helper()
	seen := &authLog{}
	srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		seen.add(req.Header.Get("Authorization"))
		w.Header().Set("WWW-Authenticate", `Basic realm="registry"`)
		w.WriteHeader(http.StatusUnauthorized)
	}))
	t.Cleanup(srv.Close)

	caPEM := string(pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: srv.Certificate().Raw}))
	client := ocmhttp.New(ocmhttp.WithConfig(&httpv1alpha1.Config{
		TLSConfig: httpv1alpha1.TLSConfig{RootCAsPEM: caPEM},
	}))
	return seen, strings.TrimPrefix(srv.URL, "https://"), client
}

// authLog records the Authorization header of each request a test server handled. The handler
// runs on the server's goroutines, so it and the test meet at a mutex.
type authLog struct {
	mu      sync.Mutex
	headers []string
}

func (l *authLog) add(header string) {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.headers = append(l.headers, header)
}

func (l *authLog) all() []string {
	l.mu.Lock()
	defer l.mu.Unlock()
	return slices.Clone(l.headers)
}

// last returns the header of the latest request, or "" before any arrived.
func (l *authLog) last() string {
	l.mu.Lock()
	defer l.mu.Unlock()
	if len(l.headers) == 0 {
		return ""
	}
	return l.headers[len(l.headers)-1]
}

func basicAuthHeader(username, password string) string {
	return base64.StdEncoding.EncodeToString([]byte(username + ":" + password))
}
