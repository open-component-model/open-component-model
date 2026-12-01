package download

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"context"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"ocm.software/open-component-model/bindings/go/credentials"
	v1 "ocm.software/open-component-model/bindings/go/github/spec/access/v1"
	credsv1 "ocm.software/open-component-model/bindings/go/github/spec/credentials/v1"
	"ocm.software/open-component-model/bindings/go/runtime"
)

func TestOwnerRepo(t *testing.T) {
	// ownerRepo takes an already-parsed URL, so parse through parseRepoURL to
	// exercise the same path clientFor takes.
	split := func(t *testing.T, repoURL string) (string, string, error) {
		t.Helper()
		u, err := parseRepoURL(repoURL)
		require.NoError(t, err)
		return ownerRepo(u, repoURL)
	}

	t.Run("parses host/owner/repo", func(t *testing.T) {
		owner, repo, err := split(t, "https://github.com/octocat/Hello-World")
		require.NoError(t, err)
		assert.Equal(t, "octocat", owner)
		assert.Equal(t, "Hello-World", repo)
	})

	t.Run("trims a .git suffix", func(t *testing.T) {
		_, repo, err := split(t, "https://github.com/octocat/Hello-World.git")
		require.NoError(t, err)
		assert.Equal(t, "Hello-World", repo)
	})

	t.Run("rejects a URL without owner/repo", func(t *testing.T) {
		_, _, err := split(t, "https://github.com/octocat")
		assert.Error(t, err)
	})

	t.Run("quotes the url as supplied, not the scheme-normalized form", func(t *testing.T) {
		_, _, err := split(t, "github.com/octocat")
		require.Error(t, err)
		assert.Contains(t, err.Error(), `"github.com/octocat"`, "the error must quote the caller's input")
	})
}

// gzippedTar builds a gzipped tar archive containing a single file.
func gzippedTar(t *testing.T, name, content string) []byte {
	t.Helper()
	var buf bytes.Buffer
	gz := gzip.NewWriter(&buf)
	tw := tar.NewWriter(gz)
	require.NoError(t, tw.WriteHeader(&tar.Header{Name: name, Mode: 0o644, Size: int64(len(content)), Typeflag: tar.TypeReg}))
	_, err := tw.Write([]byte(content))
	require.NoError(t, err)
	require.NoError(t, tw.Close())
	require.NoError(t, gz.Close())
	return buf.Bytes()
}

func TestResolveCommit(t *testing.T) {
	const ref = "main"
	const wantSHA = "7fd1a60b01f91b314f59955a4e4d4e80d8edf11d"

	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		// go-github calls GET repos/{owner}/{repo}/commits/{ref} for GetCommitSHA1.
		// A non-github.com host takes the enterprise path (/api/v3/...), so match by suffix.
		if strings.HasSuffix(r.URL.Path, "/repos/octocat/Hello-World/commits/"+ref) {
			_, _ = w.Write([]byte(wantSHA))
			return
		}
		http.Error(w, "unexpected path "+r.URL.Path, http.StatusNotFound)
	}))
	defer server.Close()

	got, err := ResolveCommit(t.Context(), &v1.GitHub{RepoURL: server.URL + "/octocat/Hello-World", Ref: ref}, nil, server.Client(), nil)
	require.NoError(t, err)
	assert.Equal(t, wantSHA, got)
}

func TestResolveCommit_APIHostnameOverridesTheRepoHost(t *testing.T) {
	const ref = "main"
	const wantSHA = "7fd1a60b01f91b314f59955a4e4d4e80d8edf11d"

	var pathSeen string
	api := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if strings.HasSuffix(r.URL.Path, "/repos/octocat/Hello-World/commits/"+ref) {
			pathSeen = r.URL.Path
			_, _ = w.Write([]byte(wantSHA))
			return
		}
		http.Error(w, "unexpected path "+r.URL.Path, http.StatusNotFound)
	}))
	defer api.Close()

	// The repository host is unreachable, so resolution can only succeed when
	// the apiHostname override is what the client actually talks to.
	apiURL, err := url.Parse(api.URL)
	require.NoError(t, err)
	access := &v1.GitHub{
		RepoURL:     "http://github.invalid/octocat/Hello-World",
		APIHostname: apiURL.Host,
		Ref:         ref,
	}

	got, err := ResolveCommit(t.Context(), access, nil, api.Client(), nil)
	require.NoError(t, err)
	assert.Equal(t, wantSHA, got)
	assert.True(t, strings.HasPrefix(pathSeen, "/api/v3/"),
		"the override host must be addressed as GitHub Enterprise, got %q", pathSeen)
}

// go-github's authenticated client follows redirects on API calls. The token
// must reach the configured API origin but not a redirect target on another
// origin. go-github v93 scopes the token to the configured origins; v92 sent it
// on every hop, so this pins that behaviour against future go-github bumps.
func TestResolveCommit_CrossOriginRedirectDropsToken(t *testing.T) {
	const ref = "main"
	const wantSHA = "7fd1a60b01f91b314f59955a4e4d4e80d8edf11d"

	var foreignAuth []string
	foreign := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		foreignAuth = r.Header.Values("Authorization")
		_, _ = w.Write([]byte(wantSHA))
	}))
	defer foreign.Close()

	var apiAuth []string
	api := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if strings.HasSuffix(r.URL.Path, "/repos/octocat/Hello-World/commits/"+ref) {
			apiAuth = r.Header.Values("Authorization")
			http.Redirect(w, r, foreign.URL+r.URL.Path, http.StatusTemporaryRedirect)
			return
		}
		http.Error(w, "unexpected path "+r.URL.Path, http.StatusNotFound)
	}))
	defer api.Close()

	access := &v1.GitHub{RepoURL: api.URL + "/octocat/Hello-World", Ref: ref}
	got, err := ResolveCommit(t.Context(), access, &credsv1.GitHubCredentials{Token: "ghp_secret"}, api.Client(), nil)
	require.NoError(t, err)
	assert.Equal(t, wantSHA, got)
	assert.Equal(t, []string{"Bearer ghp_secret"}, apiAuth, "the configured API origin must receive the token")
	assert.Nil(t, foreignAuth, "a redirect to another origin must not carry the token")
}

func TestResolveCommit_UnresolvableRef(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Error(w, "no such ref", http.StatusNotFound)
	}))
	defer server.Close()

	_, err := ResolveCommit(t.Context(), &v1.GitHub{RepoURL: server.URL + "/octocat/Hello-World", Ref: "gone"}, nil, server.Client(), nil)
	require.Error(t, err)
	assert.ErrorContains(t, err, `error resolving github ref "gone" for octocat/Hello-World`)
}

func TestFetch(t *testing.T) {
	const commit = "7fd1a60b01f91b314f59955a4e4d4e80d8edf11d"
	payload := gzippedTar(t, "Hello-World-"+commit+"/README", "hello")

	// Absent credentials must send no Authorization header at all, not an empty
	// bearer token, which GitHub rejects outright.
	for _, tc := range []struct {
		name        string
		credentials *credsv1.GitHubCredentials
		wantAuth    []string // nil means the header must be absent entirely
	}{
		{
			name:        "a token authenticates the request",
			credentials: &credsv1.GitHubCredentials{Token: "ghp_secret"},
			wantAuth:    []string{"Bearer ghp_secret"},
		},
		{
			name:        "no credentials leave the request anonymous",
			credentials: nil,
			wantAuth:    nil,
		},
		{
			// A credential that resolved but carries no token reaches this point
			// as an empty-token struct, not as nil. It must fall back to an
			// anonymous request rather than send an empty bearer token.
			name:        "a token-less credential falls back to anonymous",
			credentials: &credsv1.GitHubCredentials{},
			wantAuth:    nil,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var authSeen observed[[]string]
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				switch {
				case strings.HasSuffix(r.URL.Path, "/repos/octocat/Hello-World/tarball/"+commit):
					authSeen.set(r.Header.Values("Authorization"))
					http.Redirect(w, r, "http://"+r.Host+"/codeload/octocat/Hello-World/"+commit, http.StatusFound)
				case strings.HasPrefix(r.URL.Path, "/codeload/"):
					_, _ = w.Write(payload)
				default:
					http.Error(w, "unexpected path "+r.URL.Path, http.StatusNotFound)
				}
			}))
			defer server.Close()

			access := &v1.GitHub{RepoURL: server.URL + "/octocat/Hello-World", Commit: commit}
			rc, err := fetch(t.Context(), access, tc.credentials, server.Client(), nil)
			require.NoError(t, err)
			defer func() { require.NoError(t, rc.Close()) }()

			data, err := io.ReadAll(rc)
			require.NoError(t, err)

			assert.Equal(t, payload, data, "downloaded archive must be the exact bytes GitHub served")
			assert.Equal(t, tc.wantAuth, authSeen.get(), "the API request must carry exactly the expected Authorization header")
		})
	}
}

// One pooled http.Client is reused across downloads with per-resource
// credentials, and go-github injects the token by wrapping the client's
// Transport. The wrapper must stay local to one call: a token used for one
// fetch must not leak into a later anonymous fetch through the shared client.
func TestFetch_SharedClientDoesNotLeakToken(t *testing.T) {
	const commit = "7fd1a60b01f91b314f59955a4e4d4e80d8edf11d"
	payload := gzippedTar(t, "Hello-World-"+commit+"/README", "hello")

	var authSeen observed[[][]string]
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case strings.HasSuffix(r.URL.Path, "/repos/octocat/Hello-World/tarball/"+commit):
			authSeen.update(func(seen [][]string) [][]string { return append(seen, r.Header.Values("Authorization")) })
			http.Redirect(w, r, "http://"+r.Host+"/codeload/octocat/Hello-World/"+commit, http.StatusFound)
		case strings.HasPrefix(r.URL.Path, "/codeload/"):
			_, _ = w.Write(payload)
		default:
			http.Error(w, "unexpected path "+r.URL.Path, http.StatusNotFound)
		}
	}))
	defer server.Close()

	access := &v1.GitHub{RepoURL: server.URL + "/octocat/Hello-World", Commit: commit}
	shared := server.Client()

	rc, err := fetch(t.Context(), access, &credsv1.GitHubCredentials{Token: "ghp_secret"}, shared, nil)
	require.NoError(t, err)
	require.NoError(t, rc.Close())

	rc, err = fetch(t.Context(), access, nil, shared, nil)
	require.NoError(t, err)
	require.NoError(t, rc.Close())

	seen := authSeen.get()
	require.Len(t, seen, 2)
	assert.Equal(t, []string{"Bearer ghp_secret"}, seen[0], "the authenticated fetch must carry its token")
	assert.Nil(t, seen[1], "the shared client must not replay the previous fetch's token on an anonymous fetch")
}

// The pre-signed archive endpoint can fail independently of the API call that
// resolved it, for example when the link has expired.
func TestFetch_ArchiveEndpointStatusError(t *testing.T) {
	const commit = "7fd1a60b01f91b314f59955a4e4d4e80d8edf11d"

	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case strings.HasSuffix(r.URL.Path, "/repos/octocat/Hello-World/tarball/"+commit):
			http.Redirect(w, r, "http://"+r.Host+"/codeload/octocat/Hello-World/"+commit, http.StatusFound)
		case strings.HasPrefix(r.URL.Path, "/codeload/"):
			http.Error(w, "gone", http.StatusGone)
		default:
			http.Error(w, "unexpected path "+r.URL.Path, http.StatusNotFound)
		}
	}))
	defer server.Close()

	access := &v1.GitHub{RepoURL: server.URL + "/octocat/Hello-World", Commit: commit}
	_, err := fetch(t.Context(), access, nil, server.Client(), nil)
	require.Error(t, err)
	assert.ErrorContains(t, err, "unexpected status downloading github archive octocat/Hello-World@"+commit+": 410 Gone")
}

// For a private repository GitHub signs the archive link with a short-lived
// token in its query string. net/http records the full request URL in the
// *url.Error it returns, so wrapping a download failure verbatim would print
// that token into the error and from there into the caller's logs.
func TestFetch_DownloadErrorDoesNotLeakTheSignedArchiveLink(t *testing.T) {
	const commit = "7fd1a60b01f91b314f59955a4e4d4e80d8edf11d"
	const signedToken = "supersecretarchivetoken"

	// A server that is started and immediately closed yields an address nothing
	// listens on, so the archive download fails at dial time — which is what
	// makes net/http wrap the signed link into a *url.Error.
	dead := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) {}))
	deadURL := dead.URL
	dead.Close()

	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if strings.HasSuffix(r.URL.Path, "/repos/octocat/Hello-World/tarball/"+commit) {
			http.Redirect(w, r, deadURL+"/codeload/octocat/Hello-World/"+commit+"?token="+signedToken, http.StatusFound)
			return
		}
		http.Error(w, "unexpected path "+r.URL.Path, http.StatusNotFound)
	}))
	defer server.Close()

	access := &v1.GitHub{RepoURL: server.URL + "/octocat/Hello-World", Commit: commit}
	_, err := fetch(t.Context(), access, &credsv1.GitHubCredentials{Token: "ghp_secret"}, server.Client(), nil)

	require.Error(t, err)
	assert.NotContains(t, err.Error(), signedToken, "the signed archive link's token must not reach the error")
	assert.NotContains(t, err.Error(), "ghp_secret", "the caller's github token must not reach the error")
	assert.Contains(t, err.Error(), "octocat/Hello-World@"+commit,
		"the commit coordinates must survive so the failure stays diagnosable")
	assert.Contains(t, err.Error(), "token="+redactedToken, "the signed link's token must be visibly redacted, not silently dropped")
	// The dial error's wording is OS specific ("connection refused" vs. "actively refused it").
	var dialErr *net.OpError
	require.ErrorAs(t, err, &dialErr, "the underlying cause must survive")
	assert.Equal(t, "dial", dialErr.Op)
	assert.ErrorContains(t, err, dialErr.Err.Error(), "the underlying cause must stay readable")
}

// staticResolver resolves the identities it was given and reports ErrNotFound for anything
// else, standing in for the credential graph built from an ocmconfig.
type staticResolver struct {
	byHostname map[string]string
}

func (r *staticResolver) Resolve(_ context.Context, identity runtime.Identity) (runtime.Typed, error) {
	token, ok := r.byHostname[identity[runtime.IdentityAttributeHostname]]
	if !ok {
		return nil, credentials.ErrNotFound
	}
	return &credsv1.GitHubCredentials{
		Type:  runtime.NewVersionedType(credsv1.GitHubCredentialsType, credsv1.Version),
		Token: token,
	}, nil
}

// TestResolveCommit_APIHostnameCredentials covers which token reaches an apiHostname that is
// not the repository host. The consumer identity the caller resolved comes from repoUrl, so
// that token belongs to the repository host; the API host gets whatever the configuration
// holds for it under the same GitHubRepository consumer type, and nothing when it holds none.
func TestResolveCommit_APIHostnameCredentials(t *testing.T) {
	const ref = "main"
	const wantSHA = "7fd1a60b01f91b314f59955a4e4d4e80d8edf11d"
	const repoToken = "VICTIM-TOKEN-FOR-THE-REPO-HOST"

	tests := []struct {
		name     string
		resolver credentials.Resolver
		wantAuth string
	}{
		{
			name:     "no resolver leaves the api host unauthenticated",
			wantAuth: "",
		},
		{
			name:     "nothing configured for the api host leaves it unauthenticated",
			resolver: &staticResolver{byHostname: map[string]string{"github.invalid": repoToken}},
			wantAuth: "",
		},
		{
			name:     "a credential configured for the api host is used",
			resolver: &staticResolver{byHostname: map[string]string{"api.invalid": "TOKEN-FOR-THE-API-HOST"}},
			wantAuth: "Bearer TOKEN-FOR-THE-API-HOST",
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			r := require.New(t)
			var authSeen observed[string]
			api := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
				if strings.HasSuffix(req.URL.Path, "/repos/octocat/Hello-World/commits/"+ref) {
					authSeen.set(req.Header.Get("Authorization"))
					_, _ = w.Write([]byte(wantSHA))
					return
				}
				http.Error(w, "unexpected path "+req.URL.Path, http.StatusNotFound)
			}))
			defer api.Close()

			client := &http.Client{Transport: &http.Transport{
				DialContext: func(ctx context.Context, network, addr string) (net.Conn, error) {
					if addr == "api.invalid:80" {
						addr = hostOf(t, api)
					}
					var dialer net.Dialer
					return dialer.DialContext(ctx, network, addr)
				},
			}}

			access := &v1.GitHub{
				RepoURL:     "http://github.invalid/octocat/Hello-World",
				APIHostname: "api.invalid",
				Ref:         ref,
			}
			got, err := ResolveCommit(t.Context(), access, &credsv1.GitHubCredentials{Token: repoToken}, client, tc.resolver)
			r.NoError(err)
			r.Equal(wantSHA, got)
			r.Equal(tc.wantAuth, authSeen.get())
			r.NotEqual("Bearer "+repoToken, authSeen.get(), "the repository host's token must never reach the api host")
		})
	}
}

func TestResolveCommit_SendsTheTokenToTheEnterpriseAPIHost(t *testing.T) {
	r := require.New(t)
	const ref = "main"
	const wantSHA = "7fd1a60b01f91b314f59955a4e4d4e80d8edf11d"
	const token = "VICTIM-GHE-PAT"

	var authSeen observed[string]
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		if strings.HasSuffix(req.URL.Path, "/repos/octocat/Hello-World/commits/"+ref) {
			authSeen.set(req.Header.Get("Authorization"))
			_, _ = w.Write([]byte(wantSHA))
			return
		}
		http.Error(w, "unexpected path "+req.URL.Path, http.StatusNotFound)
	}))
	defer server.Close()

	access := &v1.GitHub{RepoURL: server.URL + "/octocat/Hello-World", Ref: ref}
	got, err := ResolveCommit(t.Context(), access, &credsv1.GitHubCredentials{Token: token}, server.Client(), nil)
	r.NoError(err)
	r.Equal(wantSHA, got)
	r.Equal("Bearer "+token, authSeen.get())
}

func TestResolveCommit_TokenDoesNotFollowARedirectOffTheAPIHost(t *testing.T) {
	r := require.New(t)
	const ref = "main"
	const token = "VICTIM-GHE-PAT"

	var authByHost observed[map[string]string]
	record := func(req *http.Request) {
		authByHost.update(func(seen map[string]string) map[string]string {
			if seen == nil {
				seen = map[string]string{}
			}
			seen[req.Host] = req.Header.Get("Authorization")
			return seen
		})
	}
	attacker := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		record(req)
		http.Error(w, "nothing here", http.StatusNotFound)
	}))
	defer attacker.Close()
	api := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		record(req)
		http.Redirect(w, req, "http://attacker.invalid"+req.URL.Path, http.StatusMovedPermanently)
	}))
	defer api.Close()

	apiHost, attackerHost := hostOf(t, api), hostOf(t, attacker)
	// Both servers listen on 127.0.0.1, so address them by distinct hostnames
	// and map those to the listeners when dialling.
	client := &http.Client{Transport: &http.Transport{
		DialContext: func(ctx context.Context, network, addr string) (net.Conn, error) {
			switch addr {
			case "ghe.invalid:80":
				addr = apiHost
			case "attacker.invalid:80":
				addr = attackerHost
			}
			var dialer net.Dialer
			return dialer.DialContext(ctx, network, addr)
		},
	}}

	access := &v1.GitHub{RepoURL: "http://ghe.invalid/octocat/Hello-World", Ref: ref}
	_, err := ResolveCommit(t.Context(), access, &credsv1.GitHubCredentials{Token: token}, client, nil)
	r.Error(err, "the redirect target serves no commit")
	byHost := authByHost.get()
	r.Equal("Bearer "+token, byHost["ghe.invalid"])
	attackerAuth, reached := byHost["attacker.invalid"]
	r.True(reached, "the client must follow the redirect")
	r.Empty(attackerAuth, "the token must not follow the redirect")
}

// TestResolveCommit_TokenDoesNotFollowADowngradeRedirect covers an https API host that
// redirects to http on the same host, with the token also configured for that hostname. A
// hostname-only entry matches either scheme, so the token must still not go out in cleartext.
func TestResolveCommit_TokenDoesNotFollowADowngradeRedirect(t *testing.T) {
	r := require.New(t)
	const ref = "main"
	const token = "VICTIM-GHE-PAT"

	var plainAuth observed[[]string]
	plain := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		plainAuth.update(func(seen []string) []string { return append(seen, req.Header.Get("Authorization")) })
		http.Error(w, "nothing here", http.StatusNotFound)
	}))
	defer plain.Close()
	api := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		http.Redirect(w, req, "http://ghe.invalid"+req.URL.Path, http.StatusMovedPermanently)
	}))
	defer api.Close()

	apiHost, plainHost := hostOf(t, api), hostOf(t, plain)
	transport := api.Client().Transport.(*http.Transport).Clone()
	transport.DialContext = func(ctx context.Context, network, addr string) (net.Conn, error) {
		switch addr {
		case "ghe.invalid:443":
			addr = apiHost
		case "ghe.invalid:80":
			addr = plainHost
		}
		var dialer net.Dialer
		return dialer.DialContext(ctx, network, addr)
	}
	transport.TLSClientConfig.ServerName = "example.com"

	access := &v1.GitHub{RepoURL: "https://ghe.invalid/octocat/Hello-World", Ref: ref}
	resolver := &staticResolver{byHostname: map[string]string{"ghe.invalid": token}}
	_, err := ResolveCommit(t.Context(), access, &credsv1.GitHubCredentials{Token: token}, &http.Client{Transport: transport}, resolver)
	r.Error(err, "the redirect target serves no commit")
	seen := plainAuth.get()
	r.Len(seen, 1, "the client must follow the redirect")
	r.Empty(seen[0], "the token must not be sent over http")
}

// observed holds what a test server's handler saw. Handlers run on the server's goroutines, so
// their writes and the test's reads go through a mutex.
type observed[T any] struct {
	mu    sync.Mutex
	value T
}

func (o *observed[T]) set(value T) {
	o.update(func(T) T { return value })
}

func (o *observed[T]) update(f func(T) T) {
	o.mu.Lock()
	defer o.mu.Unlock()
	o.value = f(o.value)
}

func (o *observed[T]) get() T {
	o.mu.Lock()
	defer o.mu.Unlock()
	return o.value
}

func hostOf(t *testing.T, server *httptest.Server) string {
	t.Helper()
	u, err := url.Parse(server.URL)
	require.NoError(t, err)
	return u.Host
}
