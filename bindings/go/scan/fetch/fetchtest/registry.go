// Package fetchtest provides an OCI registry for tests that fetch by reference: a
// read-only registry in the test process that serves unpacked OCI image layouts, with
// the ways of authenticating real registries have (none, a token service, static
// credentials only) and a record of what it was asked.
package fetchtest

import (
	"bytes"
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json/v2"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/opencontainers/go-digest"
	ociImageSpecV1 "github.com/opencontainers/image-spec/specs-go/v1"
	"github.com/stretchr/testify/require"

	"ocm.software/open-component-model/bindings/go/blob"
	"ocm.software/open-component-model/bindings/go/runtime"
	"ocm.software/open-component-model/bindings/go/scan/ocilayout"
)

// Auth is how a Registry wants its requests authenticated.
type Auth int

const (
	// AuthNone: everybody reads everything.
	AuthNone Auth = iota
	// AuthToken: requests need a bearer token of the token service of the registry
	// (the path /token), which hands one out for the user of the registry.
	AuthToken
	// AuthAnonymousToken: like AuthToken, and the token service hands a token out to
	// anybody, as registries with public repositories do.
	AuthAnonymousToken
	// AuthBasic: requests need the user and the secret of the registry themselves;
	// there is no token service. A registry that only knows static credentials.
	AuthBasic
)

// TokenShape is what the token service of a Registry hands out.
type TokenShape int

const (
	// TokenScoped is a signed token that names the repository and the action it is
	// for and when it expires, as the token specification of the distribution project
	// describes it.
	TokenScoped TokenShape = iota
	// TokenOpaque is a token that says nothing about what it is for.
	TokenOpaque
	// TokenWide is a signed token for more than was asked: every action on the
	// repository.
	TokenWide
)

// Request is one request a Registry answered.
type Request struct {
	// Method and Path are those of the request.
	Method, Path string
	// Authorization is the scheme of its Authorization header in lower case ("basic",
	// "bearer"), empty without one.
	Authorization string
	// Status is what it was answered with.
	Status int
}

// Registry is a read-only OCI registry in the test process. It serves over plain HTTP
// on a loopback address unless it was made with WithTLS.
type Registry struct {
	server *httptest.Server
	tb     testing.TB

	auth     Auth
	shape    TokenShape
	lifetime time.Duration
	user     string
	secret   string
	key      []byte

	mu           sync.Mutex
	repositories map[string]string // name -> directory of the unpacked layout
	requests     []Request
	served       int64
	tokens       []string
	corrupt      map[string]bool   // digests served with other content
	indexes      map[string][]byte // image indexes made for layouts that list their images themselves
	now          func() time.Time
}

// Option configures NewRegistry.
type Option func(*Registry)

// WithAuth sets how requests are authenticated, and the user and the secret the
// registry (AuthBasic) or its token service (AuthToken) knows.
func WithAuth(auth Auth, user, secret string) Option {
	return func(r *Registry) { r.auth, r.user, r.secret = auth, user, secret }
}

// WithTokens sets what the token service hands out and for how long it is valid.
// Default: TokenScoped for five minutes.
func WithTokens(shape TokenShape, lifetime time.Duration) Option {
	return func(r *Registry) { r.shape, r.lifetime = shape, lifetime }
}

// WithClock sets the clock tokens are issued and checked by.
func WithClock(now func() time.Time) Option {
	return func(r *Registry) { r.now = now }
}

// NewRegistry starts a registry that is closed when the test ends.
func NewRegistry(tb testing.TB, opts ...Option) *Registry {
	tb.Helper()
	r := &Registry{
		tb: tb, lifetime: 5 * time.Minute, repositories: make(map[string]string), corrupt: make(map[string]bool),
		indexes: make(map[string][]byte),
		key:     make([]byte, 32), now: time.Now,
	}
	_, err := rand.Read(r.key)
	require.NoError(tb, err)
	for _, opt := range opts {
		opt(r)
	}
	r.server = httptest.NewServer(http.HandlerFunc(r.serve))
	tb.Cleanup(r.server.Close)
	return r
}

// Host returns the registry as "host:port".
func (r *Registry) Host() string {
	return strings.TrimPrefix(r.server.URL, "http://")
}

// URL returns the base URL of the registry.
func (r *Registry) URL() string {
	return r.server.URL
}

// Client returns an HTTP client for the registry.
func (r *Registry) Client() *http.Client {
	return r.server.Client()
}

// AddLayout serves the OCI image layout unpacked at dir as the repository name, and
// returns the digest of what the layout is about: its image index, or its one image.
func (r *Registry) AddLayout(name, dir string) string {
	r.tb.Helper()
	data, err := os.ReadFile(filepath.Join(dir, ociImageSpecV1.ImageIndexFile))
	require.NoError(r.tb, err)
	var index ociImageSpecV1.Index
	require.NoError(r.tb, json.Unmarshal(data, &index))
	require.NotEmpty(r.tb, index.Manifests, "the layout lists nothing")
	root := index.Manifests[0]
	r.mu.Lock()
	defer r.mu.Unlock()
	if len(index.Manifests) > 1 {
		// A layout that lists the images themselves: the index is what is served.
		root = ociImageSpecV1.Descriptor{MediaType: ociImageSpecV1.MediaTypeImageIndex, Digest: digest.FromBytes(data), Size: int64(len(data))}
		r.indexes[root.Digest.String()] = data
	}
	r.repositories[name] = dir
	return root.Digest.String()
}

// AddLayoutBlob unpacks an OCI image layout that is a tar and serves it as the
// repository name. It returns the digest of what the layout is about.
func (r *Registry) AddLayoutBlob(name string, layout blob.ReadOnlyBlob) string {
	r.tb.Helper()
	dir := filepath.Join(r.tb.TempDir(), "layout")
	require.NoError(r.tb, ocilayout.Extract(r.tb.Context(), layout, dir))
	return r.AddLayout(name, dir)
}

// Corrupt makes the registry answer requests for the blob or manifest with the given
// digest with other content of the same length.
func (r *Registry) Corrupt(digest string) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.corrupt[digest] = true
}

// Substitute makes the registry answer requests for the blob or manifest with the
// given digest with content, whatever its digest is.
func (r *Registry) Substitute(digest string, content []byte) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.indexes[digest] = content
}

// Requests returns the requests the registry answered so far, the token service
// included.
func (r *Registry) Requests() []Request {
	r.mu.Lock()
	defer r.mu.Unlock()
	return slices.Clone(r.requests)
}

// Served returns how many bytes of manifests and blobs the registry sent so far.
func (r *Registry) Served() int64 {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.served
}

// Tokens returns the tokens the token service handed out so far.
func (r *Registry) Tokens() []string {
	r.mu.Lock()
	defer r.mu.Unlock()
	return slices.Clone(r.tokens)
}

// Reset forgets the requests and the bytes counted so far.
func (r *Registry) Reset() {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.requests, r.served = nil, 0
}

type recorder struct {
	http.ResponseWriter
	status int
	bytes  int64
}

func (w *recorder) WriteHeader(status int) {
	w.status = status
	w.ResponseWriter.WriteHeader(status)
}

func (w *recorder) Write(p []byte) (int, error) {
	n, err := w.ResponseWriter.Write(p)
	w.bytes += int64(n)
	return n, err
}

func (r *Registry) serve(w http.ResponseWriter, req *http.Request) {
	recorded := &recorder{ResponseWriter: w, status: http.StatusOK}
	r.route(recorded, req)
	scheme, _, _ := strings.Cut(req.Header.Get("Authorization"), " ")
	r.mu.Lock()
	defer r.mu.Unlock()
	r.requests = append(r.requests, Request{Method: req.Method, Path: req.URL.Path, Authorization: strings.ToLower(scheme), Status: recorded.status})
	if recorded.status == http.StatusOK && strings.HasPrefix(req.URL.Path, "/v2/") {
		r.served += recorded.bytes
	}
}

func (r *Registry) route(w http.ResponseWriter, req *http.Request) {
	if req.Method != http.MethodGet && req.Method != http.MethodHead {
		http.Error(w, "read-only", http.StatusMethodNotAllowed)
		return
	}
	if req.URL.Path == "/token" {
		r.token(w, req)
		return
	}
	rest, ok := strings.CutPrefix(req.URL.Path, "/v2/")
	if !ok {
		http.NotFound(w, req)
		return
	}
	var repository, kind, name string
	for _, separator := range []string{"/manifests/", "/blobs/"} {
		if at := strings.LastIndex(rest, separator); at >= 0 {
			repository, kind, name = rest[:at], strings.Trim(separator, "/"), rest[at+len(separator):]
		}
	}
	if !r.authorized(req, repository) {
		r.challenge(w, repository)
		return
	}
	if rest == "" {
		w.WriteHeader(http.StatusOK)
		return
	}
	r.mu.Lock()
	dir, known := r.repositories[repository]
	corrupt := r.corrupt[name]
	index := r.indexes[name]
	r.mu.Unlock()
	named := digest.Digest(name)
	if !known || kind == "" || named.Validate() != nil {
		// Tags are not served: everything is asked for by digest.
		http.Error(w, `{"errors":[{"code":"MANIFEST_UNKNOWN"}]}`, http.StatusNotFound)
		return
	}
	// The blobs of a repository are read below its directory, and nowhere else.
	blobs, err := os.OpenRoot(filepath.Join(dir, ociImageSpecV1.ImageBlobsDir))
	if err != nil {
		http.Error(w, `{"errors":[{"code":"BLOB_UNKNOWN"}]}`, http.StatusNotFound)
		return
	}
	defer blobs.Close()
	blobPath := filepath.Join(named.Algorithm().String(), named.Encoded())
	if kind == "blobs" && !corrupt && index == nil {
		file, err := blobs.Open(blobPath)
		if err != nil {
			http.Error(w, `{"errors":[{"code":"BLOB_UNKNOWN"}]}`, http.StatusNotFound)
			return
		}
		defer file.Close()
		info, err := file.Stat()
		if err != nil {
			http.Error(w, err.Error(), http.StatusInternalServerError)
			return
		}
		w.Header().Set("Content-Type", "application/octet-stream")
		w.Header().Set("Docker-Content-Digest", name)
		w.Header().Set("Content-Length", fmt.Sprint(info.Size()))
		w.WriteHeader(http.StatusOK)
		if req.Method == http.MethodGet {
			_, _ = io.Copy(w, file)
		}
		return
	}
	data := index
	if data == nil {
		data, err = blobs.ReadFile(blobPath)
		if err != nil {
			http.Error(w, `{"errors":[{"code":"BLOB_UNKNOWN"}]}`, http.StatusNotFound)
			return
		}
	}
	contentType := "application/octet-stream"
	if kind == "manifests" {
		var document struct {
			MediaType string `json:"mediaType"`
		}
		_ = json.Unmarshal(data, &document)
		contentType = document.MediaType
	}
	if corrupt {
		data = []byte(strings.Repeat("x", len(data)))
	}
	w.Header().Set("Content-Type", contentType)
	w.Header().Set("Docker-Content-Digest", name)
	// Served as the content it is, with its length, and without a body for HEAD.
	http.ServeContent(w, req, "", time.Time{}, bytes.NewReader(data))
}

func (r *Registry) challenge(w http.ResponseWriter, repository string) {
	switch r.auth {
	case AuthBasic:
		w.Header().Set("WWW-Authenticate", `Basic realm="registry"`)
	default:
		challenge := fmt.Sprintf(`Bearer realm="%s/token",service="fetchtest"`, r.server.URL)
		if repository != "" {
			challenge += fmt.Sprintf(`,scope="repository:%s:pull"`, repository)
		}
		w.Header().Set("WWW-Authenticate", challenge)
	}
	http.Error(w, `{"errors":[{"code":"UNAUTHORIZED"}]}`, http.StatusUnauthorized)
}

func (r *Registry) authorized(req *http.Request, repository string) bool {
	switch r.auth {
	case AuthNone:
		return true
	case AuthBasic:
		user, secret, ok := req.BasicAuth()
		return ok && user == r.user && secret == r.secret
	default:
		token, ok := strings.CutPrefix(req.Header.Get("Authorization"), "Bearer ")
		return ok && r.accepts(token, repository)
	}
}

// claims is the payload of a token of the registry.
type claims struct {
	Issuer   string `json:"iss"`
	Audience string `json:"aud"`
	Expires  int64  `json:"exp"`
	Issued   int64  `json:"iat"`
	// ID makes every token another one, as the token services of registries do: two
	// tokens for the same scope that were issued in the same second differ.
	ID     string   `json:"jti"`
	Access []access `json:"access"`
}

type access struct {
	Type    string   `json:"type"`
	Name    string   `json:"name"`
	Actions []string `json:"actions"`
}

func (r *Registry) token(w http.ResponseWriter, req *http.Request) {
	user, secret, hasCredential := req.BasicAuth()
	switch {
	case hasCredential && (user != r.user || secret != r.secret):
		http.Error(w, "unauthorized", http.StatusUnauthorized)
		return
	case !hasCredential && r.auth != AuthAnonymousToken:
		http.Error(w, "unauthorized", http.StatusUnauthorized)
		return
	case r.auth == AuthBasic || r.auth == AuthNone:
		http.NotFound(w, req)
		return
	}
	var granted []access
	for _, scope := range strings.Fields(req.URL.Query().Get("scope")) {
		parts := strings.Split(scope, ":")
		if len(parts) != 3 || parts[0] != "repository" {
			continue
		}
		actions := []string{}
		if slices.Contains(strings.Split(parts[2], ","), "pull") {
			actions = append(actions, "pull")
		}
		if r.shape == TokenWide {
			actions = []string{"pull", "push", "delete"}
		}
		granted = append(granted, access{Type: "repository", Name: parts[1], Actions: actions})
	}
	now := r.now()
	var token string
	if r.shape == TokenOpaque {
		random := make([]byte, 24)
		_, _ = rand.Read(random)
		token = "opaque-" + base64.RawURLEncoding.EncodeToString(random)
		r.mu.Lock()
		r.tokens = append(r.tokens, token)
		r.mu.Unlock()
	} else {
		id := make([]byte, 12)
		_, _ = rand.Read(id)
		token = r.sign(claims{
			Issuer: "fetchtest", Audience: req.URL.Query().Get("service"), ID: base64.RawURLEncoding.EncodeToString(id),
			Issued: now.Unix(), Expires: now.Add(r.lifetime).Unix(), Access: granted,
		})
		r.mu.Lock()
		r.tokens = append(r.tokens, token)
		r.mu.Unlock()
	}
	body, err := json.Marshal(map[string]any{
		"token": token, "expires_in": int64(r.lifetime / time.Second), "issued_at": now.UTC().Format(time.RFC3339),
	}, runtime.JSONOptions)
	if err != nil {
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}
	w.Header().Set("Content-Type", "application/json")
	_, _ = w.Write(body)
}

// sign returns a token in the form of a JSON Web Token, signed with the key of the
// registry.
func (r *Registry) sign(c claims) string {
	header := base64.RawURLEncoding.EncodeToString([]byte(`{"alg":"HS256","typ":"JWT"}`))
	payload, err := json.Marshal(c, runtime.JSONOptions)
	require.NoError(r.tb, err)
	signed := header + "." + base64.RawURLEncoding.EncodeToString(payload)
	mac := hmac.New(sha256.New, r.key)
	_, _ = io.WriteString(mac, signed)
	return signed + "." + base64.RawURLEncoding.EncodeToString(mac.Sum(nil))
}

// accepts reports whether a token allows pulling from a repository now.
func (r *Registry) accepts(token, repository string) bool {
	if r.shape == TokenOpaque {
		r.mu.Lock()
		defer r.mu.Unlock()
		return slices.Contains(r.tokens, token)
	}
	parts := strings.Split(token, ".")
	if len(parts) != 3 {
		return false
	}
	mac := hmac.New(sha256.New, r.key)
	_, _ = io.WriteString(mac, parts[0]+"."+parts[1])
	signature, err := base64.RawURLEncoding.DecodeString(parts[2])
	if err != nil || !hmac.Equal(signature, mac.Sum(nil)) {
		return false
	}
	payload, err := base64.RawURLEncoding.DecodeString(parts[1])
	if err != nil {
		return false
	}
	var c claims
	if err := json.Unmarshal(payload, &c); err != nil || r.now().Unix() >= c.Expires {
		return false
	}
	if repository == "" {
		return true
	}
	return slices.ContainsFunc(c.Access, func(a access) bool {
		return a.Type == "repository" && a.Name == repository && slices.Contains(a.Actions, "pull")
	})
}
