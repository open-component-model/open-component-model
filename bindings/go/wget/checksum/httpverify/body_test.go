package httpverify_test

import (
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"

	godigest "github.com/opencontainers/go-digest"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"ocm.software/open-component-model/bindings/go/blob"
	checksumhttpv1alpha1 "ocm.software/open-component-model/bindings/go/configuration/checksum/http/v1alpha1/spec"
	constructorruntime "ocm.software/open-component-model/bindings/go/constructor/runtime"
	descriptor "ocm.software/open-component-model/bindings/go/descriptor/runtime"
	"ocm.software/open-component-model/bindings/go/http/redact"
	"ocm.software/open-component-model/bindings/go/runtime"
	"ocm.software/open-component-model/bindings/go/wget/checksum"
	"ocm.software/open-component-model/bindings/go/wget/checksum/httpverify"
	"ocm.software/open-component-model/bindings/go/wget/input"
	"ocm.software/open-component-model/bindings/go/wget/internal/download"
	"ocm.software/open-component-model/bindings/go/wget/repository"
	accessv1 "ocm.software/open-component-model/bindings/go/wget/spec/access/v1"
	credv1 "ocm.software/open-component-model/bindings/go/wget/spec/credentials/v1"
	inputv1 "ocm.software/open-component-model/bindings/go/wget/spec/input/v1"
)

func TestBodyVerifier_ResponseHeaders(t *testing.T) {
	t.Parallel()
	sha := strings.Repeat("ab", 32)
	var fileGETs atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		fileGETs.Add(1)
		_, _ = io.WriteString(w, sha)
	}))
	t.Cleanup(srv.Close)
	t.Cleanup(func() { assert.Equal(t, int32(1), fileGETs.Load()) })
	verifier := httpverify.NewBodyVerifier(srv.Client(), nil,
		download.Request{URL: redact.SecretURL(srv.URL + "/resource")},
		checksum.Policy{Sources: checksum.BuiltinSources(), OnMissing: checksum.Fail})
	for _, value := range []string{"", sha, strings.Repeat("0", 64)} {
		t.Run("header="+value, func(t *testing.T) {
			t.Parallel()
			header := http.Header{}
			if value != "" {
				header.Set("X-Checksum-Sha256", value)
			}
			require.NoError(t, verifier.CheckHeader(t.Context(), header))
			err := verifier.Verify(t.Context(), header, download.Computed{Content: map[string]string{"SHA-256": sha}})
			if value == "" || value == sha {
				require.NoError(t, err)
			} else {
				require.ErrorContains(t, err, "checksum mismatch")
			}
		})
	}
}

func TestBodyVerifier_DownloadCallers(t *testing.T) {
	t.Parallel()
	content := []byte("hello world")
	sha := godigest.FromBytes(content).Encoded()
	bad := strings.Repeat("0", 64)
	padding := strings.Repeat(" ", (4<<10)-len(sha))
	const (
		requireMode = checksumhttpv1alpha1.ChecksumModeRequire
		preferMode  = checksumhttpv1alpha1.ChecksumModePrefer
		skipMode    = checksumhttpv1alpha1.ChecksumModeSkip
	)
	for _, caller := range []string{"access", "input"} {
		for _, tt := range []struct {
			name         string
			mode         checksumhttpv1alpha1.ChecksumMode
			file         string
			header       string
			headerName   string
			verb         string
			body         []byte
			badPin       bool
			redirect     bool
			noRedirect   bool
			noCreds      bool
			wantErr      string
			wantFileGETs int32
		}{
			{name: "Require checksum file", mode: requireMode, file: strings.ToUpper(sha) + "  resource\n", wantFileGETs: 1},
			{name: "Prefer checksum file", mode: preferMode, file: sha, wantFileGETs: 1},
			{name: "multi-line matching entry", mode: requireMode, file: bad + "  other\n" + sha + "  resource\n", wantFileGETs: 1},
			{name: "multi-line no matching entry", mode: requireMode, file: sha + "  other\n" + bad + "  another\n", wantErr: "onMissing", wantFileGETs: 1},
			{name: "Require truncated token", mode: requireMode, file: padding + sha + "Z", wantErr: "onMissing", wantFileGETs: 1},
			{name: "Prefer truncated token", mode: preferMode, file: padding + bad + "Z", wantFileGETs: 1},
			{name: "token ends at look-ahead limit", mode: requireMode, file: padding + " " + sha + "Z", wantErr: "onMissing", wantFileGETs: 1},
			{name: "EOF at read limit", mode: requireMode, file: padding + sha, wantFileGETs: 1},
			{name: "delimiter after read limit", mode: requireMode, file: padding + sha + " resource\n", wantFileGETs: 1},
			{name: "long filename", mode: requireMode, file: sha + " " + strings.Repeat("filename", 1024), wantFileGETs: 1},
			{name: "Require mismatch", mode: requireMode, file: bad, wantErr: "checksum mismatch", wantFileGETs: 1},
			{name: "Prefer mismatch", mode: preferMode, file: bad, wantErr: "checksum mismatch", wantFileGETs: 1},
			{name: "Require missing", mode: requireMode, wantErr: "onMissing", wantFileGETs: 1},
			{name: "Require malformed", mode: requireMode, file: "malformed", wantErr: "onMissing", wantFileGETs: 1},
			{name: "Prefer missing", mode: preferMode, wantFileGETs: 1},
			{name: "Prefer malformed", mode: preferMode, file: "malformed", wantFileGETs: 1},
			{name: "header precedence", mode: requireMode, file: sha, header: bad, wantErr: "checksum mismatch"},
			{name: "SHA-1 header still accepted", mode: requireMode, file: bad, headerName: "X-Checksum-Sha1", header: "2aae6c35c94fcfb415dbe95f408b9ce91ee846ed"},
			{name: "pinned digest still checked", mode: requireMode, file: sha, badPin: true, wantErr: "digest mismatch", wantFileGETs: 1},
			{name: "Skip", mode: skipMode, file: bad},
			{name: "non-GET", mode: preferMode, file: bad, verb: http.MethodPost},
			{name: "request body", mode: preferMode, file: bad, body: []byte("selector")},
			{name: "credentialed redirect", mode: requireMode, redirect: true, wantErr: "onMissing", wantFileGETs: 1},
			{name: "noRedirect without credentials", mode: requireMode, redirect: true, noRedirect: true, noCreds: true, wantErr: "onMissing", wantFileGETs: 1},
		} {
			t.Run(caller+"/"+tt.name, func(t *testing.T) {
				t.Parallel()
				var artifactGETs, fileGETs, headRequests atomic.Int32
				srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
					assert.Equal(t, "token=x", r.URL.RawQuery)
					assert.Equal(t, "selected", r.Header.Get("X-Representation"))
					if tt.noCreds {
						assert.Empty(t, r.Header.Get("Authorization"))
					} else {
						assert.Equal(t, "Bearer secret", r.Header.Get("Authorization"))
					}
					switch r.URL.Path {
					case "/resource":
						if r.Method == http.MethodHead {
							headRequests.Add(1)
							return
						}
						verb := tt.verb
						if verb == "" {
							verb = http.MethodGet
						}
						assert.Equal(t, verb, r.Method, "verification must not add a HEAD request")
						artifactGETs.Add(1)
						if tt.header != "" {
							name := tt.headerName
							if name == "" {
								name = "X-Checksum-Sha256"
							}
							w.Header().Set(name, tt.header)
						}
						_, _ = w.Write(content)
					case "/resource.sha256":
						assert.Equal(t, http.MethodGet, r.Method)
						fileGETs.Add(1)
						switch {
						case tt.redirect:
							http.Redirect(w, r, "/unexpected", http.StatusFound)
						case tt.file == "":
							http.NotFound(w, r)
						default:
							_, _ = io.WriteString(w, tt.file)
						}
					default:
						t.Errorf("unexpected request: %s", r.URL)
						http.NotFound(w, r)
					}
				}))
				t.Cleanup(srv.Close)
				cfg := &checksumhttpv1alpha1.Config{Mode: tt.mode}
				var creds runtime.Typed
				if !tt.noCreds {
					creds = &credv1.WgetCredentials{Type: credv1.WgetCredentialsVersionedType, IdentityToken: "secret"}
				}
				url := srv.URL + "/resource?token=x"
				header := map[string][]string{"X-Representation": {"selected"}}
				pin := &descriptor.Digest{HashAlgorithm: "SHA-256", NormalisationAlgorithm: "genericBlobDigest/v1", Value: sha}
				if tt.badPin {
					pin.Value = bad
				}
				var b blob.ReadOnlyBlob
				if caller == "access" {
					repo := repository.NewResourceRepository(repository.WithHTTPClient(srv.Client()), repository.WithChecksumConfig(cfg))
					var err error
					b, err = repo.DownloadResource(t.Context(), &descriptor.Resource{
						Digest: pin, Access: &accessv1.Wget{
							Type: runtime.NewVersionedType("Wget", "v1"), URL: redact.SecretURL(url), Header: header, Verb: tt.verb, Body: tt.body, NoRedirect: tt.noRedirect,
						},
					}, creds)
					require.NoError(t, err)
				} else {
					method := &input.InputMethod{ChecksumConfig: cfg}
					result, err := method.ProcessResource(t.Context(), &constructorruntime.Resource{
						Digest: &constructorruntime.Digest{HashAlgorithm: pin.HashAlgorithm, NormalisationAlgorithm: pin.NormalisationAlgorithm, Value: pin.Value},
						Input: &inputv1.Wget{
							Type: runtime.NewVersionedType("Wget", "v1"), URL: redact.SecretURL(url), Header: header, Verb: tt.verb, Body: tt.body, NoRedirect: tt.noRedirect,
						},
					}, creds)
					require.NoError(t, err)
					b = result.ProcessedBlobData
				}
				assert.Zero(t, artifactGETs.Load(), "construction must remain lazy")
				assert.Zero(t, fileGETs.Load(), "construction must not fetch the checksum file")
				reads := 1
				if tt.wantErr == "" && tt.verb == "" {
					reads = 2
				}
				for range reads {
					rc, err := b.ReadCloser()
					require.NoError(t, err)
					got, readErr := io.ReadAll(rc)
					closeErr := rc.Close()
					if tt.wantErr != "" {
						require.ErrorContains(t, readErr, tt.wantErr)
						if tt.wantErr == "onMissing" {
							assert.Empty(t, got, "Require must reject before reading the body")
						}
						if strings.Contains(tt.wantErr, "mismatch") {
							require.ErrorContains(t, closeErr, tt.wantErr)
						}
					} else {
						require.NoError(t, readErr)
						require.NoError(t, closeErr)
						assert.Equal(t, content, got)
					}
				}
				if tt.wantErr == "" {
					assert.Zero(t, headRequests.Load(), "checksum verification must not add HEAD requests")
				}
				assert.Equal(t, int32(reads), artifactGETs.Load())
				assert.Equal(t, tt.wantFileGETs, fileGETs.Load(), "checksum-file result must be reused")
			})
		}
	}
}

func TestBodyVerifier_HeaderAuthRedirectGuard(t *testing.T) {
	t.Parallel()
	sha := strings.Repeat("ab", 32)
	policy := checksum.Policy{Sources: checksum.BuiltinSources(), OnMissing: checksum.Fail}

	for _, tt := range []struct {
		name   string
		header map[string][]string
	}{
		{name: "Authorization", header: map[string][]string{"Authorization": {"Bearer secret"}}},
		{name: "lowercase authorization", header: map[string][]string{"authorization": {"Bearer secret"}}},
		{name: "Proxy-Authorization", header: map[string][]string{"Proxy-Authorization": {"Basic c2VjcmV0"}}},
		{name: "Cookie", header: map[string][]string{"Cookie": {"session=secret"}}},
	} {
		t.Run("refuses downgrade redirect/"+tt.name, func(t *testing.T) {
			t.Parallel()
			var plainHits atomic.Int32
			plain := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				plainHits.Add(1)
				_, _ = io.WriteString(w, sha)
			}))
			t.Cleanup(plain.Close)

			tlsSrv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.URL.Path == "/resource.sha256" {
					http.Redirect(w, r, plain.URL+"/downgraded.sha256", http.StatusFound)
					return
				}
				http.NotFound(w, r)
			}))
			t.Cleanup(tlsSrv.Close)

			v := httpverify.NewBodyVerifier(tlsSrv.Client(), nil, download.Request{
				URL:    redact.SecretURL(tlsSrv.URL + "/resource"),
				Header: tt.header,
			}, policy)
			err := v.CheckHeader(t.Context(), http.Header{})
			require.ErrorContains(t, err, "onMissing")
			assert.Zero(t, plainHits.Load(), "redirect target must not be contacted")
		})
	}

	t.Run("direct authenticated checksum file succeeds", func(t *testing.T) {
		t.Parallel()
		var gotAuth atomic.Value
		tlsSrv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.URL.Path == "/resource.sha256" {
				gotAuth.Store(r.Header.Get("Authorization"))
				_, _ = io.WriteString(w, sha)
				return
			}
			http.NotFound(w, r)
		}))
		t.Cleanup(tlsSrv.Close)

		v := httpverify.NewBodyVerifier(tlsSrv.Client(), nil, download.Request{
			URL:    redact.SecretURL(tlsSrv.URL + "/resource"),
			Header: map[string][]string{"Authorization": {"Bearer secret"}},
		}, policy)
		require.NoError(t, v.CheckHeader(t.Context(), http.Header{}))
		require.NoError(t, v.Verify(t.Context(), http.Header{}, download.Computed{
			Content: map[string]string{"SHA-256": sha},
		}))
		assert.Equal(t, "Bearer secret", gotAuth.Load())
	})
}
