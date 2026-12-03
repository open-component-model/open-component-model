package fetch

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"ocm.software/open-component-model/bindings/go/blob/direct"
	"ocm.software/open-component-model/bindings/go/scan"
	"ocm.software/open-component-model/bindings/go/scan/fetch/fetchtest"
	"ocm.software/open-component-model/bindings/go/scan/internal/benchdata"
	"ocm.software/open-component-model/bindings/go/scan/ocilayout"
)

const (
	testUser   = "puller"
	testSecret = "long-lived-registry-login"
)

// serve starts a registry with the generated layout of two images and one attestation
// manifest as the repository "team/app", and returns it with what the layout holds.
func serve(t *testing.T, opts ...fetchtest.Option) (*fetchtest.Registry, benchdata.Layout, scan.Reference) {
	t.Helper()
	var archive bytes.Buffer
	description, err := benchdata.OCILayout(&archive, 2, 0)
	require.NoError(t, err)
	registry := fetchtest.NewRegistry(t, opts...)
	root := registry.AddLayoutBlob("team/app", direct.NewFromBytes(archive.Bytes(), direct.WithMediaType(description.MediaType)))
	require.Equal(t, description.Index, root)
	return registry, description, scan.Reference{OCI: registry.Host() + "/team/app@" + root}
}

func plain(string) bool { return true }

// token asks the token service of the registry for a pull token, as a caller does that
// makes a reference.
func token(t *testing.T, registry *fetchtest.Registry, repository string) *scan.Credential {
	t.Helper()
	request, err := http.NewRequestWithContext(t.Context(), http.MethodGet, registry.URL()+"/v2/"+repository+"/manifests/sha256:"+strings.Repeat("0", 64), nil)
	require.NoError(t, err)
	answer, err := registry.Client().Do(request)
	require.NoError(t, err)
	require.NoError(t, answer.Body.Close())
	challenge := ParseChallenge(answer.Header)
	require.True(t, challenge.Bearer)
	issued, err := RequestToken(t.Context(), registry.Client(), TokenRequest{
		Challenge: challenge, Scope: PullScope(repository), Username: testUser, Secret: testSecret, PlainHTTP: true,
	})
	require.NoError(t, err)
	registry.Reset()
	return &scan.Credential{BearerToken: issued.Value, ExpiresAt: issued.ExpiresAt}
}

func TestLayoutHoldsEveryPlatformOfTheArtifact(t *testing.T) {
	registry, description, ref := serve(t)
	dir := filepath.Join(t.TempDir(), "layout")
	fetched, err := New(WithPlainHTTP(plain), WithHTTPClient(registry.Client())).Layout(t.Context(), ref, dir)
	require.NoError(t, err)
	require.Equal(t, description.Index, fetched.Root.Digest.String())
	require.Positive(t, fetched.LayerBytes)
	require.Equal(t, registry.Served(), fetched.Bytes, "what was downloaded is what the registry sent")

	// The layout reads like the one a scanner is sent: the same images, by platform.
	images, err := ocilayout.Images(dir)
	require.NoError(t, err)
	require.Len(t, images, 2)
	for i, want := range []benchdata.Image{description.Images[0], description.Images[1]} {
		require.Equal(t, want.Platform, images[i].Platform)
		require.Equal(t, want.Digest, images[i].Digest)
		layers, err := ocilayout.Layers(dir, images[i].Digest)
		require.NoError(t, err)
		require.NotEmpty(t, layers)
	}
	// The attestation manifest is part of the artifact and is fetched with it.
	for _, attestation := range description.Attestations {
		require.FileExists(t, filepath.Join(dir, "blobs", "sha256", strings.TrimPrefix(attestation, "sha256:")))
	}
	for _, request := range registry.Requests() {
		require.Empty(t, request.Authorization, "nothing is sent that was not given")
		require.Equal(t, http.StatusOK, request.Status)
	}
}

func TestUnitsOfAReferenceAreThoseOfTheLayout(t *testing.T) {
	registry, description, ref := serve(t)
	tempDir := t.TempDir()
	target := scan.Target{Kind: scan.TargetKindReference, Parts: []scan.Part{{Reference: &ref}}}
	units, cleanup, err := New(WithPlainHTTP(plain), WithHTTPClient(registry.Client())).Units(t.Context(), target, tempDir)
	require.NoError(t, err)
	require.Len(t, units, 2)
	for i, unit := range units {
		// A driver runs its tool on a fetched unit as on one it was sent.
		require.Equal(t, scan.TargetKindOCILayout, unit.Kind)
		require.Equal(t, description.Images[i].Platform, unit.Platform)
		require.Equal(t, description.Images[i].Digest, unit.Digest)
		require.True(t, filepath.IsAbs(unit.Path))
		require.NoError(t, unit.Activate())
		images, err := ocilayout.Images(unit.Path)
		require.NoError(t, err)
		require.Len(t, images, 1)
		require.Equal(t, unit.Digest, images[0].Digest)
	}
	cleanup()
	entries, err := os.ReadDir(tempDir)
	require.NoError(t, err)
	require.Empty(t, entries)

	t.Run("content is laid out as before", func(t *testing.T) {
		document := direct.NewFromBytes([]byte(`{"bomFormat":"CycloneDX"}`))
		units, cleanup, err := New().Units(t.Context(), scan.Target{Kind: scan.TargetKindSBOM, Parts: []scan.Part{{Content: document}}}, t.TempDir())
		defer cleanup()
		require.NoError(t, err)
		require.Len(t, units, 1)
		require.Equal(t, scan.TargetKindSBOM, units[0].Kind)
	})
}

func TestCredentialIsUsedForTheRegistryAndNowhereElse(t *testing.T) {
	registry, _, ref := serve(t, fetchtest.WithAuth(fetchtest.AuthToken, testUser, testSecret))
	ref.Credential = token(t, registry, "team/app")
	fetcher := New(WithPlainHTTP(plain), WithHTTPClient(registry.Client()))

	_, err := fetcher.Layout(t.Context(), ref, filepath.Join(t.TempDir(), "layout"))
	require.NoError(t, err)
	for _, request := range registry.Requests() {
		require.Equal(t, "bearer", request.Authorization)
		require.NotEqual(t, "/token", request.Path, "a fetch with a credential asks for no other")
	}

	t.Run("a token for another repository is refused", func(t *testing.T) {
		other := ref
		other.Credential = token(t, registry, "team/other")
		_, err := fetcher.Layout(t.Context(), other, filepath.Join(t.TempDir(), "layout"))
		require.ErrorIs(t, err, ErrCredentialRefused)
		require.ErrorIs(t, err, scan.ErrFetch)
		require.NotContains(t, err.Error(), other.Credential.BearerToken)
	})
	t.Run("without credential nothing is handed out", func(t *testing.T) {
		anonymous := ref
		anonymous.Credential = nil
		_, err := fetcher.Layout(t.Context(), anonymous, filepath.Join(t.TempDir(), "layout"))
		require.ErrorIs(t, err, ErrCredentialRefused)
		require.ErrorIs(t, err, scan.ErrFetch)
	})
}

func TestRegistryThatHandsOutTokensToAnybody(t *testing.T) {
	registry, description, ref := serve(t, fetchtest.WithAuth(fetchtest.AuthAnonymousToken, testUser, testSecret))
	dir := filepath.Join(t.TempDir(), "layout")
	_, err := New(WithPlainHTTP(plain), WithHTTPClient(registry.Client())).Layout(t.Context(), ref, dir)
	require.NoError(t, err)
	images, err := ocilayout.Images(dir)
	require.NoError(t, err)
	require.Len(t, images, len(description.Images))
	require.Len(t, registry.Tokens(), 1, "the token is asked for once")
}

func TestRegistryWithStaticCredentialsOnly(t *testing.T) {
	registry, _, ref := serve(t, fetchtest.WithAuth(fetchtest.AuthBasic, testUser, testSecret))
	_, err := New(WithPlainHTTP(plain), WithHTTPClient(registry.Client())).Layout(t.Context(), ref, filepath.Join(t.TempDir(), "layout"))
	require.ErrorIs(t, err, ErrCredentialRefused)
	require.ErrorIs(t, err, scan.ErrFetch)
}

func TestContentWithAnotherDigestIsNotScanned(t *testing.T) {
	for _, what := range []string{"root manifest", "image manifest", "layer"} {
		t.Run(what, func(t *testing.T) {
			registry, description, ref := serve(t)
			fetcher := New(WithPlainHTTP(plain), WithHTTPClient(registry.Client()))
			switch what {
			case "root manifest":
				registry.Corrupt(description.Index)
			case "image manifest":
				registry.Corrupt(description.Images[1].Digest)
			case "layer":
				dir := filepath.Join(t.TempDir(), "intact")
				_, err := fetcher.Layout(t.Context(), ref, dir)
				require.NoError(t, err)
				layers, err := ocilayout.Layers(dir, description.Images[0].Digest)
				require.NoError(t, err)
				registry.Corrupt(layers[0].Digest)
			}

			tempDir := t.TempDir()
			units, cleanup, err := fetcher.Units(t.Context(), scan.Target{Kind: scan.TargetKindReference, Parts: []scan.Part{{Reference: &ref}}}, tempDir)
			defer cleanup()
			require.ErrorIs(t, err, ErrDigestMismatch)
			require.ErrorIs(t, err, scan.ErrFetch)
			require.Nil(t, units, "nothing is scanned")
			entries, err := os.ReadDir(tempDir)
			require.NoError(t, err)
			require.Empty(t, entries, "nothing of the fetch is kept")
		})
	}

	t.Run("a digest the repository does not have", func(t *testing.T) {
		registry, _, ref := serve(t)
		ref.OCI = registry.Host() + "/team/app@sha256:" + strings.Repeat("a", 64)
		_, err := New(WithPlainHTTP(plain), WithHTTPClient(registry.Client())).Layout(t.Context(), ref, filepath.Join(t.TempDir(), "layout"))
		require.ErrorIs(t, err, scan.ErrFetch)
		require.ErrorContains(t, err, "404")
	})
}

func TestExpiredCredential(t *testing.T) {
	t.Run("before the fetch: the registry is not asked", func(t *testing.T) {
		registry, _, ref := serve(t, fetchtest.WithAuth(fetchtest.AuthToken, testUser, testSecret))
		ref.Credential = token(t, registry, "team/app")
		ref.Credential.ExpiresAt = time.Now().Add(-time.Second)
		_, err := New(WithPlainHTTP(plain), WithHTTPClient(registry.Client())).Layout(t.Context(), ref, filepath.Join(t.TempDir(), "layout"))
		require.ErrorIs(t, err, ErrCredentialExpired)
		require.ErrorIs(t, err, scan.ErrFetch)
		require.Empty(t, registry.Requests())
		require.NotContains(t, err.Error(), ref.Credential.BearerToken)
	})
	t.Run("during the fetch: it fails and says why", func(t *testing.T) {
		now := time.Now()
		clock := func() time.Time { return now }
		registry, _, ref := serve(t, fetchtest.WithAuth(fetchtest.AuthToken, testUser, testSecret),
			fetchtest.WithTokens(fetchtest.TokenScoped, time.Minute), fetchtest.WithClock(clock))
		ref.Credential = token(t, registry, "team/app")
		ref.Credential.ExpiresAt = now.Add(time.Minute)

		// The token runs out between the answer of the registry to the first request
		// and the second one: there is no renewal.
		client := *registry.Client()
		client.Transport = roundTrip(func(request *http.Request) (*http.Response, error) {
			answer, err := registry.Client().Transport.RoundTrip(request)
			now = now.Add(2 * time.Minute)
			return answer, err
		})
		fetcher := New(WithPlainHTTP(plain), WithHTTPClient(&client))
		fetcher.now = clock
		_, err := fetcher.Layout(t.Context(), ref, filepath.Join(t.TempDir(), "layout"))
		require.ErrorIs(t, err, ErrCredentialExpired)
		require.ErrorIs(t, err, scan.ErrFetch)
		require.NotContains(t, err.Error(), ref.Credential.BearerToken)
		require.Empty(t, registry.Tokens()[1:], "no other token is asked for")
	})
}

type roundTrip func(*http.Request) (*http.Response, error)

func (f roundTrip) RoundTrip(request *http.Request) (*http.Response, error) { return f(request) }

func TestMaxBytesBoundsAFetchBeforeItDownloads(t *testing.T) {
	registry, _, ref := serve(t)
	var tooLarge *TooLargeError

	whole, err := New(WithPlainHTTP(plain), WithHTTPClient(registry.Client()), WithMaxBytes(1<<30)).Layout(t.Context(), ref, filepath.Join(t.TempDir(), "layout"))
	require.NoError(t, err)

	// Room for the manifests and the configs and for all layers but one byte.
	registry.Reset()
	limit := whole.Bytes - 1
	_, err = New(WithPlainHTTP(plain), WithHTTPClient(registry.Client()), WithMaxBytes(limit)).Layout(t.Context(), ref, filepath.Join(t.TempDir(), "layout"))
	require.ErrorAs(t, err, &tooLarge)
	require.ErrorIs(t, err, scan.ErrFetch)
	require.Equal(t, limit, tooLarge.Limit)
	asked := registry.Requests()
	layers := layersOf(t, registry, ref)
	for _, request := range asked {
		for _, layer := range layers {
			require.NotContains(t, request.Path, layer, "no layer is asked for when the layers together are too much")
		}
	}

	// Not even room for the manifests.
	_, err = New(WithPlainHTTP(plain), WithHTTPClient(registry.Client()), WithMaxBytes(100)).Layout(t.Context(), ref, filepath.Join(t.TempDir(), "layout"))
	require.ErrorAs(t, err, &tooLarge)
}

// layersOf returns the digests of the layers of the images a reference names.
func layersOf(t *testing.T, registry *fetchtest.Registry, ref scan.Reference) []string {
	t.Helper()
	artifact, err := New(WithPlainHTTP(plain), WithHTTPClient(registry.Client())).Open(t.Context(), ref, filepath.Join(t.TempDir(), "layout"))
	require.NoError(t, err)
	require.NoError(t, artifact.Close())
	var layers []string
	for _, layer := range artifact.Layers() {
		layers = append(layers, layer.Digest.String())
	}
	return layers
}

func TestArtifactLetsADriverFetchTheLayersItNeeds(t *testing.T) {
	registry, description, ref := serve(t)
	dir := filepath.Join(t.TempDir(), "layout")
	fetcher := New(WithPlainHTTP(plain), WithHTTPClient(registry.Client()))
	artifact, err := fetcher.Open(t.Context(), ref, dir)
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, artifact.Close()) })
	require.Equal(t, description.Index, artifact.Root().Digest.String())
	require.Positive(t, artifact.LayerBytes())
	for _, request := range registry.Requests() {
		for _, layer := range artifact.Layers() {
			require.NotContains(t, request.Path, layer.Digest.String(), "no layer is fetched before it is asked for")
		}
	}

	// The images are known, with their layers and diff IDs, before a layer is there.
	images, err := ocilayout.Images(dir)
	require.NoError(t, err)
	require.Len(t, images, 2)
	require.Equal(t, description.Images[0].Digest, images[0].Digest)
	first, err := ocilayout.LayerIDs(dir, images[0].Digest)
	require.NoError(t, err)
	require.Len(t, first, 1)
	_, err = ocilayout.Layers(dir, images[0].Digest)
	require.ErrorContains(t, err, "is not in the oci layout")

	// One layer is fetched; the other image stays without.
	before := artifact.Bytes()
	require.NoError(t, artifact.Fetch(t.Context(), first[0].Descriptor))
	require.Equal(t, before+first[0].Descriptor.Size, artifact.Bytes())
	require.NoError(t, ocilayout.VerifyDiffID(t.Context(), dir, first[0]))
	_, err = ocilayout.Layers(dir, images[0].Digest)
	require.NoError(t, err)
	_, err = ocilayout.Layers(dir, images[1].Digest)
	require.ErrorContains(t, err, "is not in the oci layout")
	require.NoError(t, artifact.Fetch(t.Context(), first[0].Descriptor), "a layer that is there is not fetched again")
	require.Equal(t, before+first[0].Descriptor.Size, artifact.Bytes())

	t.Run("what is no layer of the artifact is not fetched", func(t *testing.T) {
		require.ErrorContains(t, artifact.Fetch(t.Context(), artifact.Root()), "is no layer of the artifact")
	})
	t.Run("the bound counts what is downloaded", func(t *testing.T) {
		var tooLarge *TooLargeError
		bounded, err := New(WithPlainHTTP(plain), WithHTTPClient(registry.Client()), WithMaxBytes(before+first[0].Descriptor.Size)).
			Open(t.Context(), ref, filepath.Join(t.TempDir(), "layout"))
		require.NoError(t, err)
		t.Cleanup(func() { require.NoError(t, bounded.Close()) })
		require.NoError(t, bounded.Fetch(t.Context(), first[0].Descriptor))
		registry.Reset()
		err = bounded.Fetch(t.Context(), bounded.Layers()...)
		require.ErrorAs(t, err, &tooLarge)
		require.ErrorIs(t, err, scan.ErrFetch)
		require.Empty(t, registry.Requests(), "nothing is asked for that would go beyond the bound")
	})
}

func TestRegistryIsReadWithTLSUnlessToldOtherwise(t *testing.T) {
	registry, _, ref := serve(t)
	_, err := New(WithHTTPClient(registry.Client())).Layout(t.Context(), ref, filepath.Join(t.TempDir(), "layout"))
	require.ErrorIs(t, err, scan.ErrFetch)
	require.Empty(t, registry.Requests(), "a registry that is not named is not asked in the clear")
}

func TestFileByURL(t *testing.T) {
	content := bytes.Repeat([]byte("content of a release archive\n"), 1000)
	sum := sha256.Sum256(content)
	digest := "sha256:" + hex.EncodeToString(sum[:])
	var authorizations []string
	server := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		authorizations = append(authorizations, r.Header.Get("Authorization"))
		if r.URL.Path != "/release.tar" {
			http.NotFound(w, r)
			return
		}
		_, _ = w.Write(content)
	}))
	t.Cleanup(server.Close)
	fetcher := New(WithHTTPClient(server.Client()))
	ref := scan.Reference{URL: server.URL + "/release.tar", Digest: digest}

	t.Run("fetched and checked", func(t *testing.T) {
		path := filepath.Join(t.TempDir(), "download")
		require.NoError(t, fetcher.File(t.Context(), ref, path))
		data, err := os.ReadFile(path)
		require.NoError(t, err)
		require.Equal(t, content, data)
		require.Equal(t, []string{""}, authorizations)
	})
	t.Run("another digest", func(t *testing.T) {
		wrong := ref
		wrong.Digest = "sha256:" + strings.Repeat("b", 64)
		path := filepath.Join(t.TempDir(), "download")
		err := fetcher.File(t.Context(), wrong, path)
		require.ErrorIs(t, err, ErrDigestMismatch)
		require.ErrorIs(t, err, scan.ErrFetch)
		require.NoFileExists(t, path)
	})
	t.Run("too large", func(t *testing.T) {
		var tooLarge *TooLargeError
		path := filepath.Join(t.TempDir(), "download")
		err := New(WithHTTPClient(server.Client()), WithMaxBytes(100)).File(t.Context(), ref, path)
		require.ErrorAs(t, err, &tooLarge)
		require.NoFileExists(t, path)
	})
	t.Run("not there", func(t *testing.T) {
		missing := ref
		missing.URL = server.URL + "/missing"
		require.ErrorIs(t, fetcher.File(t.Context(), missing, filepath.Join(t.TempDir(), "download")), scan.ErrFetch)
	})
	t.Run("units: an archive by its media type, else a file", func(t *testing.T) {
		target := scan.Target{Kind: scan.TargetKindReference, Parts: []scan.Part{{Reference: &ref}}}
		units, cleanup, err := fetcher.Units(t.Context(), target, t.TempDir())
		defer cleanup()
		require.NoError(t, err)
		require.Len(t, units, 1)
		require.Equal(t, scan.TargetKindFile, units[0].Kind)
		data, err := os.ReadFile(units[0].Path)
		require.NoError(t, err)
		require.Equal(t, content, data)
	})
	t.Run("the credential does not follow a redirect to another host", func(t *testing.T) {
		authorizations = nil
		elsewhere := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			http.Redirect(w, r, server.URL+"/release.tar", http.StatusFound)
		}))
		t.Cleanup(elsewhere.Close)
		// One client that trusts both servers. The two differ in their port only,
		// which the standard client counts as the same host: the first is asked by
		// the name the certificate of a test server carries, which makes them two.
		client := elsewhere.Client()
		transport := client.Transport.(*http.Transport)
		transport.TLSClientConfig.RootCAs.AddCert(server.Certificate())
		transport.DialContext = func(ctx context.Context, network, address string) (net.Conn, error) {
			return (&net.Dialer{}).DialContext(ctx, network, strings.Replace(address, "example.com", "127.0.0.1", 1))
		}
		redirected := scan.Reference{
			URL:        strings.Replace(elsewhere.URL, "127.0.0.1", "example.com", 1) + "/start",
			Digest:     digest,
			Credential: &scan.Credential{BearerToken: "token-for-the-first-host"},
		}
		require.NoError(t, New(WithHTTPClient(client)).File(t.Context(), redirected, filepath.Join(t.TempDir(), "download")))
		require.Equal(t, []string{""}, authorizations, "the second host was asked without the credential")
	})
}

func TestUnitsRefusesWhatIsNoReference(t *testing.T) {
	fetcher := New()
	_, cleanup, err := fetcher.Units(t.Context(), scan.Target{Kind: scan.TargetKindReference, Parts: []scan.Part{{}}}, t.TempDir())
	cleanup()
	require.ErrorContains(t, err, "names no reference")

	withTag := scan.Reference{OCI: "registry.example/team/app:1.0"}
	_, cleanup, err = fetcher.Units(t.Context(), scan.Target{Kind: scan.TargetKindReference, Parts: []scan.Part{{Reference: &withTag}}}, t.TempDir())
	cleanup()
	require.ErrorContains(t, err, "names no digest")
}
