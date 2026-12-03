package ocmaccess_test

import (
	"context"
	"encoding/base64"
	"fmt"
	"io"
	"net/http"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/opencontainers/go-digest"
	ociImageSpecV1 "github.com/opencontainers/image-spec/specs-go/v1"
	"github.com/stretchr/testify/require"

	genericv1 "ocm.software/open-component-model/bindings/go/configuration/generic/v1/spec"
	descriptor "ocm.software/open-component-model/bindings/go/descriptor/runtime"
	"ocm.software/open-component-model/bindings/go/kubernetes/controller/internal/odg/ocmaccess"
	odgv1alpha1 "ocm.software/open-component-model/bindings/go/kubernetes/controller/internal/odg/spec/config/v1alpha1"
	ociaccessv1 "ocm.software/open-component-model/bindings/go/oci/spec/access/v1"
	ocmruntime "ocm.software/open-component-model/bindings/go/runtime"
	"ocm.software/open-component-model/bindings/go/scan"
	"ocm.software/open-component-model/bindings/go/scan/fetch"
	"ocm.software/open-component-model/bindings/go/scan/fetch/fetchtest"
	"ocm.software/open-component-model/bindings/go/scan/ocilayout"
	wgetv1 "ocm.software/open-component-model/bindings/go/wget/spec/access/v1"
)

// The login of the service at the registries of these tests. It must never be part of
// anything a scanner is given.
const (
	registryUser   = "odg-service"
	registrySecret = "long-lived-login-of-the-service"
)

// imageRegistry is a registry of the test process that serves one image as team/app.
type imageRegistry struct {
	*fetchtest.Registry
	// digest is the digest of the image index.
	digest string
}

// layoutPusher stores the blobs of an image in a layout on disk.
type layoutPusher struct{ writer *ocilayout.Writer }

func (p layoutPusher) Push(_ context.Context, expected ociImageSpecV1.Descriptor, content io.Reader) error {
	return p.writer.WriteBlob(expected, content)
}

func newImageRegistry(t *testing.T, opts ...fetchtest.Option) *imageRegistry {
	t.Helper()
	registry := fetchtest.NewRegistry(t, opts...)
	// The image of the fixtures of this package, as a layout the registry serves.
	dir := filepath.Join(t.TempDir(), "layout")
	writer, err := ocilayout.Create(dir)
	require.NoError(t, err)
	index := pushImage(t, layoutPusher{writer}, platformImage{os: "linux", architecture: "amd64"}, platformImage{os: "linux", architecture: "arm64"})
	require.NoError(t, writer.SetRoot(index))
	require.NoError(t, writer.Close())
	root := registry.AddLayout("team/app", dir)
	require.Equal(t, index.Digest.String(), root)
	return &imageRegistry{Registry: registry, digest: root}
}

// config is the configuration of a service that reads the registry in the clear, with
// a login for it when login is set.
func (r *imageRegistry) config(t *testing.T, login bool) *genericv1.Config {
	t.Helper()
	host, port, _ := strings.Cut(r.Host(), ":")
	entries := []string{fmt.Sprintf("  - type: http.config.ocm.software/v1alpha1\n    hosts:\n      %q:\n        plainHTTP: true\n", r.Host())}
	if login {
		entries = append(entries, fmt.Sprintf(`  - type: credentials.config.ocm.software/v1
    consumers:
      - identity:
          type: OCIRegistry
          hostname: %q
          port: %q
        credentials:
          - type: Credentials/v1
            properties:
              username: %q
              password: %q
`, host, port, registryUser, registrySecret))
	}
	return configuration(t, entries...)
}

// imageResource is an image in a registry as a resource of a component version. digest
// is what the component version records as the digest of its manifest, when set.
func imageResource(reference, digest string) *descriptor.Resource {
	res := &descriptor.Resource{
		ElementMeta: descriptor.ElementMeta{ObjectMeta: descriptor.ObjectMeta{Name: "image", Version: "1.0.0"}},
		Type:        "ociImage",
		Relation:    descriptor.ExternalRelation,
		Access:      &ociaccessv1.OCIImage{Type: ocmruntime.NewVersionedType("OCIImage", "v1"), ImageReference: reference},
	}
	if digest != "" {
		res.Digest = &descriptor.Digest{
			HashAlgorithm: "SHA-256", NormalisationAlgorithm: descriptor.OCIArtifactDigestV1, Value: strings.TrimPrefix(digest, "sha256:"),
		}
	}
	return res
}

// published publishes a component version with the resource in an archive and returns
// what Reference is asked with.
func published(t *testing.T, res *descriptor.Resource) (specification []byte, desc *descriptor.Descriptor) {
	t.Helper()
	repo := newArchive(t)
	version := component("example.org/app", "1.0.0")
	version.resources = append(version.resources, *res)
	version.publish(t, repo.repo)
	return repo.specification(), version.descriptor()
}

// requireNoReference checks that the content is handed over, for the given reason, and
// that the error names no login.
func requireNoReference(t *testing.T, err error, reason string) *ocmaccess.NoReferenceError {
	t.Helper()
	require.ErrorIs(t, err, ocmaccess.ErrNoReference)
	var refused *ocmaccess.NoReferenceError
	require.ErrorAs(t, err, &refused)
	require.Equal(t, reason, refused.Reason, refused.Error())
	require.NotContains(t, err.Error(), registrySecret)
	require.NotContains(t, err.Error(), base64.StdEncoding.EncodeToString([]byte(registryUser+":"+registrySecret)))
	return refused
}

// requireNoLogin checks that what a scanner is given holds nothing of the login of the
// service: not the secret, not its basic form, and no token but one of the registry.
func requireNoLogin(t *testing.T, registry *fetchtest.Registry, part scan.Part) {
	t.Helper()
	require.NotNil(t, part.Reference)
	given := fmt.Sprintf("%s %s %s %s", part.Reference.OCI, part.Reference.URL, part.Reference.Digest, part.MediaType)
	if credential := part.Reference.Credential; credential != nil {
		given += " " + credential.BearerToken
		require.Contains(t, registry.Tokens(), credential.BearerToken, "the only credential a scanner gets is a token of the registry")
	}
	require.NotContains(t, given, registrySecret)
	require.NotContains(t, given, registryUser)
	require.NotContains(t, given, base64.StdEncoding.EncodeToString([]byte(registryUser+":"+registrySecret)))
}

func TestReferenceToAnImage(t *testing.T) {
	tests := []struct {
		name string
		// auth and tokens say how the registry authenticates.
		auth     fetchtest.Auth
		tokens   fetchtest.TokenShape
		lifetime time.Duration
		// login says that the service has a login for the registry.
		login bool
		// byTag names the image by a tag, with the digest recorded by the component
		// version when recorded is set.
		byTag, recorded bool
		// wantReason is why the content is handed over; empty when a reference is given.
		wantReason string
		// wantToken says that the reference carries a token.
		wantToken bool
		// unrecorded says that the artifact of the scan is identified by the hash of
		// its downloaded content, as it is when the component version records no
		// digest for the resource: not by the digest of the manifest.
		unrecorded bool
	}{
		{name: "public registry, no login: a reference without credential", auth: fetchtest.AuthNone},
		{name: "token registry, no login: a reference without credential, the scanner asks as anybody", auth: fetchtest.AuthAnonymousToken},
		{name: "public repository although the service has a login: no credential is handed out", auth: fetchtest.AuthNone, login: true},
		{name: "token service: a token for pulling this repository", auth: fetchtest.AuthToken, login: true, wantToken: true},
		{name: "image named by a tag, digest recorded by the component version", auth: fetchtest.AuthToken, login: true, byTag: true, recorded: true, wantToken: true},
		{name: "image named by a tag, no digest known", auth: fetchtest.AuthNone, byTag: true, wantReason: ocmaccess.ReasonDigest},
		{name: "image named by its digest, artifact identified by the hash of its downloaded content", auth: fetchtest.AuthToken, login: true, unrecorded: true, wantReason: ocmaccess.ReasonDigest},
		{name: "registry with static credentials only", auth: fetchtest.AuthBasic, login: true, wantReason: ocmaccess.ReasonStaticLogin},
		{name: "token that says nothing about itself", auth: fetchtest.AuthToken, tokens: fetchtest.TokenOpaque, login: true, wantReason: ocmaccess.ReasonToken},
		{name: "token for more than pulling", auth: fetchtest.AuthToken, tokens: fetchtest.TokenWide, login: true, wantReason: ocmaccess.ReasonToken},
		{name: "token that lives for a day", auth: fetchtest.AuthToken, lifetime: 24 * time.Hour, login: true, wantReason: ocmaccess.ReasonToken},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			lifetime := tt.lifetime
			if lifetime == 0 {
				lifetime = 5 * time.Minute
			}
			registry := newImageRegistry(t, fetchtest.WithAuth(tt.auth, registryUser, registrySecret), fetchtest.WithTokens(tt.tokens, lifetime))
			client := newClient(t, registry.config(t, tt.login))

			reference, recorded := registry.Host()+"/team/app@"+registry.digest, ""
			if tt.byTag {
				reference = registry.Host() + "/team/app:1.0.0"
			}
			if tt.recorded {
				recorded = registry.digest
			}
			res := imageResource(reference, recorded)
			specification, desc := published(t, res)

			artifact := registry.digest
			if tt.unrecorded {
				artifact = digest.FromString("the image as the tar archive it was downloaded as").String()
			}
			part, err := client.Reference(t.Context(), specification, desc, res, artifact)
			if tt.unrecorded {
				require.Empty(t, registry.Requests(), "no registry is asked for a token for content that is handed over")
			}
			if tt.wantReason != "" {
				requireNoReference(t, err, tt.wantReason)
				require.Nil(t, part.Reference)
				return
			}
			require.NoError(t, err)
			requireNoLogin(t, registry.Registry, part)
			require.Equal(t, registry.Host()+"/team/app@"+registry.digest, part.Reference.OCI)
			require.NoError(t, part.Reference.Validate())
			if !tt.wantToken {
				require.Nil(t, part.Reference.Credential)
				return
			}
			credential := part.Reference.Credential
			require.NotNil(t, credential)
			require.WithinDuration(t, time.Now().Add(lifetime), credential.ExpiresAt, time.Minute)

			// The token is for this repository only, and for pulling only: a scanner
			// fetches the image with it, and nothing else.
			fetcher := fetch.New(fetch.WithHTTPClient(registry.Client()), fetch.WithPlainHTTP(func(string) bool { return true }))
			dir := t.TempDir()
			_, err = fetcher.Layout(t.Context(), *part.Reference, dir+"/layout")
			require.NoError(t, err)
			images, err := ocilayout.Images(dir + "/layout")
			require.NoError(t, err)
			require.NotEmpty(t, images)

			other := *part.Reference
			other.OCI = registry.Host() + "/team/other@" + registry.digest
			registry.AddLayout("team/other", dir+"/layout")
			_, err = fetcher.Layout(t.Context(), other, dir+"/other")
			require.ErrorIs(t, err, fetch.ErrCredentialRefused)
		})
	}
}

func TestReferenceIsNotGivenForWhatAScannerCannotFetch(t *testing.T) {
	registry := newImageRegistry(t)
	client := newClient(t, registry.config(t, false))

	t.Run("content stored with its component version", func(t *testing.T) {
		repo := newArchive(t)
		version := component("example.org/app", "1.0.0").withLocalBlob(t, repo.repo, "data", "application/octet-stream", "content")
		version.publish(t, repo.repo)
		desc := version.descriptor()
		_, err := client.Reference(t.Context(), repo.specification(), desc, resource(t, desc, "data"), digest.FromString("content").String())
		requireNoReference(t, err, ocmaccess.ReasonAccess)
	})
	t.Run("a configured token is a static credential", func(t *testing.T) {
		host, port, _ := strings.Cut(registry.Host(), ":")
		const configured = "token-somebody-configured-for-the-service"
		withToken := newClient(t, configuration(t,
			fmt.Sprintf("  - type: http.config.ocm.software/v1alpha1\n    hosts:\n      %q:\n        plainHTTP: true\n", registry.Host()),
			fmt.Sprintf("  - type: credentials.config.ocm.software/v1\n    consumers:\n      - identity:\n          type: OCIRegistry\n          hostname: %q\n          port: %q\n"+
				"        credentials:\n          - type: OCICredentials/v1\n            accessToken: %q\n", host, port, configured)))
		res := imageResource(registry.Host()+"/team/app@"+registry.digest, "")
		specification, desc := published(t, res)
		_, err := withToken.Reference(t.Context(), specification, desc, res, registry.digest)
		refused := requireNoReference(t, err, ocmaccess.ReasonStaticLogin)
		require.NotContains(t, refused.Error(), configured)
		require.Empty(t, registry.Requests(), "the registry is not asked: there is nothing to exchange")
	})
	t.Run("the reference and the component version name different digests", func(t *testing.T) {
		res := imageResource(registry.Host()+"/team/app@"+registry.digest, digest.FromString("another image").String())
		specification, desc := published(t, res)
		_, err := client.Reference(t.Context(), specification, desc, res, registry.digest)
		requireNoReference(t, err, ocmaccess.ReasonDigest)
	})
	t.Run("the component version records the hash of a blob for an image named by its digest", func(t *testing.T) {
		// The artifact is the recorded digest, whatever it is of: a scanner that
		// fetched the manifest would have verified another digest than the one its
		// findings are stored for.
		blobHash := digest.FromString("the image as somebody stored it as a blob").String()
		res := imageResource(registry.Host()+"/team/app@"+registry.digest, "")
		res.Digest = &descriptor.Digest{
			HashAlgorithm: "SHA-256", NormalisationAlgorithm: descriptor.GenericBlobDigestV1, Value: strings.TrimPrefix(blobHash, "sha256:"),
		}
		specification, desc := published(t, res)
		_, err := client.Reference(t.Context(), specification, desc, res, blobHash)
		refused := requireNoReference(t, err, ocmaccess.ReasonDigest)
		require.Contains(t, refused.Detail, blobHash)
		require.Contains(t, refused.Detail, registry.digest)
		require.Empty(t, registry.Requests())
	})
	t.Run("a registry that cannot be asked", func(t *testing.T) {
		down := newImageRegistry(t, fetchtest.WithAuth(fetchtest.AuthToken, registryUser, registrySecret))
		downClient := newClient(t, down.config(t, true))
		res := imageResource(down.Host()+"/team/unknown@"+down.digest, "")
		specification, desc := published(t, res)
		// A repository the registry does not have: its token service hands out a token
		// the registry then has no manifest for.
		_, err := downClient.Reference(t.Context(), specification, desc, res, down.digest)
		requireNoReference(t, err, ocmaccess.ReasonToken)
	})
}

func TestReferenceAsksAsTheTenantMayRead(t *testing.T) {
	registry := newImageRegistry(t)
	client := newClient(t, registry.config(t, false))
	res := imageResource(registry.Host()+"/team/app@"+registry.digest, "")
	specification, desc := published(t, res)

	access, err := odgv1alpha1.CompileAccess([]odgv1alpha1.Tenant{
		{Pattern: "allowed", Repositories: []string{registry.Host() + "/team"}},
		{Pattern: "elsewhere", Repositories: []string{"registry.example.org"}},
	})
	require.NoError(t, err)

	part, err := client.For(access, "allowed").Reference(t.Context(), specification, desc, res, registry.digest)
	require.NoError(t, err)
	require.NotNil(t, part.Reference)

	// The same check as for the download: what the tenant may not read, a scanner is
	// not told the place of either.
	_, err = client.For(access, "elsewhere").Reference(t.Context(), specification, desc, res, registry.digest)
	requireNoReference(t, err, ocmaccess.ReasonNotAllowed)
	require.ErrorIs(t, err, ocmaccess.ErrNotAllowed)
	require.Empty(t, registry.Requests(), "nothing was asked on behalf of that tenant")
}

func TestReferenceToAURL(t *testing.T) {
	client := newClient(t, configuration(t))
	const content = "a release archive"
	recorded := &descriptor.Digest{
		HashAlgorithm: "SHA-256", NormalisationAlgorithm: descriptor.GenericBlobDigestV1,
		Value: strings.TrimPrefix(digest.FromString(content).String(), "sha256:"),
	}
	urlResource := func(access *wgetv1.Wget, digest *descriptor.Digest) *descriptor.Resource {
		access.Type = ocmruntime.NewVersionedType("wget", "v1")
		return &descriptor.Resource{
			ElementMeta: descriptor.ElementMeta{ObjectMeta: descriptor.ObjectMeta{Name: "release", Version: "1.0.0"}},
			Type:        "blob", Relation: descriptor.ExternalRelation, Access: access, Digest: digest,
		}
	}
	tests := []struct {
		name   string
		access *wgetv1.Wget
		digest *descriptor.Digest
		// otherArtifact says that the scan is about an artifact with another digest
		// than the one the component version records for the document.
		otherArtifact bool
		wantReason    string
	}{
		{name: "https URL with the digest of the document", access: &wgetv1.Wget{URL: "https://downloads.example.org/release.tar.gz", MediaType: "application/x-tar+gzip"}, digest: recorded},
		{name: "no digest recorded", access: &wgetv1.Wget{URL: "https://downloads.example.org/release.tar.gz"}, wantReason: ocmaccess.ReasonDigest},
		{name: "the scan is about another artifact", access: &wgetv1.Wget{URL: "https://downloads.example.org/release.tar.gz"}, digest: recorded, otherArtifact: true, wantReason: ocmaccess.ReasonDigest},
		{name: "not https", access: &wgetv1.Wget{URL: "http://downloads.example.org/release.tar.gz"}, digest: recorded, wantReason: ocmaccess.ReasonAccess},
		{name: "more than a plain GET", access: &wgetv1.Wget{URL: "https://downloads.example.org/release", Verb: http.MethodPost}, digest: recorded, wantReason: ocmaccess.ReasonAccess},
		{name: "headers of its own", access: &wgetv1.Wget{URL: "https://downloads.example.org/release", Header: map[string][]string{"X-Key": {"value"}}}, digest: recorded, wantReason: ocmaccess.ReasonAccess},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			res := urlResource(tt.access, tt.digest)
			// The descriptor need not be stored: nothing of the component version is
			// read for a resource that names its place itself.
			version := component("example.org/app", "1.0.0")
			version.resources = append(version.resources, *res)
			artifact := digest.FromString(content).String()
			if tt.otherArtifact {
				artifact = digest.FromString("another document").String()
			}
			part, err := client.Reference(t.Context(), newArchive(t).specification(), version.descriptor(), res, artifact)
			if tt.wantReason != "" {
				requireNoReference(t, err, tt.wantReason)
				return
			}
			require.NoError(t, err)
			require.Equal(t, &scan.Reference{URL: tt.access.URL, Digest: digest.FromString(content).String()}, part.Reference)
			require.Equal(t, tt.access.MediaType, part.MediaType)
		})
	}
}
