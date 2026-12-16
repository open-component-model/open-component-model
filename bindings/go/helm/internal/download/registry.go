package download

import (
	"context"
	"encoding/json/v2"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"

	godigest "github.com/opencontainers/go-digest"
	ociImageSpecV1 "github.com/opencontainers/image-spec/specs-go/v1"
	"github.com/oras-project/oras-go/v3"
	"github.com/oras-project/oras-go/v3/content"
	"github.com/oras-project/oras-go/v3/registry/remote"
	"github.com/oras-project/oras-go/v3/registry/remote/auth"
	"github.com/oras-project/oras-go/v3/registry/remote/credentials"
	"github.com/oras-project/oras-go/v3/registry/remote/errcode"

	"ocm.software/open-component-model/bindings/go/helm/internal"
	ocmhttp "ocm.software/open-component-model/bindings/go/http"
	httpv1alpha1 "ocm.software/open-component-model/bindings/go/http/spec/config/v1alpha1"
	"ocm.software/open-component-model/bindings/go/oci/looseref"
	ocicredsv1 "ocm.software/open-component-model/bindings/go/oci/spec/credentials/v1"
)

// newRegistryRepository returns the OCI repository ref names. With a username and password,
// requests to its registry are authenticated with them.
func newRegistryRepository(ref looseref.LooseReference, client *http.Client, username, password string, plainHTTP bool) (*remote.Repository, error) {
	repo, err := remote.NewRepository(ref.Registry + "/" + ref.Repository)
	if err != nil {
		return nil, fmt.Errorf("error creating OCI repository for %q: %w", ref, err)
	}
	repo.Registry.PlainHTTP = plainHTTP

	authClient := &auth.Client{
		Client: client,
		Cache:  auth.NewCache(),
		// Keep the distribution spec token flow for basic credentials instead of
		// attempting OAuth2 first, which not all registries implement.
		TokenFetcher: auth.NewCompositeTokenFetcher(client, nil, "", true),
	}
	if username != "" && password != "" {
		authClient.CredentialFunc = credentials.StaticCredentialFunc(ref.Registry, credentials.Credential{
			Username: username,
			Password: password,
		})
	}
	repo.Registry.Client = authClient
	return repo, nil
}

// parseOCIReference parses an oci:// chart reference.
func parseOCIReference(chartRef string) (looseref.LooseReference, error) {
	if !strings.HasPrefix(chartRef, "oci://") {
		return looseref.LooseReference{}, fmt.Errorf("%q is not an oci:// chart reference", ocmhttp.RedactURL(chartRef))
	}
	ref, err := looseref.ParseReference(strings.TrimPrefix(chartRef, "oci://"))
	if err != nil {
		return looseref.LooseReference{}, fmt.Errorf("error parsing OCI chart reference %q: %w", chartRef, err)
	}
	return ref, nil
}

// versionTag returns the tag a chart version is stored under. A tag cannot carry the "+"
// of SemVer build metadata, so Helm stores such a version with "_" in its place.
func versionTag(version string) string {
	return strings.ReplaceAll(version, "+", "_")
}

// chartManifestReference returns what to pull for the chart ref names in version: the
// digest of ref if it has one, else the tag of version. The tag of ref, if any, must be
// that of version. A tag and digest that both resolve must name the same manifest.
func chartManifestReference(ctx context.Context, repo *remote.Repository, ref looseref.LooseReference, version string) (string, error) {
	tag := versionTag(version)
	if ref.Tag != "" && ref.Tag != tag {
		return "", fmt.Errorf("chart reference and version mismatch: %s is not %s", version, ref.Tag)
	}
	if ref.Digest == "" {
		return tag, nil
	}
	// The chart does not have to be tagged when its digest is given.
	if desc, err := repo.Resolve(ctx, tag); err == nil && desc.Digest.String() != ref.Digest {
		return "", fmt.Errorf("chart reference digest mismatch: %s is not %s", desc.Digest, ref.Digest)
	}
	return ref.Digest, nil
}

// pullChartManifest downloads the chart of the Helm chart manifest reference names in repo
// to target. With withProv, the provenance file is stored next to it if the manifest has
// one. Both are verified against the digests the manifest lists for them.
func pullChartManifest(ctx context.Context, repo *remote.Repository, reference, target string, withProv bool) error {
	desc, raw, err := oras.FetchBytes(ctx, repo, reference, oras.DefaultFetchBytesOptions)
	if err != nil {
		return err
	}
	if desc.MediaType != ociImageSpecV1.MediaTypeImageManifest {
		return fmt.Errorf("OCI artifact %s is not a helm chart: media type %q", desc.Digest, desc.MediaType)
	}
	var manifest ociImageSpecV1.Manifest
	if err := json.Unmarshal(raw, &manifest); err != nil {
		return fmt.Errorf("error parsing OCI manifest %s: %w", desc.Digest, err)
	}
	if manifest.Config.MediaType != internal.ConfigMediaType {
		return fmt.Errorf("OCI artifact %s is not a helm chart: config media type %q", desc.Digest, manifest.Config.MediaType)
	}

	var chartLayer, provLayer *ociImageSpecV1.Descriptor
	for i := range manifest.Layers {
		switch manifest.Layers[i].MediaType {
		case internal.ChartLayerMediaType, internal.LegacyChartLayerMediaType:
			chartLayer = &manifest.Layers[i]
		case internal.ProvLayerMediaType:
			provLayer = &manifest.Layers[i]
		}
	}
	if chartLayer == nil {
		return fmt.Errorf("manifest %s does not contain a layer with mediatype %s", desc.Digest, internal.ChartLayerMediaType)
	}

	if err := fetchLayer(ctx, repo, *chartLayer, target); err != nil {
		return fmt.Errorf("error fetching helm chart layer %s: %w", chartLayer.Digest, err)
	}
	if withProv && provLayer != nil {
		if err := fetchLayer(ctx, repo, *provLayer, target+provSuffix); err != nil {
			return fmt.Errorf("error fetching helm chart provenance layer %s: %w", provLayer.Digest, err)
		}
	}
	return nil
}

// fetchLayer stores the blob desc of repo at target and verifies it against desc.
func fetchLayer(ctx context.Context, repo *remote.Repository, desc ociImageSpecV1.Descriptor, target string) error {
	return writeFile(target, func(w io.Writer) (err error) {
		rc, err := repo.Blobs().Fetch(ctx, desc)
		if err != nil {
			// A registry may redirect the layer to a presigned URL.
			return redactError(err)
		}
		defer func() {
			err = errors.Join(err, rc.Close())
		}()
		verified := content.NewVerifyReader(rc, desc)
		if _, err := io.Copy(w, verified); err != nil {
			return err
		}
		return verified.Verify()
	})
}

// ResolveOCIManifestDigest resolves the manifest digest an oci:// chart reference points to.
func ResolveOCIManifestDigest(ctx context.Context, chartReference string, creds *ocicredsv1.OCICredentials, httpConfig *httpv1alpha1.Config) (godigest.Digest, error) {
	ref, err := parseOCIReference(chartReference)
	if err != nil {
		return "", err
	}
	reference := ref.Digest
	if reference == "" {
		reference = ref.Tag
	}
	if reference == "" {
		return "", fmt.Errorf("OCI chart reference %q has neither a tag nor a digest", ocmhttp.RedactURL(chartReference))
	}

	var username, password string
	if creds != nil {
		username = creds.Username
		password = creds.Password
		if password == "" {
			password = creds.AccessToken
		}
	}
	plainHTTP, err := chartPlainHTTP(ctx, chartReference, httpConfig)
	if err != nil {
		return "", err
	}
	repo, err := newRegistryRepository(ref, newClient(httpConfig), username, password, plainHTTP)
	if err != nil {
		return "", err
	}

	desc, err := repo.Resolve(ctx, reference)
	if err != nil {
		return "", fmt.Errorf("error resolving OCI chart reference %q: %w", ref, err)
	}
	return desc.Digest, nil
}

// redactError redacts the request URL of a failed registry request in place
// and returns err: the *url.Error of a transport failure (see
// [ocmhttp.RedactError]) and the URL of an oras *errcode.ErrorResponse. A
// registry may redirect a blob to a presigned URL, and both carry the redirect
// target. Call it on the error oras returns, before wrapping it.
//
// go-containerregistry covers the same two cases: redact.Error on the
// *url.Error right after client.Do, and its own transport.Error, which redacts
// the URL when it renders the message. oras redacts URLs only in its
// LoggingTransport; ErrorResponse.Error() prints the URL as is. We can't change
// that type, so the URL field is rewritten after the fact. If oras redacts
// ErrorResponse itself, this reduces to ocmhttp.RedactError.
// Kept in sync with the copy in oci/internal/remotestore (remote_store.go).
func redactError(err error) error {
	err = ocmhttp.RedactError(err)
	var resp *errcode.ErrorResponse
	if errors.As(err, &resp) && resp.URL != nil {
		if u, perr := url.Parse(ocmhttp.RedactURL(resp.URL.String())); perr == nil {
			resp.URL = u
		}
	}
	return err
}
