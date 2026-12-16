package download

import (
	"context"
	"crypto/fips140"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"net/url"
	"os"
	"path"
	"path/filepath"
	"strings"

	godigest "github.com/opencontainers/go-digest"
	"helm.sh/helm/v4/pkg/provenance"

	"ocm.software/open-component-model/bindings/go/blob/filesystem"
	"ocm.software/open-component-model/bindings/go/helm/internal"
	"ocm.software/open-component-model/bindings/go/helm/internal/chartfile"
	helmcredsv1 "ocm.software/open-component-model/bindings/go/helm/spec/credentials/v1"
	ocmhttp "ocm.software/open-component-model/bindings/go/http"
	httpv1alpha1 "ocm.software/open-component-model/bindings/go/http/spec/config/v1alpha1"
	"ocm.software/open-component-model/bindings/go/oci/looseref"
	ocicredsv1 "ocm.software/open-component-model/bindings/go/oci/spec/credentials/v1"
)

// ErrProvenanceVerificationInFIPSMode is returned with GODEBUG=fips140=only when the credentials carry a keyring.
// Helm verifies chart provenance with OpenPGP (github.com/ProtonMail/go-crypto), which hashes key fingerprints with
// SHA-1 and does not run through the Go Cryptographic Module; strict mode would panic in it.
var ErrProvenanceVerificationInFIPSMode = errors.New("with GODEBUG=fips140=only, Helm chart provenance verification " +
	"is not available: Helm verifies provenance with OpenPGP outside the Go Cryptographic Module; " +
	"remove the keyring from the Helm credentials or run OCM without fips140=only")

// unnamedChart is the file a chart pinned to a manifest digest is downloaded to when its
// reference does not tell its version. It is renamed once the chart itself was read.
const unnamedChart = "chart.tgz"

// NewReadOnlyChartFromRemote downloads a Helm chart from a remote repository and returns it as [helm.ChartData].
// The helmRepo parameter accepts both OCI references (e.g. "oci://registry.example.com/charts/mychart:1.0.0")
// and HTTP/S URLs (e.g. "https://example.com/charts/mychart-1.0.0.tgz").
// The targetDir parameter specifies the directory where the chart will be downloaded and processed. The caller is responsible for cleaning up this directory after use.
func NewReadOnlyChartFromRemote(ctx context.Context, helmRepo, targetDir string, opts ...Option) (result *internal.ChartData, err error) {
	if helmRepo == "" {
		return nil, errors.New("helm repository must be specified")
	}
	if targetDir == "" {
		return nil, errors.New("target directory must be specified")
	}

	opt := &option{}
	for _, o := range opts {
		o(opt)
	}

	if opt.Credentials == nil {
		opt.Credentials = &helmcredsv1.HelmHTTPCredentials{}
	}
	if opt.OCICredentials == nil {
		opt.OCICredentials = &ocicredsv1.OCICredentials{}
	}

	keyring := opt.Credentials.Keyring
	if keyring != "" {
		if fips140.Enforced() {
			return nil, ErrProvenanceVerificationInFIPSMode
		}
		if fips140.Enabled() {
			slog.DebugContext(ctx, "Helm chart provenance verification runs OpenPGP outside the Go Cryptographic Module "+
				"(GODEBUG=fips140=only rejects it)")
		}
	}

	chartDir, err := os.MkdirTemp(targetDir, "helmRemoteChart*")
	if err != nil {
		return nil, fmt.Errorf("error creating temporary directory: %w", err)
	}

	caFile, err := constructTLSOptions(targetDir,
		withCACertFile(opt.CACertFile),
		withCACert(opt.CACert),
		withCredentials(opt.Credentials),
	)
	if err != nil {
		return nil, fmt.Errorf("error setting up TLS options: %w", err)
	}

	plainHTTP, err := chartPlainHTTP(ctx, helmRepo, opt.HTTPConfig)
	if err != nil {
		return nil, err
	}

	username := opt.Credentials.Username
	if username == "" {
		username = opt.OCICredentials.Username
	}
	password := opt.Credentials.Password
	if password == "" {
		password = opt.OCICredentials.Password
	}
	if password == "" {
		password = opt.OCICredentials.AccessToken
	}

	client, indexClient, err := newClients(opt.HTTPConfig, caFile, opt.Credentials.CertFile, opt.Credentials.KeyFile)
	if err != nil {
		return nil, err
	}

	// Credentials belong to the host of helmRepo. The getters scope them to it, so a chart URL
	// resolved to another host (e.g. the upstream URL in the index.yaml of an Artifactory
	// remote repository) is fetched without them.
	resolvedRepo, err := resolveHTTPChartURL(ctx, helmRepo, opt.Version,
		&httpGetter{client: indexClient, username: username, password: password, baseURL: helmRepo})
	if err != nil {
		return nil, fmt.Errorf("error resolving chart URL %q via index.yaml: %w", ocmhttp.RedactURL(helmRepo), err)
	}

	p := &puller{
		charts:    &httpGetter{client: client, username: username, password: password, baseURL: helmRepo},
		client:    client,
		username:  username,
		password:  password,
		plainHTTP: plainHTTP,
		// The keyring allows to verify the chart, which takes its provenance file. Without the
		// keyring, verification is not possible at all.
		// https://github.com/open-component-model/ocm/blob/be847549af3d2947a2c8bc2b38d51a20c2a8a9ba/api/tech/helm/downloader.go#L128
		withProv: opt.AlwaysDownloadProv || keyring != "",
	}
	savedPath, unnamed, err := p.pull(ctx, helmRepo, resolvedRepo, opt.Version, chartDir, opt.OCIManifestDigest)
	if err != nil {
		return nil, err
	}

	chart, err := chartfile.Load(savedPath)
	if err != nil {
		return nil, fmt.Errorf("error loading downloaded chart from %q: %w", savedPath, err)
	}
	if unnamed {
		// Give the file the name a pull by tag would have; the provenance file lists that name.
		if savedPath, err = renameChart(savedPath, filepath.Join(chartDir, chart.Name()+"-"+chart.Metadata.Version+".tgz")); err != nil {
			return nil, err
		}
	}

	result = &internal.ChartData{
		Name:     chart.Name(),
		Version:  chart.Metadata.Version,
		ChartDir: chartDir,
	}

	if result.ChartBlob, err = filesystem.GetBlobFromOSPath(savedPath); err != nil {
		return nil, fmt.Errorf("error creating blob from downloaded chart %q: %w", savedPath, err)
	}
	provPath := savedPath + provSuffix
	switch _, statErr := os.Stat(provPath); {
	case statErr == nil:
		if keyring != "" {
			if err := verifyProvenance(savedPath, keyring); err != nil {
				return nil, fmt.Errorf("error verifying provenance of chart %q: %w", ocmhttp.RedactURL(helmRepo), err)
			}
		}
		if result.ProvBlob, err = filesystem.GetBlobFromOSPath(provPath); err != nil {
			return nil, fmt.Errorf("error creating blob from provenance file %q: %w", provPath, err)
		}
	case keyring != "":
		// As helm with --verify-if-possible and OCM v1: a chart without provenance is not verified.
		slog.WarnContext(ctx, "helm chart has no provenance file, skipping its verification against the keyring",
			"chart", helmRepo)
	}

	return result, nil
}

// puller downloads a chart and, on request, its provenance file.
type puller struct {
	// charts fetches from HTTP/S repositories.
	charts *httpGetter
	// client, username and password access OCI registries.
	client             *http.Client
	username, password string
	plainHTTP          bool
	withProv           bool
}

// pull downloads the chart resolvedRepo names into chartDir and returns its path. With a
// manifest digest pin, an oci:// chart is pulled by that digest instead of by version, and
// its file is named as a pull by version would name it. The second result reports that the
// chart could not be named that way and was stored as [unnamedChart], so that the caller
// renames it once it has read the chart itself.
func (p *puller) pull(ctx context.Context, helmRepo, resolvedRepo, wantVersion, chartDir string, pin godigest.Digest) (string, bool, error) {
	if !strings.HasPrefix(resolvedRepo, "oci://") {
		if pin != "" {
			return "", false, fmt.Errorf("a manifest digest pins only oci:// chart references, got %q", ocmhttp.RedactURL(resolvedRepo))
		}
		savedPath, err := p.charts.download(ctx, resolvedRepo, chartDir, p.withProv)
		if err != nil {
			return "", false, fmt.Errorf("error downloading chart %q version %q: %w", ocmhttp.RedactURL(helmRepo), wantVersion, err)
		}
		return savedPath, false, nil
	}

	ref, err := parseOCIReference(resolvedRepo)
	if err != nil {
		return "", false, err
	}
	repo, err := newRegistryRepository(ref, p.client, p.username, p.password, p.plainHTTP)
	if err != nil {
		return "", false, err
	}

	var version, reference, name string
	if pin != "" {
		reference = pin.String()
		if name, err = pinnedChartName(ref, wantVersion); err != nil {
			return "", false, err
		}
	} else {
		if version, err = getVersion(wantVersion, resolvedRepo); err != nil {
			return "", false, fmt.Errorf("error determining chart version: %w", err)
		}
		if reference, err = chartManifestReference(ctx, repo, ref, version); err != nil {
			return "", false, fmt.Errorf("error downloading chart %q version %q: %w", ocmhttp.RedactURL(helmRepo), version, err)
		}
		if name, err = chartFileName(ref.Repository, version); err != nil {
			return "", false, err
		}
	}

	savedPath := filepath.Join(chartDir, name)
	if err := pullChartManifest(ctx, repo, reference, savedPath, p.withProv); err != nil {
		return "", false, fmt.Errorf("error downloading chart %q version %q: %w", ocmhttp.RedactURL(helmRepo), version, err)
	}
	return savedPath, name == unnamedChart, nil
}

// pinnedChartName returns the file name a pull of ref by tag produces, so that a pull by
// digest yields the same file name (and thus the same archive). Without a tag it is
// [unnamedChart].
func pinnedChartName(ref looseref.LooseReference, wantVersion string) (string, error) {
	tag := wantVersion
	if tag == "" {
		tag = ref.Tag
	}
	if tag == "" {
		return unnamedChart, nil
	}
	return chartFileName(ref.Repository, tag)
}

// chartFileName is the file a chart of the repository is stored as, named by its tag as
// Helm names it. The name has to stay a single file in the download directory: the tag
// comes from the chart reference of a component version, which nothing else constrains.
func chartFileName(repository, tag string) (string, error) {
	name := fmt.Sprintf("%s-%s.tgz", path.Base(repository), tag)
	if name != filepath.Base(name) || strings.ContainsAny(tag, `/\`) || strings.Contains(name, "..") {
		return "", fmt.Errorf("chart version %q cannot be stored as a file", tag)
	}
	return name, nil
}

func renameChart(savedPath, target string) (string, error) {
	if savedPath == target {
		return savedPath, nil
	}
	if err := os.Rename(savedPath, target); err != nil {
		return "", fmt.Errorf("error renaming downloaded chart %q: %w", savedPath, err)
	}
	if _, err := os.Stat(savedPath + provSuffix); err == nil {
		if err := os.Rename(savedPath+provSuffix, target+provSuffix); err != nil {
			return "", fmt.Errorf("error renaming provenance file of chart %q: %w", savedPath, err)
		}
	}
	return target, nil
}

// verifyProvenance checks the packaged chart at chartPath against the provenance file next
// to it with the public keys in keyring. The provenance file names the chart by its file name.
func verifyProvenance(chartPath, keyring string) error {
	signatory, err := provenance.NewFromKeyring(keyring, "")
	if err != nil {
		return fmt.Errorf("failed to load keyring: %w", err)
	}
	chartData, err := os.ReadFile(chartPath)
	if err != nil {
		return fmt.Errorf("failed to read chart archive: %w", err)
	}
	provData, err := os.ReadFile(chartPath + provSuffix)
	if err != nil {
		return fmt.Errorf("failed to read provenance file: %w", err)
	}
	_, err = signatory.Verify(chartData, provData, filepath.Base(chartPath))
	return err
}

// chartPlainHTTP decides whether the chart at helmRepo is fetched over
// cleartext HTTP, by the shared rule in ocmhttp.PlainHTTPFor: only plainHTTP in
// the HTTP configuration turns cleartext on, and an http:// URL needs it. An
// oci:// chart follows the setting for the host its requests go to, which is
// the reference's Host(): oras sends docker.io requests to registry-1.docker.io,
// and the OCI resolver keys the same setting that way. Unlike an OCI
// reference, a classic repository URL carries its scheme as part of the
// address, so https:// stays HTTPS whatever the configuration says, and no
// prefix is deprecated.
func chartPlainHTTP(ctx context.Context, helmRepo string, cfg *httpv1alpha1.Config) (bool, error) {
	u, err := url.Parse(helmRepo)
	if err != nil {
		return false, fmt.Errorf("invalid helm repository URL: %w", ocmhttp.RedactError(err))
	}
	scheme, host := u.Scheme, u.Host
	switch scheme {
	case "http":
	case "oci":
		ref, err := looseref.ParseReference(strings.TrimPrefix(helmRepo, "oci://"))
		if err != nil {
			return false, fmt.Errorf("invalid helm OCI reference %q: %w", ocmhttp.RedactURL(helmRepo), err)
		}
		scheme, host = "", ref.Host()
	default:
		return false, nil
	}
	plain, err := ocmhttp.PlainHTTPFor(ctx, cfg, host, scheme, false)
	if err != nil {
		return false, fmt.Errorf("helm repository %q: %w", ocmhttp.RedactURL(helmRepo), err)
	}
	return plain, nil
}

// getVersion determines the version of the chart to download based on the provided version override and the helm repository URL.
// The version, either through the reference or through the spec.Version field, always MUST be defined for OCI repositories.
// In the case of HTTP/S repositories, the version is taken from the URL.
func getVersion(versionOverride, helmRepo string) (string, error) {
	if versionOverride == "" && strings.HasPrefix(helmRepo, "oci://") {
		stripped := strings.TrimPrefix(helmRepo, "oci://")
		ref, err := looseref.ParseReference(stripped)
		if err != nil {
			return "", fmt.Errorf("error parsing helm repository reference %q: %w", ocmhttp.RedactURL(helmRepo), err)
		}

		if ref.Tag == "" {
			return "", errors.New("either helm repository tag or spec.Version has to be set")
		}

		return ref.Tag, nil
	}

	return versionOverride, nil
}

// resolveHTTPChartURL resolves the real download URL for an HTTP/S Helm repo reference
// of the form <scheme>://<host>/<repoPath>/<chartName>:<version> — the output of
// (*v1.Helm).ChartReference() — from the index.yaml of the repository, which index fetches:
// it looks up the chart entry and returns the absolute URL from urls[0].
//
// Returns helmRepo unchanged when no resolution was possible.
func resolveHTTPChartURL(ctx context.Context, helmRepo, requestedVersion string, index *httpGetter) (string, error) {
	// resolveHTTPChartURL is called speculatively: helmRepo may be a direct .tgz URL,
	// an OCI reference, or any form not produced by ChartReference(). All of those are
	// passed through unchanged and downloaded as they are.
	if !strings.HasPrefix(helmRepo, "http://") && !strings.HasPrefix(helmRepo, "https://") {
		return helmRepo, nil
	}

	// Split the reference as a URL, not with the OCI reference grammar: a chart version is
	// SemVer and may carry build metadata ("1.0.0+abc"), which is not a valid OCI tag.
	u, err := url.Parse(helmRepo)
	if err != nil {
		return helmRepo, nil
	}

	// The last path segment is "<chartName>:<version>"; neither part can contain a colon.
	// Without both parts this isn't a ChartReference()-style URL.
	repoPath, lastSegment := path.Split(u.Path)
	chartName, chartVersion, found := strings.Cut(lastSegment, ":")
	if !found || chartName == "" || chartVersion == "" {
		return helmRepo, nil
	}
	base := &url.URL{
		Scheme: u.Scheme,
		Host:   u.Host,
		Path:   strings.TrimSuffix(repoPath, "/"),
	}
	repoBase := base.String()

	if requestedVersion != "" {
		chartVersion = requestedVersion
	}

	idx, err := fetchIndex(ctx, index, repoBase)
	if err != nil {
		return "", err
	}

	cv, err := ChartVersionFromIndex(idx, chartName, chartVersion)
	if err != nil {
		return "", fmt.Errorf("error resolving chart in index at %q: %w", ocmhttp.RedactURL(repoBase), err)
	}

	if len(cv.URLs) == 0 {
		return "", fmt.Errorf("chart %q version %q has no download URLs in index at %q", chartName, chartVersion, ocmhttp.RedactURL(repoBase))
	}

	absURL, err := resolveReferenceURL(repoBase, cv.URLs[0])
	if err != nil {
		return "", fmt.Errorf("error resolving chart URL %q against base %q: %w", ocmhttp.RedactURL(cv.URLs[0]), ocmhttp.RedactURL(repoBase), err)
	}

	return absURL, nil
}
