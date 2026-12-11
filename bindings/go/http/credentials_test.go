package http_test

import (
	"context"
	"errors"
	"io"
	"net"
	nethttp "net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync"
	"testing"

	"github.com/stretchr/testify/require"

	ocmhttp "ocm.software/open-component-model/bindings/go/http"
)

// seenAuth records the Authorization header of every request, keyed by the host
// it was addressed to. Handlers run on the servers' goroutines, so they and the
// test meet at a mutex.
type seenAuth struct {
	mu     sync.Mutex
	byHost map[string]string
}

func newSeenAuth() *seenAuth {
	return &seenAuth{byHost: map[string]string{}}
}

func (s *seenAuth) record(req *nethttp.Request) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.byHost[req.Host] = req.Header.Get("Authorization")
}

func (s *seenAuth) get(host string) string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.byHost[host]
}

func (s *seenAuth) handler() nethttp.HandlerFunc {
	return func(w nethttp.ResponseWriter, req *nethttp.Request) {
		s.record(req)
		w.WriteHeader(nethttp.StatusOK)
	}
}

// onlyFor serves cred to the origins listed and nothing to any other, which is
// the shape a binding's source takes once it has resolved a credential for a
// host.
func onlyFor(t *testing.T, cred ocmhttp.Credential, origins ...string) ocmhttp.CredentialSource {
	t.Helper()
	served := make([]*url.URL, 0, len(origins))
	for _, origin := range origins {
		u, err := url.Parse(origin)
		require.NoError(t, err)
		served = append(served, u)
	}
	return func(_ context.Context, target *url.URL) (ocmhttp.Credential, error) {
		for _, bound := range served {
			if ocmhttp.BoundToHost(bound, target) {
				return cred, nil
			}
		}
		return nil, nil
	}
}

// clientDialing returns a client whose requests are dialled according to hosts,
// a mapping from the "host:port" of a request URL to the address actually
// connected to. It lets a test address servers by distinct hostnames although
// every httptest server listens on 127.0.0.1.
func clientDialing(hosts map[string]string) *nethttp.Client {
	return &nethttp.Client{Transport: &nethttp.Transport{
		DialContext: func(ctx context.Context, network, addr string) (net.Conn, error) {
			if target, ok := hosts[addr]; ok {
				addr = target
			}
			var dialer net.Dialer
			return dialer.DialContext(ctx, network, addr)
		},
	}}
}

func TestWithCredentialSource(t *testing.T) {
	t.Run("sends the credential to a host the source serves", func(t *testing.T) {
		r := require.New(t)
		seen := newSeenAuth()
		server := httptest.NewServer(seen.handler())
		defer server.Close()

		u, err := url.Parse(server.URL)
		r.NoError(err)
		client := ocmhttp.WithCredentialSource(server.Client(),
			onlyFor(t, ocmhttp.BearerToken("secret"), server.URL))

		resp, err := get(t, client, server.URL)
		r.NoError(err)
		r.NoError(resp.Body.Close())
		r.Equal("Bearer secret", seen.get(u.Host))
	})

	t.Run("withholds the credential from a host the source does not serve", func(t *testing.T) {
		r := require.New(t)
		seen := newSeenAuth()
		server := httptest.NewServer(seen.handler())
		defer server.Close()

		u, err := url.Parse(server.URL)
		r.NoError(err)
		client := ocmhttp.WithCredentialSource(server.Client(),
			onlyFor(t, ocmhttp.BearerToken("secret"), "http://other.invalid"))

		resp, err := get(t, client, server.URL)
		r.NoError(err)
		r.NoError(resp.Body.Close())
		r.Empty(seen.get(u.Host))
	})

	t.Run("strips a credential an outer transport injected for another host", func(t *testing.T) {
		r := require.New(t)
		seen := newSeenAuth()
		server := httptest.NewServer(seen.handler())
		defer server.Close()

		u, err := url.Parse(server.URL)
		r.NoError(err)
		client := ocmhttp.WithCredentialSource(server.Client(),
			onlyFor(t, ocmhttp.BearerToken("secret"), "http://other.invalid"))
		// A library that authenticates in its own transport — go-github does —
		// re-adds the header on every hop, so net/http's own cross-host
		// stripping never sees it.
		inner := client.Transport
		client.Transport = roundTripperFunc(func(req *nethttp.Request) (*nethttp.Response, error) {
			req = req.Clone(req.Context())
			req.Header.Set("Authorization", "Bearer injected")
			return inner.RoundTrip(req)
		})

		resp, err := get(t, client, server.URL)
		r.NoError(err)
		r.NoError(resp.Body.Close())
		r.Empty(seen.get(u.Host), "the injected header must not reach a host the source does not serve")
	})

	t.Run("strips a credential set under a non-canonical key", func(t *testing.T) {
		r := require.New(t)
		seen := newSeenAuth()
		server := httptest.NewServer(seen.handler())
		defer server.Close()

		u, err := url.Parse(server.URL)
		r.NoError(err)
		client := ocmhttp.WithCredentialSource(server.Client(),
			onlyFor(t, ocmhttp.BearerToken("secret"), "http://other.invalid"))
		req, err := nethttp.NewRequestWithContext(t.Context(), nethttp.MethodGet, server.URL, nil)
		r.NoError(err)
		req.Header["authorization"] = []string{"Bearer injected"}

		resp, err := client.Do(req)
		r.NoError(err)
		r.NoError(resp.Body.Close())
		r.Empty(seen.get(u.Host), "the header must not reach a host the source does not serve")
	})

	t.Run("asks for the redirect target, not the host the call started on", func(t *testing.T) {
		r := require.New(t)
		seen := newSeenAuth()
		var asked []string

		elsewhere := httptest.NewServer(seen.handler())
		defer elsewhere.Close()
		start := httptest.NewServer(nethttp.HandlerFunc(func(w nethttp.ResponseWriter, req *nethttp.Request) {
			seen.record(req)
			nethttp.Redirect(w, req, "http://elsewhere.invalid/chart", nethttp.StatusFound)
		}))
		defer start.Close()

		client := clientDialing(map[string]string{
			"start.invalid:80":     serverAddr(t, start),
			"elsewhere.invalid:80": serverAddr(t, elsewhere),
		})
		client = ocmhttp.WithCredentialSource(client, func(_ context.Context, target *url.URL) (ocmhttp.Credential, error) {
			asked = append(asked, target.Host)
			// The redirect target has its own credential configured, as an
			// ocmconfig entry for that host would give it.
			if target.Host == "elsewhere.invalid" {
				return ocmhttp.BearerToken("elsewhere-token"), nil
			}
			return ocmhttp.BearerToken("start-token"), nil
		})

		resp, err := get(t, client, "http://start.invalid/chart")
		r.NoError(err)
		r.NoError(resp.Body.Close())
		r.Equal([]string{"start.invalid", "elsewhere.invalid"}, asked)
		r.Equal("Bearer start-token", seen.get("start.invalid"))
		r.Equal("Bearer elsewhere-token", seen.get("elsewhere.invalid"),
			"the redirect target must get its own credential")
	})

	t.Run("drops the credential on a redirect to a host the source does not serve", func(t *testing.T) {
		r := require.New(t)
		seen := newSeenAuth()

		elsewhere := httptest.NewServer(seen.handler())
		defer elsewhere.Close()
		start := httptest.NewServer(nethttp.HandlerFunc(func(w nethttp.ResponseWriter, req *nethttp.Request) {
			seen.record(req)
			nethttp.Redirect(w, req, "http://elsewhere.invalid/archive", nethttp.StatusFound)
		}))
		defer start.Close()

		client := clientDialing(map[string]string{
			"start.invalid:80":     serverAddr(t, start),
			"elsewhere.invalid:80": serverAddr(t, elsewhere),
		})
		client = ocmhttp.WithCredentialSource(client,
			onlyFor(t, ocmhttp.BearerToken("secret"), "http://start.invalid"))

		resp, err := get(t, client, "http://start.invalid/archive")
		r.NoError(err)
		r.NoError(resp.Body.Close())
		r.Equal("Bearer secret", seen.get("start.invalid"))
		r.Empty(seen.get("elsewhere.invalid"), "the credential must not follow a redirect off the served host")
	})

	t.Run("fails the request and closes its body when the source fails", func(t *testing.T) {
		r := require.New(t)
		server := httptest.NewServer(newSeenAuth().handler())
		defer server.Close()

		client := ocmhttp.WithCredentialSource(server.Client(), func(_ context.Context, _ *url.URL) (ocmhttp.Credential, error) {
			return nil, errors.New("resolver exploded")
		})
		body := &closeRecorder{Reader: strings.NewReader("payload")}
		req, err := nethttp.NewRequestWithContext(t.Context(), nethttp.MethodPost, server.URL, body)
		r.NoError(err)
		_, err = client.Do(req)
		r.ErrorContains(err, "resolver exploded")
		r.True(body.closed, "a RoundTripper must close the request body when it fails")
	})

	t.Run("leaves the supplied client untouched", func(t *testing.T) {
		r := require.New(t)
		base := ocmhttp.New()
		transport := base.Transport
		wrapped := ocmhttp.WithCredentialSource(base, onlyFor(t, ocmhttp.BearerToken("secret"), "https://example.invalid"))
		r.NotSame(base, wrapped)
		r.Same(transport, base.Transport, "installing a source must not re-wire the shared client")
	})
}

func TestBoundToHost(t *testing.T) {
	for _, tc := range []struct {
		name   string
		bound  string
		target string
		want   bool
	}{
		{name: "same origin", bound: "https://github.com", target: "https://github.com/repos", want: true},
		{name: "api subdomain", bound: "https://github.com", target: "https://api.github.com/repos", want: true},
		{name: "upload subdomain", bound: "https://github.com", target: "https://uploads.github.com", want: true},
		{name: "default port is implied", bound: "https://ghe.example:443", target: "https://ghe.example", want: true},
		{name: "case is ignored", bound: "https://GHE.example", target: "HTTPS://ghe.example", want: true},
		{name: "another port on the same host", bound: "http://127.0.0.1:8080", target: "http://127.0.0.1:9090", want: false},
		{name: "explicit non-default port", bound: "https://ghe.example", target: "https://ghe.example:8443", want: false},
		{name: "cleartext scheme", bound: "https://github.com", target: "http://api.github.com", want: false},
		{name: "cleartext scheme on the same port", bound: "https://ghe.example:8443", target: "http://ghe.example:8443", want: false},
		{name: "unrelated host", bound: "https://github.com", target: "https://attacker.invalid", want: false},
		{name: "suffix is not a subdomain", bound: "https://github.com", target: "https://github.com.attacker.invalid", want: false},
		{name: "parent of the served host", bound: "https://api.github.com", target: "https://github.com", want: false},
		{name: "empty served host", bound: "https://", target: "https://github.com", want: false},
		{name: "empty target host", bound: "https://github.com", target: "https://", want: false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r := require.New(t)
			bound, err := url.Parse(tc.bound)
			r.NoError(err)
			target, err := url.Parse(tc.target)
			r.NoError(err)
			r.Equal(tc.want, ocmhttp.BoundToHost(bound, target))
		})
	}

	t.Run("nil never matches", func(t *testing.T) {
		r := require.New(t)
		u, err := url.Parse("https://github.com")
		r.NoError(err)
		r.False(ocmhttp.BoundToHost(nil, u))
		r.False(ocmhttp.BoundToHost(u, nil))
	})
}

// get issues a GET bound to the test's context, which (*http.Client).Get is not.
// closeRecorder is a request body that records whether it was closed.
type closeRecorder struct {
	io.Reader
	closed bool
}

func (c *closeRecorder) Close() error {
	c.closed = true
	return nil
}

func get(t *testing.T, client *nethttp.Client, url string) (*nethttp.Response, error) {
	t.Helper()
	req, err := nethttp.NewRequestWithContext(t.Context(), nethttp.MethodGet, url, nil)
	require.NoError(t, err)
	return client.Do(req)
}

func serverAddr(t *testing.T, server *httptest.Server) string {
	t.Helper()
	u, err := url.Parse(server.URL)
	require.NoError(t, err)
	return u.Host
}
