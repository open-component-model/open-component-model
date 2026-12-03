// Command clamav-scanner is the ClamAV scanner service of Open Delivery Gear: it serves
// the scanner contract and scans what it is sent for malware with the clamscan
// executable beside it.
//
// It is configured by OCM configuration files only (--ocm-config, repeatable):
// clamav.scanner.config.ocm.software for the scanner, and telemetry, http and
// filesystem configuration for the process.
package main

import (
	"context"
	"log/slog"
	"os"

	"ocm.software/open-component-model/bindings/go/kubernetes/controller/internal/odg/scannerapp"
	ocmruntime "ocm.software/open-component-model/bindings/go/runtime"
	"ocm.software/open-component-model/bindings/go/scan/clamav"
	clamavv1alpha1 "ocm.software/open-component-model/bindings/go/scan/clamav/spec/config/v1alpha1"
)

// name is the name of the binary in its telemetry.
const name = "odg-clamav-scanner"

func main() {
	err := scannerapp.Run(context.Background(), scannerapp.Options{
		Name: name,
		ConfigTypes: []ocmruntime.Type{
			ocmruntime.NewVersionedType(clamavv1alpha1.ConfigType, clamavv1alpha1.Version),
			ocmruntime.NewUnversionedType(clamavv1alpha1.ConfigType),
		},
		Build: build,
	})
	if err != nil {
		slog.Error(name+" failed", "error", err)
		os.Exit(1)
	}
}

// build creates the ClamAV driver from the configuration. The signature database is
// loaded and kept fresh in the background: the service is alive at once and ready when
// there is a database ClamAV loads. Without a configured cache directory the database
// is kept in the directory "clamav" of the system's temporary directory.
func build(_ context.Context, b scannerapp.BuildContext) (scannerapp.Built, error) {
	cfg, err := clamavv1alpha1.LookupConfig(b.Config)
	if err != nil {
		return scannerapp.Built{}, err
	}
	scanner := clamav.New(clamav.WithConfig(cfg), clamav.WithTempDir(b.TempDir))
	return scannerapp.Built{
		Scanner:    scanner,
		Server:     scannerapp.NewServerConfig(cfg.Server, cfg.MaxConcurrentScans),
		Background: scanner.Run,
	}, nil
}
