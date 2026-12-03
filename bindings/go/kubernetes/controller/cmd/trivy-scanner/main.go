// Command trivy-scanner is the Trivy scanner service of Open Delivery Gear: it serves
// the scanner contract and scans what it is sent with the trivy executable beside it.
//
// It is configured by OCM configuration files only (--ocm-config, repeatable):
// trivy.scanner.config.ocm.software for the scanner, and telemetry, http and filesystem
// configuration for the process.
package main

import (
	"context"
	"log/slog"
	"os"
	"path/filepath"

	"ocm.software/open-component-model/bindings/go/kubernetes/controller/internal/odg/scannerapp"
	ocmruntime "ocm.software/open-component-model/bindings/go/runtime"
	"ocm.software/open-component-model/bindings/go/scan/trivy"
	trivyv1alpha1 "ocm.software/open-component-model/bindings/go/scan/trivy/spec/config/v1alpha1"
)

// name is the name of the binary in its telemetry.
const name = "odg-trivy-scanner"

func main() {
	err := scannerapp.Run(context.Background(), scannerapp.Options{
		Name: name,
		ConfigTypes: []ocmruntime.Type{
			ocmruntime.NewVersionedType(trivyv1alpha1.ConfigType, trivyv1alpha1.Version),
			ocmruntime.NewUnversionedType(trivyv1alpha1.ConfigType),
		},
		Build: build,
	})
	if err != nil {
		slog.Error(name+" failed", "error", err)
		os.Exit(1)
	}
}

// build creates the Trivy driver from the configuration. The databases are loaded and
// kept fresh in the background: the service is alive at once and ready when both
// databases are there.
func build(_ context.Context, b scannerapp.BuildContext) (scannerapp.Built, error) {
	cfg, err := trivyv1alpha1.LookupConfig(b.Config)
	if err != nil {
		return scannerapp.Built{}, err
	}
	// The service keeps its databases apart from the cache of a trivy somebody runs by
	// hand, and needs a directory of its own to replace them while it scans.
	cacheDir := cfg.CacheDir
	if cacheDir == "" {
		cacheDir = filepath.Join(os.TempDir(), "trivy")
	}
	options := []trivy.Option{trivy.WithConfig(cfg), trivy.WithCacheDir(cacheDir), trivy.WithTempDir(b.TempDir)}
	// Only a service that is configured to fetch says that it does (fetch.enabled): it
	// needs a network path to registries that a service that is sent content does not.
	fetcher, err := scannerapp.NewFetcher(b, cfg.Fetch)
	if err != nil {
		return scannerapp.Built{}, err
	}
	if fetcher != nil {
		options = append(options, trivy.WithFetcher(fetcher))
	}
	scanner := trivy.New(options...)
	return scannerapp.Built{
		Scanner:    scanner,
		Server:     scannerapp.NewServerConfig(cfg.Server, cfg.MaxConcurrentScans),
		Background: scanner.Run,
	}, nil
}
