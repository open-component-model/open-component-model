package download

import (
	"context"
	"crypto/tls"
	"encoding/base64"
	"encoding/pem"
	"fmt"
	"net"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
	"oras.land/oras-go/v2/registry/remote/auth"

	ocmhttp "ocm.software/open-component-model/bindings/go/http"
	httpv1alpha1 "ocm.software/open-component-model/bindings/go/http/spec/config/v1alpha1"
)

// challengingRegistry serves a TLS registry that answers every request with a basic-auth
// challenge — which is what makes an oras client resolve and send credentials — and records
// the Authorization header each request carried. It returns those records, the registry's
// host:port, and a client trusting its certificate.
func challengingRegistry(t *testing.T) (*[]string, string, *http.Client) {
	t.Helper()
	seen := &[]string{}
	srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		*seen = append(*seen, req.Header.Get("Authorization"))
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

// TestNewRegistryClient_DockerHubCredentials covers credentials recorded for docker.io: oras
// sends the requests to registry-1.docker.io, and they must still carry them.
func TestNewRegistryClient_DockerHubCredentials(t *testing.T) {
	r := require.New(t)
	seen, host, _ := challengingRegistry(t)
	client := &http.Client{Transport: &http.Transport{
		TLSClientConfig: &tls.Config{InsecureSkipVerify: true}, //nolint:gosec // the registry is a local httptest server
		DialContext: func(ctx context.Context, network, addr string) (net.Conn, error) {
			if addr != "registry-1.docker.io:443" {
				return nil, fmt.Errorf("unexpected dial to %s", addr)
			}
			var dialer net.Dialer
			return dialer.DialContext(ctx, network, host)
		},
	}}
	const ref = "oci://docker.io/team/mychart:0.1.0"
	recorded, err := registryCredentialsFor(t.Context(), nil, ref, ref, testUser, testPassword)
	r.NoError(err)
	regClient, err := newRegistryClient(t.Context(), client, recorded, false)
	r.NoError(err)

	_, err = regClient.Resolve(strings.TrimPrefix(ref, "oci://"))
	r.Error(err, "the registry answers 401 to every request")
	r.NotEmpty(*seen, "the registry client must have reached the host")
	r.Equal("Basic "+basicAuthHeader(testUser, testPassword), (*seen)[len(*seen)-1])
}

// TestNewRegistryClient_SavedLogins covers the logins `helm registry login` and `docker login`
// saved, which helm's own registry client uses for a registry without explicit credentials.
// They stay bound to the registry they were saved for, and OCM credentials come first.
func TestNewRegistryClient_SavedLogins(t *testing.T) {
	tests := []struct {
		name         string
		helmLogins   func(host string) map[string]string
		dockerLogins func(host string) map[string]string
		recorded     func(host string) map[string]auth.Credential
		wantAuth     string
	}{
		{
			name:       "a helm registry login is used",
			helmLogins: func(host string) map[string]string { return map[string]string{host: "helm-login"} },
			wantAuth:   "Basic " + basicAuthHeader("helm-login", "helm-login"),
		},
		{
			name:         "a docker login is used when helm has none",
			dockerLogins: func(host string) map[string]string { return map[string]string{host: "docker-login"} },
			wantAuth:     "Basic " + basicAuthHeader("docker-login", "docker-login"),
		},
		{
			name:       "a login saved for another registry is not used",
			helmLogins: func(string) map[string]string { return map[string]string{"other.invalid": "helm-login"} },
		},
		{
			name:       "OCM credentials take precedence over a saved login",
			helmLogins: func(host string) map[string]string { return map[string]string{host: "helm-login"} },
			recorded: func(host string) map[string]auth.Credential {
				return map[string]auth.Credential{host: {Username: testUser, Password: testPassword}}
			},
			wantAuth: "Basic " + basicAuthHeader(testUser, testPassword),
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			r := require.New(t)
			seen, host, client := challengingRegistry(t)
			for env, logins := range map[string]func(string) map[string]string{"HELM_CONFIG_HOME": tc.helmLogins, "DOCKER_CONFIG": tc.dockerLogins} {
				if logins == nil {
					continue
				}
				dir := t.TempDir()
				file := filepath.Join(dir, "config.json")
				if env == "HELM_CONFIG_HOME" {
					file = filepath.Join(dir, "registry", "config.json")
				}
				r.NoError(writeLogins(file, logins(host)))
				t.Setenv(env, dir)
			}
			var recorded map[string]auth.Credential
			if tc.recorded != nil {
				recorded = tc.recorded(host)
			}

			regClient, err := newRegistryClient(t.Context(), client, recorded, false)
			r.NoError(err)
			_, err = regClient.Resolve(host + "/charts/mychart:0.1.0")
			r.Error(err, "the registry answers 401 to every request")
			r.NotEmpty(*seen, "the registry client must have reached the host")
			r.Equal(tc.wantAuth, (*seen)[len(*seen)-1])
		})
	}
}

func basicAuthHeader(username, password string) string {
	return base64.StdEncoding.EncodeToString([]byte(username + ":" + password))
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
