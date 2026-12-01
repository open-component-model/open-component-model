package download

import (
	"context"
	"encoding/json/v2"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"

	godigest "github.com/opencontainers/go-digest"
	ociImageSpecV1 "github.com/opencontainers/image-spec/specs-go/v1"
	"github.com/oras-project/oras-go/v3"
	"github.com/oras-project/oras-go/v3/content"
	"github.com/oras-project/oras-go/v3/registry/remote"
	"github.com/oras-project/oras-go/v3/registry/remote/auth"
	remotecredentials "github.com/oras-project/oras-go/v3/registry/remote/credentials"
	"helm.sh/helm/v4/pkg/helmpath"
	"helm.sh/helm/v4/pkg/registry"

	"ocm.software/open-component-model/bindings/go/blob/compression/gzippool"
	ocmhttp "ocm.software/open-component-model/bindings/go/http"
	httpv1alpha1 "ocm.software/open-component-model/bindings/go/http/spec/config/v1alpha1"
	"ocm.software/open-component-model/bindings/go/oci/looseref"
	ocicredsv1 "ocm.software/open-component-model/bindings/go/oci/spec/credentials/v1"
	"ocm.software/open-component-model/bindings/go/oci/tar"
)

// OCIChart describes a chart CopyOCIChart copied: its manifest and the name and version
// of its Helm config.
type OCIChart struct {
	Manifest ociImageSpecV1.Descriptor
	Name     string
	Version  string
}

// CopyOCIChart copies the manifest of the oci:// chart reference, with the config and all
// layers it lists, byte for byte into a gzipped OCI layout written to the file at path,
// tagged with the chart version. Nothing is repacked, so the layout root keeps the manifest
// digest of the registry, and a .prov layer or any other layer comes along.
//
// With a pin the manifest is fetched by that digest, and the copy fails when the registry
// serves other content for it. Without a pin the tag of the reference is resolved.
//
// The registry client authenticates as the helm chart download does: basic auth with the
// username and the password, or the access token in place of the password. Without them it
// falls back to the helm registry login and then the docker login. The caller owns
// the file at path and removes it when this call fails.
func CopyOCIChart(ctx context.Context, chartReference string, pin godigest.Digest, credentials *ocicredsv1.OCICredentials, httpConfig *httpv1alpha1.Config, path string) (*OCIChart, error) {
	repo, reference, err := newChartRepository(ctx, chartReference, credentials, httpConfig)
	if err != nil {
		return nil, err
	}
	if pin != "" {
		reference = pin.String()
	}
	if reference == "" {
		return nil, fmt.Errorf("OCI chart reference %q has neither a tag nor a digest", chartReference)
	}

	manifestDesc, err := repo.Resolve(ctx, reference)
	if err != nil {
		return nil, fmt.Errorf("error resolving OCI chart reference %q: %w", chartReference, err)
	}
	if pin != "" && manifestDesc.Digest != pin {
		return nil, fmt.Errorf("OCI chart %q resolves to manifest %s, not to the recorded %s", chartReference, manifestDesc.Digest, pin)
	}

	name, version, err := chartConfig(ctx, repo, manifestDesc)
	if err != nil {
		return nil, fmt.Errorf("OCI chart %q: %w", chartReference, err)
	}

	file, err := os.Create(path)
	if err != nil {
		return nil, fmt.Errorf("failed to open file for OCI layout: %w", err)
	}
	err = writeChartLayout(ctx, repo, manifestDesc, version, file, filepath.Dir(path))
	// Closed before it is handed out: an open file can be neither removed nor have its
	// directory removed on windows.
	if err = errors.Join(err, file.Close()); err != nil {
		return nil, fmt.Errorf("error copying OCI chart %q: %w", chartReference, err)
	}
	return &OCIChart{Manifest: manifestDesc, Name: name, Version: version}, nil
}

// newChartRepository returns a registry client for the repository of the oci:// chart
// reference, and the tag of the reference.
func newChartRepository(ctx context.Context, chartReference string, credentials *ocicredsv1.OCICredentials, httpConfig *httpv1alpha1.Config) (*remote.Repository, string, error) {
	if !strings.HasPrefix(chartReference, "oci://") {
		return nil, "", fmt.Errorf("an OCI chart copy needs an oci:// chart reference, got %q", chartReference)
	}
	ref, err := looseref.ParseReference(strings.TrimPrefix(chartReference, "oci://"))
	if err != nil {
		return nil, "", fmt.Errorf("error parsing OCI chart reference %q: %w", chartReference, err)
	}
	plainHTTP, err := chartPlainHTTP(ctx, chartReference, httpConfig)
	if err != nil {
		return nil, "", err
	}
	repo, err := remote.NewRepository(ref.Registry + "/" + ref.Repository)
	if err != nil {
		return nil, "", fmt.Errorf("error creating registry client for %q: %w", chartReference, err)
	}
	repo.Registry.PlainHTTP = plainHTTP

	client := ocmhttp.New(ocmhttp.WithConfig(httpConfig))
	authClient := &auth.Client{
		Client: client,
		// Keep the distribution spec token flow for basic credentials instead of
		// attempting OAuth2 first, which not all registries implement.
		TokenFetcher: auth.NewCompositeTokenFetcher(client, nil, "", true),
	}
	if username, password := basicAuth(credentials); username != "" && password != "" {
		authClient.CredentialFunc = remotecredentials.StaticCredentialFunc(strings.ToLower(ref.Host()),
			remotecredentials.Credential{Username: username, Password: password})
	} else if authClient.CredentialFunc, err = helmLoginCredentialFunc(); err != nil {
		return nil, "", fmt.Errorf("error reading helm registry credentials for %q: %w", chartReference, err)
	}
	repo.Registry.Client = authClient
	return repo, ref.Tag, nil
}

// helmLoginCredentialFunc resolves credentials from the store Helm's registry.NewClient reads
// when it has no basic auth: the helm registry login, then the docker login. Without it an
// OCI chart copy fails for a user whose registry login only Helm or Docker knows, while
// the helm chart download of the same chart works.
func helmLoginCredentialFunc() (remotecredentials.CredentialFunc, error) {
	opts := remotecredentials.StoreOptions{AllowPlaintextPut: true}
	helmStore, err := remotecredentials.NewStore(helmpath.ConfigPath(registry.CredentialsFileBasename), opts)
	if err != nil {
		return nil, err
	}
	var store remotecredentials.Store = helmStore
	// As in Helm, the docker store fails only when the home directory is unknown; then the
	// helm registry login is the only source.
	if dockerStore, err := remotecredentials.NewStoreFromDocker(opts); err == nil {
		store = remotecredentials.NewStoreWithFallbacks(store, dockerStore)
	}
	return remote.NewCredentialFunc(store), nil
}

// basicAuth returns the username and password a helm chart download sends for credentials.
func basicAuth(credentials *ocicredsv1.OCICredentials) (username, password string) {
	if credentials == nil {
		return "", ""
	}
	password = credentials.Password
	if password == "" {
		password = credentials.AccessToken
	}
	return credentials.Username, password
}

// chartConfig returns name and version of the Helm config of the chart manifest. They name
// and tag the copy as a converted chart is named and tagged: from Chart.yaml, not the access.
func chartConfig(ctx context.Context, repo *remote.Repository, manifestDesc ociImageSpecV1.Descriptor) (name, version string, err error) {
	if manifestDesc.MediaType != ociImageSpecV1.MediaTypeImageManifest {
		return "", "", fmt.Errorf("manifest %s has media type %q, not a helm chart manifest", manifestDesc.Digest, manifestDesc.MediaType)
	}
	raw, err := content.FetchAll(ctx, repo, manifestDesc)
	if err != nil {
		return "", "", fmt.Errorf("error fetching manifest %s: %w", manifestDesc.Digest, err)
	}
	var manifest ociImageSpecV1.Manifest
	if err := json.Unmarshal(raw, &manifest); err != nil {
		return "", "", fmt.Errorf("error decoding manifest %s: %w", manifestDesc.Digest, err)
	}
	if manifest.Config.MediaType != registry.ConfigMediaType {
		return "", "", fmt.Errorf("manifest %s has config media type %q, not %q", manifestDesc.Digest, manifest.Config.MediaType, registry.ConfigMediaType)
	}
	rawConfig, err := content.FetchAll(ctx, repo, manifest.Config)
	if err != nil {
		return "", "", fmt.Errorf("error fetching helm chart config %s: %w", manifest.Config.Digest, err)
	}
	var config struct {
		Name    string `json:"name"`
		Version string `json:"version"`
	}
	if err := json.Unmarshal(rawConfig, &config); err != nil {
		return "", "", fmt.Errorf("error decoding helm chart config %s: %w", manifest.Config.Digest, err)
	}
	if config.Name == "" || config.Version == "" {
		return "", "", fmt.Errorf("helm chart config %s has no name or no version", manifest.Config.Digest)
	}
	return config.Name, config.Version, nil
}

// writeChartLayout copies the graph of manifestDesc from repo as a gzipped OCI layout
// tagged with version to out, buffering the layout in dir. The layout writer checks every
// blob against its digest, so content that differs from the manifest fails the copy.
func writeChartLayout(ctx context.Context, repo *remote.Repository, manifestDesc ociImageSpecV1.Descriptor, version string, out io.Writer, dir string) (err error) {
	zipped := gzippool.Get(out)
	defer gzippool.Put(zipped)

	target, err := tar.NewOCILayoutWriterWithTempFile(zipped, dir)
	if err != nil {
		return fmt.Errorf("failed to create OCI layout writer: %w", err)
	}
	// Releases the buffer file on failure; after the explicit Close below this is a no-op.
	defer func() {
		err = errors.Join(err, target.Close())
	}()

	if err := oras.CopyGraph(ctx, repo, target, manifestDesc, oras.DefaultCopyGraphOptions); err != nil {
		return fmt.Errorf("failed to copy manifest %s: %w", manifestDesc.Digest, err)
	}
	if err := target.Tag(ctx, manifestDesc, version); err != nil {
		return fmt.Errorf("failed to tag OCI layout: %w", err)
	}
	if err := errors.Join(target.Close(), zipped.Close()); err != nil {
		return fmt.Errorf("failed to finalize OCI layout: %w", err)
	}
	return nil
}
