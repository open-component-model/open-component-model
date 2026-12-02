package ocmplugins

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"path/filepath"

	checksumhttpv1alpha1 "ocm.software/open-component-model/bindings/go/configuration/checksum/http/v1alpha1/spec"
	filesystemv1alpha1 "ocm.software/open-component-model/bindings/go/configuration/filesystem/v1alpha1/spec"
	genericv1 "ocm.software/open-component-model/bindings/go/configuration/generic/v1/spec"
	gitrepository "ocm.software/open-component-model/bindings/go/git/repository"
	githubdigest "ocm.software/open-component-model/bindings/go/github/digest"
	githubrepository "ocm.software/open-component-model/bindings/go/github/repository/resource"
	gpghandler "ocm.software/open-component-model/bindings/go/gpg/signing/handler"
	helmcredentials "ocm.software/open-component-model/bindings/go/helm/spec/credentials"
	httpclient "ocm.software/open-component-model/bindings/go/http"
	httpv1alpha1 "ocm.software/open-component-model/bindings/go/http/spec/config/v1alpha1"
	ocicache "ocm.software/open-component-model/bindings/go/oci/cache"
	ocicredentials "ocm.software/open-component-model/bindings/go/oci/credentials"
	"ocm.software/open-component-model/bindings/go/oci/repository/provider"
	ocires "ocm.software/open-component-model/bindings/go/oci/repository/resource"
	ocicachev1alpha1 "ocm.software/open-component-model/bindings/go/oci/spec/config/cache/v1alpha1"
	ociidentityv1 "ocm.software/open-component-model/bindings/go/oci/spec/identity/v1"
	ocirepository "ocm.software/open-component-model/bindings/go/oci/spec/repository"
	ocitar "ocm.software/open-component-model/bindings/go/oci/tar"
	"ocm.software/open-component-model/bindings/go/oci/transformer"
	"ocm.software/open-component-model/bindings/go/plugin/manager"
	"ocm.software/open-component-model/bindings/go/rsa/signing/handler"
	signingv1alpha1 "ocm.software/open-component-model/bindings/go/rsa/signing/v1alpha1"
	ocmruntime "ocm.software/open-component-model/bindings/go/runtime"
	s3repository "ocm.software/open-component-model/bindings/go/s3/repository"
	sigstorehandler "ocm.software/open-component-model/bindings/go/sigstore/signing/handler"
	wgetrepository "ocm.software/open-component-model/bindings/go/wget/repository"
)

// Options configures [NewPluginManager].
type Options struct {
	// TempDir is where plugins write temporary files. Empty: the temporary directory
	// of the system.
	TempDir string
	// BlobCache is the OCI blob cache shared by every plugin manager of the process.
	BlobCache *ocicache.BlobCache
	// UserAgent names the process to OCI registries.
	UserAgent string
}

// Option configures [NewPluginManager].
type Option func(*Options)

// WithTempDir sets the root for temporary files written by plugins.
func WithTempDir(dir string) Option {
	return func(o *Options) {
		o.TempDir = dir
	}
}

// WithBlobCache shares the OCI blob cache between plugin managers. Without it, OCI caching is disabled,
// because the cache owns its directory and several plugin managers of one process must not each build
// their own.
func WithBlobCache(bc *ocicache.BlobCache) Option {
	return func(o *Options) {
		o.BlobCache = bc
	}
}

// WithUserAgent names the process to OCI registries: it is the User-Agent of the requests of the
// component version repositories and of OCI resource downloads, and the creator annotation of a
// component version the process writes. Without it the default of the oci binding applies.
//
// Downloads from other sources (git, GitHub, HTTP, S3) do not carry it.
func WithUserAgent(userAgent string) Option {
	return func(o *Options) {
		o.UserAgent = userAgent
	}
}

// NewBlobCache creates the blob cache to pass to [WithBlobCache]. There is no reference cache:
// it never serves tag lookups from cache, and those are what the callers resolve.
// A nil cfg uses the cache defaults.
func NewBlobCache(tempDir string, cfg *ocicachev1alpha1.Config) (*ocicache.BlobCache, error) {
	if tempDir == "" {
		tempDir = os.TempDir()
	}
	opts := ocicache.Options{Dir: filepath.Join(tempDir, "ocm-oci-cas")}
	if cfg != nil {
		opts.RemotePolicy = ocicache.RemotePolicy(cfg.RemotePolicy)
	}
	return ocicache.NewBlobCache(opts)
}

// NewPluginManager builds a plugin manager with the built-in plugins that need no Kubernetes package:
// component version repositories (OCI registries and CTF archives), the resource repositories and digest
// processors of OCI, git, GitHub, HTTP and S3, the docker config as credential repository of registries,
// the RSA, GPG and sigstore signature handlers, and the OCI blob transformer. The HTTP settings of the
// plugins come from the http.config.ocm.software of cfg.
//
// See the package documentation for what is not registered.
func NewPluginManager(ctx context.Context, cfg *genericv1.Config, logger *slog.Logger, opts ...Option) (*manager.PluginManager, error) {
	options := &Options{}
	for _, opt := range opts {
		opt(options)
	}

	httpCfg, err := httpv1alpha1.LookupConfig(cfg)
	if err != nil {
		return nil, fmt.Errorf("failed to look up http configuration: %w", err)
	}
	checksumCfg, err := checksumhttpv1alpha1.LookupConfig(cfg)
	if err != nil {
		return nil, fmt.Errorf("failed to look up checksum configuration: %w", err)
	}

	fsCfg := &filesystemv1alpha1.Config{}
	if options.TempDir != "" {
		fsCfg.TempFolder = &options.TempDir
	}

	pm := manager.NewPluginManager(ctx, manager.WithArtifactVerifier(ocitar.LayoutVerifier{}))

	providerOpts := []provider.Option{
		provider.WithScheme(ocirepository.Scheme),
		provider.WithUserAgent(options.UserAgent),
		provider.WithTempDir(options.TempDir),
		provider.WithHTTPConfig(httpCfg),
	}
	if options.BlobCache != nil {
		providerOpts = append(providerOpts, provider.WithBlobCache(options.BlobCache))
	}
	repositoryProvider := provider.NewComponentVersionRepositoryProvider(providerOpts...)

	signingHandler, err := handler.New(signingv1alpha1.Scheme, true)
	if err != nil {
		return nil, fmt.Errorf("failed to create signing handler: %w", err)
	}

	gpgSigningHandler, err := gpghandler.New(nil)
	if err != nil {
		return nil, fmt.Errorf("failed to create GPG signing handler: %w", err)
	}

	sigstoreSigningHandler := sigstorehandler.New(sigstorehandler.WithTempDir(options.TempDir))

	ociResourceRepoPlugin := ocires.NewResourceRepository(
		fsCfg,
		ocires.WithUserAgent(options.UserAgent),
		ocires.WithHTTPConfig(httpCfg),
	)

	// Resources of these access types are downloaded to be verified, deployed or scanned.
	httpClient := httpclient.New(httpclient.WithConfig(httpCfg))
	gitRepository := gitrepository.NewResourceRepository(fsCfg, gitrepository.WithHTTPClient(httpClient))
	gitHubRepository := githubrepository.NewResourceRepository(githubrepository.WithHTTPClient(httpClient))
	gitHubDigestProcessor := githubdigest.NewDigestProcessor(githubrepository.WithHTTPClient(httpClient))
	wgetRepository := wgetrepository.NewResourceRepository(wgetrepository.WithHTTPClient(httpClient), wgetrepository.WithChecksumConfig(checksumCfg))
	s3Repository := s3repository.NewResourceRepository(s3repository.WithHTTPConfig(httpCfg))

	if err := errors.Join(
		pm.ComponentVersionRepositoryRegistry.RegisterInternalComponentVersionRepositoryPlugin(repositoryProvider),
		pm.SigningRegistry.RegisterInternalComponentSignatureHandler(signingHandler),
		pm.SigningRegistry.RegisterInternalComponentSignatureHandler(gpgSigningHandler),
		pm.SigningRegistry.RegisterInternalComponentSignatureHandler(sigstoreSigningHandler),
		pm.CredentialRepositoryRegistry.RegisterInternalCredentialRepositoryPlugin(
			&ocicredentials.OCICredentialRepository{},
			[]ocmruntime.Type{ociidentityv1.Type},
		),
		pm.ResourcePluginRegistry.RegisterInternalResourcePlugin(ociResourceRepoPlugin),
		pm.DigestProcessorRegistry.RegisterInternalDigestProcessorPlugin(ociResourceRepoPlugin),
		pm.ResourcePluginRegistry.RegisterInternalResourcePlugin(gitRepository),
		pm.DigestProcessorRegistry.RegisterInternalDigestProcessorPlugin(gitRepository),
		pm.ResourcePluginRegistry.RegisterInternalResourcePlugin(gitHubRepository),
		pm.DigestProcessorRegistry.RegisterInternalDigestProcessorPlugin(gitHubDigestProcessor),
		pm.ResourcePluginRegistry.RegisterInternalResourcePlugin(wgetRepository),
		pm.DigestProcessorRegistry.RegisterInternalDigestProcessorPlugin(wgetRepository),
		pm.ResourcePluginRegistry.RegisterInternalResourcePlugin(s3Repository),
		pm.DigestProcessorRegistry.RegisterInternalDigestProcessorPlugin(s3Repository),
		pm.BlobTransformerRegistry.RegisterInternalBlobTransformerPlugin(transformer.New(logger)),
	); err != nil {
		return nil, fmt.Errorf("failed to register internal plugins: %w", err)
	}

	// Each internal plugin declares the credential types it consumes. The types of the helm binding
	// are registered from its specification: no plugin of it is registered here, and a configuration
	// holding such a credential must still load.
	if err := errors.Join(
		pm.CredentialTypeRegistry.RegisterInternalCredentialTypeSchemeProvider(signingHandler),
		pm.CredentialTypeRegistry.RegisterInternalCredentialTypeSchemeProvider(gpgSigningHandler),
		pm.CredentialTypeRegistry.RegisterInternalCredentialTypeSchemeProvider(sigstoreSigningHandler),
		pm.CredentialTypeRegistry.RegisterInternalCredentialTypeSchemeProvider(ociResourceRepoPlugin),
		pm.CredentialTypeRegistry.Register(helmcredentials.Scheme),
		pm.CredentialTypeRegistry.RegisterInternalCredentialTypeSchemeProvider(gitRepository),
		pm.CredentialTypeRegistry.RegisterInternalCredentialTypeSchemeProvider(gitHubRepository),
		pm.CredentialTypeRegistry.RegisterInternalCredentialTypeSchemeProvider(gitHubDigestProcessor),
		pm.CredentialTypeRegistry.RegisterInternalCredentialTypeSchemeProvider(wgetRepository),
		pm.CredentialTypeRegistry.RegisterInternalCredentialTypeSchemeProvider(s3Repository),
	); err != nil {
		return nil, fmt.Errorf("failed to register credential types: %w", err)
	}

	return pm, nil
}
