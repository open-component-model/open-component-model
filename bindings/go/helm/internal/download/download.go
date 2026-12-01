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
	chartv2 "helm.sh/helm/v4/pkg/chart/v2"
	"helm.sh/helm/v4/pkg/chart/v2/loader"
	"helm.sh/helm/v4/pkg/downloader"
	"helm.sh/helm/v4/pkg/getter"
	"helm.sh/helm/v4/pkg/helmpath"
	"helm.sh/helm/v4/pkg/registry"
	helmrepo "helm.sh/helm/v4/pkg/repo/v1"
	"oras.land/oras-go/v2/registry/remote/auth"
	orascredentials "oras.land/oras-go/v2/registry/remote/credentials"

	"ocm.software/open-component-model/bindings/go/blob/filesystem"
	"ocm.software/open-component-model/bindings/go/credentials"
	"ocm.software/open-component-model/bindings/go/helm/internal"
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

	if opt.Credentials.Keyring != "" {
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

	var helmGetterOpts []getter.Option

	tlsOpts := []tlOptionsFn{
		withCACertFile(opt.CACertFile),
		withCACert(opt.CACert),
		withCredentials(opt.Credentials),
	}
	tlsOption, caFile, err := constructTLSOptions(targetDir, tlsOpts...)
	if err != nil {
		return nil, fmt.Errorf("error setting up TLS options: %w", err)
	}
	helmGetterOpts = append(helmGetterOpts, tlsOption)

	var (
		keyring string
		verify  = downloader.VerifyNever
	)

	if opt.AlwaysDownloadProv {
		verify = downloader.VerifyLater
	}

	if opt.Credentials.Keyring != "" {
		keyring = opt.Credentials.Keyring
		// We set verifyIfPossible to allow the download to run verify if keyring is defined. Without the keyring
		// verification would not be possible at all.
		// https://github.com/open-component-model/ocm/blob/be847549af3d2947a2c8bc2b38d51a20c2a8a9ba/api/tech/helm/downloader.go#L128
		verify = downloader.VerifyIfPossible
	}

	// Rejects an http:// repository without plainHTTP before index.yaml is fetched from it.
	if _, err := chartPlainHTTP(ctx, helmRepo, opt.HTTPConfig); err != nil {
		return nil, err
	}

	// Resolve credentials early so they can be passed to GetterProviders.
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

	httpClient, indexClient, err := newHTTPClients(opt, caFile)
	if err != nil {
		return nil, err
	}

	cfgOpts := HTTPConfigGetterOpts{
		username: username,
		password: password,
		baseURL:  helmRepo,
		ctx:      ctx,
	}

	cacheDir, err := os.MkdirTemp(targetDir, "helm-cache*")
	if err != nil {
		return nil, fmt.Errorf("error creating temporary directory for helm operations: %w", err)
	}
	defer func(path string) {
		_ = os.RemoveAll(path)
	}(cacheDir)

	providers := GetterProviders(httpClient, cfgOpts)

	indexProviders := providers
	if indexClient != nil {
		indexProviders = GetterProviders(indexClient, cfgOpts)
	}

	resolvedRepo, err := resolveHTTPChartURL(ctx, helmRepo, opt.Version, targetDir, indexProviders, &helmrepo.Entry{
		Name:     "index",
		Username: username,
		Password: password,
		CertFile: opt.Credentials.CertFile,
		KeyFile:  opt.Credentials.KeyFile,
		CAFile:   caFile,
	})
	if err != nil {
		return nil, fmt.Errorf("error resolving chart URL %q via index.yaml: %w", helmRepo, err)
	}

	regClient, plainHTTP, err := chartRegistryClient(ctx, opt, helmRepo, resolvedRepo, httpClient, caFile, username, password)
	if err != nil {
		return nil, err
	}
	helmGetterOpts = append(helmGetterOpts, getter.WithPlainHTTP(plainHTTP), getter.WithRegistryClient(regClient))

	dl := &downloader.ChartDownloader{
		Out:     os.Stderr,
		Verify:  verify,
		Getters: providers,
		// set by ocm v1 originally.
		RepositoryCache:  filepath.Join(cacheDir, ".helmcache"),
		RepositoryConfig: filepath.Join(cacheDir, ".helmrepo"),
		ContentCache:     filepath.Join(cacheDir, ".helmcontent"),
		RegistryClient:   regClient,
		Options:          helmGetterOpts,
		Keyring:          keyring,
	}

	// Credentials belong to the host of helmRepo. The providers built above scope them to it, and
	// so does the registry client's authorizer, so a chart URL resolved to another host (e.g. the
	// upstream URL in the index.yaml of an Artifactory remote repository, which may name an
	// oci:// registry) is fetched with whatever the configuration holds for that host instead.
	// For the standard getter.HTTPGetter path (no custom client), credentials are forwarded via
	// dl.Options only for the same host.
	if httpClient == nil && username != "" && password != "" && sameHost(helmRepo, resolvedRepo) {
		dl.Options = append(dl.Options, getter.WithBasicAuth(username, password))
	}

	savedPath, chart, err := pullChart(dl, helmRepo, resolvedRepo, opt.Version, chartDir, opt.OCIManifestDigest)
	if err != nil {
		return nil, err
	}

	result = &internal.ChartData{
		Name:     chart.Name(),
		Version:  chart.Metadata.Version,
		ChartDir: chartDir,
	}

	if result.ChartBlob, err = filesystem.GetBlobFromOSPath(savedPath); err != nil {
		return nil, fmt.Errorf("error creating blob from downloaded chart %q: %w", savedPath, err)
	}
	provPath := savedPath + ".prov"
	if _, err := os.Stat(provPath); err == nil {
		if result.ProvBlob, err = filesystem.GetBlobFromOSPath(provPath); err != nil {
			return nil, fmt.Errorf("error creating blob from provenance file %q: %w", provPath, err)
		}
	}

	return result, nil
}

// pullChart downloads the chart resolvedRepo names into chartDir and loads it. With a manifest
// digest pin, an oci:// chart is pulled by that digest instead of by version, and its file is
// named as a pull by version would name it.
func pullChart(dl *downloader.ChartDownloader, helmRepo, resolvedRepo, wantVersion, chartDir string, pin godigest.Digest) (string, *chartv2.Chart, error) {
	version := ""
	pinnedName := ""
	verifyAfterRename := false
	var err error
	if pin != "" {
		if pinnedName, err = pinnedChartName(resolvedRepo, wantVersion); err != nil {
			return "", nil, err
		}
		if resolvedRepo, err = pinOCIReference(resolvedRepo, pin); err != nil {
			return "", nil, err
		}
		// Helm verifies before we rename, against a file named after the digest, which the
		// .prov does not list; it only knows <name>-<version>.tgz.
		if dl.Verify == downloader.VerifyIfPossible {
			dl.Verify = downloader.VerifyLater
			verifyAfterRename = true
		}
	} else if version, err = getVersion(wantVersion, resolvedRepo); err != nil {
		return "", nil, fmt.Errorf("error determining chart version: %w", err)
	}

	savedPath, _, err := dl.DownloadTo(resolvedRepo, version, chartDir)
	if err != nil {
		return "", nil, fmt.Errorf("error downloading chart %q version %q: %w", helmRepo, version, err)
	}

	chart, err := loader.Load(savedPath)
	if err != nil {
		return "", nil, fmt.Errorf("error loading downloaded chart from %q: %w", savedPath, err)
	}

	if pin == "" {
		return savedPath, chart, nil
	}
	if pinnedName == "" {
		pinnedName = fmt.Sprintf("%s-%s.tgz", chart.Name(), chart.Metadata.Version)
	}
	// A digest pull names the file after the digest; give it the name a tag pull would have.
	if savedPath, err = renameChart(savedPath, filepath.Join(chartDir, pinnedName)); err != nil {
		return "", nil, err
	}
	if verifyAfterRename {
		// Helm's VerifyIfPossible skips a chart without provenance; so do we.
		if _, statErr := os.Stat(savedPath + ".prov"); statErr == nil {
			if _, err := downloader.VerifyChart(savedPath, savedPath+".prov", dl.Keyring); err != nil {
				return "", nil, fmt.Errorf("error verifying provenance of chart %q: %w", helmRepo, err)
			}
		}
	}
	return savedPath, chart, nil
}

// pinnedChartName returns the file name a pull of chartRef by tag produces, so that a digest
// pull yields the same file name (and thus the same archive). It is "" when there is no tag.
func pinnedChartName(chartRef, wantVersion string) (string, error) {
	ref, err := looseref.ParseReference(strings.TrimPrefix(chartRef, "oci://"))
	if err != nil {
		return "", fmt.Errorf("error parsing OCI chart reference %q: %w", chartRef, err)
	}
	tag := wantVersion
	if tag == "" {
		tag = ref.Tag
	}
	if tag == "" {
		return "", nil
	}
	return fmt.Sprintf("%s-%s.tgz", path.Base(ref.Repository), tag), nil
}

// pinOCIReference rewrites an oci:// chart reference to pull the manifest d, dropping any tag.
func pinOCIReference(chartRef string, d godigest.Digest) (string, error) {
	if !strings.HasPrefix(chartRef, "oci://") {
		return "", fmt.Errorf("a manifest digest pins only oci:// chart references, got %q", chartRef)
	}
	ref, err := looseref.ParseReference(strings.TrimPrefix(chartRef, "oci://"))
	if err != nil {
		return "", fmt.Errorf("error parsing OCI chart reference %q: %w", chartRef, err)
	}
	return "oci://" + ref.Registry + "/" + ref.Repository + "@" + d.String(), nil
}

func renameChart(savedPath, target string) (string, error) {
	if savedPath == target {
		return savedPath, nil
	}
	if err := os.Rename(savedPath, target); err != nil {
		return "", fmt.Errorf("error renaming downloaded chart %q: %w", savedPath, err)
	}
	if _, err := os.Stat(savedPath + ".prov"); err == nil {
		if err := os.Rename(savedPath+".prov", target+".prov"); err != nil {
			return "", fmt.Errorf("error renaming provenance file of chart %q: %w", savedPath, err)
		}
	}
	return target, nil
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
		return false, fmt.Errorf("invalid helm repository URL %q: %w", helmRepo, err)
	}
	scheme, host := u.Scheme, u.Host
	switch scheme {
	case "http":
	case "oci":
		ref, err := looseref.ParseReference(strings.TrimPrefix(helmRepo, "oci://"))
		if err != nil {
			return false, fmt.Errorf("invalid helm OCI reference %q: %w", helmRepo, err)
		}
		scheme, host = "", ref.Host()
	default:
		return false, nil
	}
	plain, err := ocmhttp.PlainHTTPFor(ctx, cfg, host, scheme, false)
	if err != nil {
		return false, fmt.Errorf("helm repository %q: %w", helmRepo, err)
	}
	return plain, nil
}

// chartRegistryClient builds the registry client that pulls an oci:// chart once the index has
// resolved the chart URL: that URL decides which registry the client reaches, and so which
// credentials it holds and whether it speaks plain HTTP. Helm's registry client discards the
// caller's context (it calls context.Background() internally), so the lookup for that registry
// happens here rather than from a credential callback.
//
// Helm's OCI getter must be handed this client even without an HTTP configuration, or it pulls
// with a client of its own that holds none of these credentials. The client then carries the
// TLS material the getter would have used.
func chartRegistryClient(ctx context.Context, opt *option, helmRepo, resolvedRepo string, httpClient *http.Client, caFile, username, password string) (*registry.Client, bool, error) {
	registryCredentials, err := registryCredentialsFor(ctx, opt.CredentialResolver, helmRepo, resolvedRepo, username, password)
	if err != nil {
		return nil, false, err
	}
	plainHTTP, err := registryPlainHTTP(ctx, resolvedRepo, opt.HTTPConfig)
	if err != nil {
		return nil, false, err
	}
	if httpClient == nil {
		if httpClient, err = overlayInputTLS(ocmhttp.New(), caFile, opt.Credentials.CertFile, opt.Credentials.KeyFile); err != nil {
			return nil, false, err
		}
	}
	regClient, err := newRegistryClient(ctx, httpClient, registryCredentials, plainHTTP)
	if err != nil {
		return nil, false, err
	}
	return regClient, plainHTTP, nil
}

// registryPlainHTTP decides plain HTTP for the registry an oci:// chart is pulled from, rather
// than for the index that named it. Only an OCI pull uses the setting; an HTTP/S chart URL
// carries its own scheme.
func registryPlainHTTP(ctx context.Context, chartRef string, cfg *httpv1alpha1.Config) (bool, error) {
	if !registry.IsOCI(chartRef) {
		return false, nil
	}
	return chartPlainHTTP(ctx, chartRef, cfg)
}

// newHTTPClients builds, with an HTTP configuration, the clients for downloads and for
// index.yaml. One configuration (per-host routing, timeouts), with the TLS material of the
// input or credentials overriding its own, then serves the OCI registry client, the OCI chart
// pull and the HTTP/S getter alike. Without an HTTP configuration both are nil and helm's own
// defaults apply.
func newHTTPClients(opt *option, caFile string) (httpClient, indexClient *http.Client, err error) {
	if opt.HTTPConfig == nil {
		return nil, nil, nil
	}
	if httpClient, err = overlayInputTLS(ocmhttp.New(ocmhttp.WithConfig(opt.HTTPConfig)),
		caFile, opt.Credentials.CertFile, opt.Credentials.KeyFile); err != nil {
		return nil, nil, err
	}
	// index.yaml is parsed, never hashed, and compresses up to ~18x.
	if indexClient, err = overlayInputTLS(ocmhttp.New(ocmhttp.WithConfig(opt.HTTPConfig), ocmhttp.WithCompression()),
		caFile, opt.Credentials.CertFile, opt.Credentials.KeyFile); err != nil {
		return nil, nil, err
	}
	return httpClient, indexClient, nil
}

// newRegistryClient builds the OCI registry client, serving each registry in credentials the
// credentials recorded for it and every other registry the login `helm registry login` or
// `docker login` saved for it, if any.
//
// registry.ClientOptBasicAuth installs a credential function that ignores the registry it is
// asked about, so it hands one set of credentials to whatever registry the client ends up
// talking to. client may be nil, in which case the OCM http defaults (retries, transport
// timeouts) apply instead of the http.DefaultClient oras would otherwise fall back to.
func newRegistryClient(ctx context.Context, client *http.Client, credentials map[string]auth.Credential, plainHTTP bool) (*registry.Client, error) {
	if client == nil {
		client = ocmhttp.New()
	}
	logins, err := savedLogins(ctx)
	if err != nil {
		return nil, err
	}
	// auth.StaticCredential matches the host oras sends the request to, which for docker.io
	// is registry-1.docker.io. The saved logins come last: they are keyed by registry too, and
	// a credential from the OCM configuration takes precedence over them.
	perRegistry := make([]auth.CredentialFunc, 0, len(credentials)+1)
	for host, cred := range credentials {
		perRegistry = append(perRegistry, auth.StaticCredential(host, cred))
	}
	perRegistry = append(perRegistry, orascredentials.Credential(logins))
	opts := []registry.ClientOption{
		registry.ClientOptHTTPClient(client),
		registry.ClientOptAuthorizer(auth.Client{
			Client: client,
			Credential: func(ctx context.Context, hostport string) (auth.Credential, error) {
				for _, credentialFor := range perRegistry {
					cred, err := credentialFor(ctx, hostport)
					if err != nil {
						return auth.EmptyCredential, err
					}
					if cred != auth.EmptyCredential {
						return cred, nil
					}
				}
				return auth.EmptyCredential, nil
			},
		}),
	}
	if plainHTTP {
		opts = append(opts, registry.ClientOptPlainHTTP())
	}
	regClient, err := registry.NewClient(opts...)
	if err != nil {
		return nil, fmt.Errorf("error creating registry client: %w", err)
	}
	return regClient, nil
}

// savedLogins opens the logins helm's own registry client falls back to without explicit
// credentials: the helm registry configuration, then the docker configuration, with the same
// store options.
func savedLogins(ctx context.Context) (orascredentials.Store, error) {
	opts := orascredentials.StoreOptions{AllowPlaintextPut: true, DetectDefaultNativeStore: true}
	helmLogins, err := orascredentials.NewStore(helmpath.ConfigPath(registry.CredentialsFileBasename), opts)
	if err != nil {
		return nil, fmt.Errorf("error reading the helm registry logins: %w", err)
	}
	dockerLogins, err := orascredentials.NewStoreFromDocker(opts)
	if err != nil {
		// Helm continues with its own logins here too; this only fails when the home
		// directory cannot be determined.
		slog.DebugContext(ctx, "docker logins are not available", slog.String("error", err.Error()))
		return helmLogins, nil
	}
	return orascredentials.NewStoreWithFallbacks(helmLogins, dockerLogins), nil
}

// registryCredentialsFor records which credentials each registry the chart pull may reach is
// served. helmRepo is the repository username and password were resolved for; resolvedRepo is
// the chart URL its index.yaml produced, which for a remote or virtual repository names the
// upstream registry instead.
//
// A resolvedRepo on another host is served whatever the configuration holds for that host
// under the OCIRegistry consumer type — the same lookup the GitHub binding performs per host,
// done eagerly here because helm's registry client discards the context it is called with and
// so cannot ask a credential callback at request time. Without a resolver, or with nothing
// configured for that host, it is served nothing rather than credentials resolved for the
// repository.
func registryCredentialsFor(ctx context.Context, resolver credentials.Resolver, helmRepo, resolvedRepo, username, password string) (map[string]auth.Credential, error) {
	repoHost, err := registryHost(helmRepo)
	if err != nil {
		return nil, err
	}
	registryCredentials := map[string]auth.Credential{}
	if username != "" || password != "" {
		registryCredentials[repoHost] = auth.Credential{Username: username, Password: password}
	}

	resolvedHost, err := registryHost(resolvedRepo)
	if err != nil {
		return nil, err
	}
	// An HTTP/S chart URL is fetched by the HTTP getter, which never uses these credentials,
	// so a failing OCI lookup for its host must not fail the download.
	if resolvedHost == "" || resolvedHost == repoHost || !registry.IsOCI(resolvedRepo) {
		return registryCredentials, nil
	}

	resolved, err := resolveRegistryCredential(ctx, resolver, resolvedHost)
	if err != nil {
		return nil, err
	}
	if resolved != auth.EmptyCredential {
		registryCredentials[resolvedHost] = resolved
	}
	return registryCredentials, nil
}

// resolveRegistryCredential resolves the credentials configured for registry under the
// OCIRegistry consumer type, returning auth.EmptyCredential when there is no resolver or
// nothing configured for that registry.
func resolveRegistryCredential(ctx context.Context, resolver credentials.Resolver, registry string) (auth.Credential, error) {
	if resolver == nil {
		return auth.EmptyCredential, nil
	}
	identity, err := internal.CredentialConsumerIdentity("oci://" + registry)
	if err != nil {
		return auth.EmptyCredential, fmt.Errorf("error building an OCI consumer identity for %q: %w", registry, err)
	}
	resolved, err := resolver.Resolve(ctx, identity)
	if err != nil {
		if errors.Is(err, credentials.ErrNotFound) {
			return auth.EmptyCredential, nil
		}
		return auth.EmptyCredential, fmt.Errorf("error resolving OCI credentials for %q: %w", registry, err)
	}
	ociCreds, err := helmcredsv1.ConvertToOCICredentials(resolved)
	if err != nil {
		return auth.EmptyCredential, fmt.Errorf("error converting the OCI credentials of %q: %w", registry, err)
	}
	if ociCreds == nil {
		return auth.EmptyCredential, nil
	}
	password := ociCreds.Password
	if password == "" {
		password = ociCreds.AccessToken
	}
	if ociCreds.Username == "" && password == "" {
		return auth.EmptyCredential, nil
	}
	return auth.Credential{Username: ociCreds.Username, Password: password}, nil
}

// registryHost returns the host (including a port) of a Helm repository reference, which may
// be an oci:// reference, an HTTP/S repository URL, or a bare OCI reference without a scheme.
func registryHost(ref string) (string, error) {
	if u, err := url.Parse(ref); err == nil && u.Host != "" {
		return u.Host, nil
	}
	parsed, err := looseref.ParseReference(strings.TrimPrefix(ref, "oci://"))
	if err != nil {
		return "", fmt.Errorf("error determining the registry host of %q: %w", ref, err)
	}
	return parsed.Registry, nil
}

// ResolveOCIManifestDigest resolves the manifest digest an oci:// chart reference points to.
func ResolveOCIManifestDigest(ctx context.Context, chartReference string, credentials *ocicredsv1.OCICredentials, httpConfig *httpv1alpha1.Config) (godigest.Digest, error) {
	if err := ctx.Err(); err != nil {
		return "", fmt.Errorf("context cancelled before resolving OCI digest: %w", err)
	}

	ref := strings.TrimPrefix(chartReference, "oci://")

	var username, password string
	if credentials != nil {
		username = credentials.Username
		password = credentials.Password
		if password == "" {
			password = credentials.AccessToken
		}
	}
	var client *http.Client
	if httpConfig != nil {
		client = ocmhttp.New(ocmhttp.WithConfig(httpConfig))
	}
	// The reference is the repository the credentials were resolved for, so no other
	// registry is reached here and none is recorded.
	registryCredentials, err := registryCredentialsFor(ctx, nil, chartReference, chartReference, username, password)
	if err != nil {
		return "", err
	}
	plainHTTP, err := chartPlainHTTP(ctx, chartReference, httpConfig)
	if err != nil {
		return "", err
	}
	regClient, err := newRegistryClient(ctx, client, registryCredentials, plainHTTP)
	if err != nil {
		return "", err
	}

	// Helm's registry Resolve does not accept a context, so we run it in a
	// goroutine and select on the context to allow cancellation.
	type resolveResult struct {
		digest godigest.Digest
		err    error
	}
	ch := make(chan resolveResult, 1)
	go func() {
		desc, resolveErr := regClient.Resolve(ref)
		if resolveErr != nil {
			ch <- resolveResult{err: resolveErr}
			return
		}
		ch <- resolveResult{digest: desc.Digest}
	}()

	select {
	case <-ctx.Done():
		return "", fmt.Errorf("context cancelled while resolving OCI chart reference %q: %w", ref, ctx.Err())
	case res := <-ch:
		if res.err != nil {
			return "", fmt.Errorf("error resolving OCI chart reference %q: %w", ref, res.err)
		}
		return res.digest, nil
	}
}

// GetterProviders returns the available getter providers.
// This replaces the need for cli.New() and avoids the explosion of the dependency tree.
// When client is non-nil, the HTTP/S provider uses a custom getter backed by
// that client so per-host routing and full timeout config apply on the HTTP/S
// path as well as the OCI path. The opts struct carries the credential and
// header values that httpConfigGetter needs, bypassing the opaque
// getter.Option type.
func GetterProviders(client *http.Client, opts HTTPConfigGetterOpts) getter.Providers {
	providers := getter.Providers{
		{
			Schemes: []string{"http", "https"},
			New: func(options ...getter.Option) (getter.Getter, error) {
				options = append(options, defaultOptions...)
				return getter.NewHTTPGetter(options...)
			},
		},
		{
			Schemes: []string{registry.OCIScheme},
			New:     getter.NewOCIGetter,
		},
	}
	if client != nil {
		providers[0].New = func(_ ...getter.Option) (getter.Getter, error) {
			return NewHTTPConfigGetter(client, opts)
		}
	}
	return providers
}

// IndexGetterProviders returns the getter providers that fetch the index of the HTTP/S
// repository helmRepo with httpConfig and credentials, as chart downloads do. Their
// requests end with ctx. Without httpConfig the default Helm client is used, which is
// bounded by its own timeout instead. An http:// repository is refused unless plainHTTP
// is enabled for its host, as for chart downloads, so credentials do not go out in
// cleartext by accident.
func IndexGetterProviders(ctx context.Context, helmRepo string, credentials *helmcredsv1.HelmHTTPCredentials, httpConfig *httpv1alpha1.Config) (getter.Providers, error) {
	if _, err := chartPlainHTTP(ctx, helmRepo, httpConfig); err != nil {
		return nil, err
	}
	if httpConfig == nil {
		return GetterProviders(nil, HTTPConfigGetterOpts{}), nil
	}
	if credentials == nil {
		credentials = &helmcredsv1.HelmHTTPCredentials{}
	}
	_, indexClient, err := newHTTPClients(&option{Credentials: credentials, HTTPConfig: httpConfig}, "")
	if err != nil {
		return nil, err
	}
	return GetterProviders(indexClient, HTTPConfigGetterOpts{
		username: credentials.Username,
		password: credentials.Password,
		baseURL:  helmRepo,
		ctx:      ctx,
	}), nil
}

// getVersion determines the version of the chart to download based on the provided version override and the helm repository URL.
// We don't let helm download decide on the version of the chart. Version, either through ref or through
// the spec.Version field always MUST be defined. This is only true for OCI repositories.
// In the case of HTTP/S repositories, the version is taken from the URL.
func getVersion(versionOverride, helmRepo string) (string, error) {
	if versionOverride == "" && strings.HasPrefix(helmRepo, "oci://") {
		stripped := strings.TrimPrefix(helmRepo, "oci://")
		ref, err := looseref.ParseReference(stripped)
		if err != nil {
			return "", fmt.Errorf("error parsing helm repository reference %q: %w", helmRepo, err)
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
// (*v1.Helm).ChartReference(). Most of this logic is replicated from `FindChartInRepoURL`.
// Looks up the chart entry and returns the absolute URL from urls[0]. The reason for extracting
// that logic and not using directly, is so we can set cacheDir to our configured location.
//
// Returns helmRepo unchanged when no resolution was possible.
func resolveHTTPChartURL(ctx context.Context, helmRepo, requestedVersion, tmpDir string, providers getter.Providers, entry *helmrepo.Entry) (string, error) {
	// resolveHTTPChartURL is called speculatively: helmRepo may be a direct .tgz URL,
	// an OCI reference, or any form not produced by ChartReference(). All of those are
	// passed through unchanged so that helm's DownloadTo can handle them directly.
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
	entry.URL = repoBase

	if requestedVersion != "" {
		chartVersion = requestedVersion
	}

	cacheDir, err := os.MkdirTemp(tmpDir, "helm-index*")
	if err != nil {
		return "", fmt.Errorf("error creating temp dir for index.yaml: %w", err)
	}
	defer func() { _ = os.RemoveAll(cacheDir) }()

	chartRepo, err := helmrepo.NewChartRepository(entry, providers)
	if err != nil {
		return "", fmt.Errorf("error creating chart repository for %q: %w", repoBase, err)
	}
	chartRepo.CachePath = cacheDir

	slog.DebugContext(ctx, "fetching Helm repository index", "url", repoBase)

	idxPath, err := chartRepo.DownloadIndexFile()
	if err != nil {
		return "", fmt.Errorf("error fetching index.yaml from %q: %w", repoBase, err)
	}

	index, err := helmrepo.LoadIndexFile(idxPath)
	if err != nil {
		return "", fmt.Errorf("error parsing index.yaml from %q: %w", repoBase, err)
	}

	cv, err := ChartVersionFromIndex(index, chartName, chartVersion)
	if err != nil {
		return "", fmt.Errorf("error resolving chart in index at %q: %w", repoBase, err)
	}

	if len(cv.URLs) == 0 {
		return "", fmt.Errorf("chart %q version %q has no download URLs in index at %q", chartName, chartVersion, repoBase)
	}

	absURL, err := helmrepo.ResolveReferenceURL(repoBase, cv.URLs[0])
	if err != nil {
		return "", fmt.Errorf("error resolving chart URL %q against base %q: %w", cv.URLs[0], repoBase, err)
	}

	return absURL, nil
}

// sameHost reports whether two URLs share the same scheme and host (including port).
func sameHost(a, b string) bool {
	ua, err := url.Parse(a)
	if err != nil {
		return false
	}
	ub, err := url.Parse(b)
	if err != nil {
		return false
	}
	return ua.Scheme == ub.Scheme && ua.Host == ub.Host
}
