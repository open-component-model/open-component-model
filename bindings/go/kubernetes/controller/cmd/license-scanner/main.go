// Command license-scanner is the licence scanner service of Open Delivery Gear: it
// serves the scanner contract and reports the licences the SBOMs it is sent declare.
//
// It is configured by OCM configuration files only (--ocm-config, repeatable):
// license.scanner.config.ocm.software for the service, and telemetry, http and
// filesystem configuration for the process.
package main

import (
	"context"
	"log/slog"
	"os"

	"ocm.software/open-component-model/bindings/go/kubernetes/controller/internal/odg/scannerapp"
	ocmruntime "ocm.software/open-component-model/bindings/go/runtime"
	"ocm.software/open-component-model/bindings/go/scan/license"
	licensev1alpha1 "ocm.software/open-component-model/bindings/go/scan/license/spec/config/v1alpha1"
)

// name is the name of the binary in its telemetry.
const name = "odg-license-scanner"

func main() {
	err := scannerapp.Run(context.Background(), scannerapp.Options{
		Name: name,
		ConfigTypes: []ocmruntime.Type{
			ocmruntime.NewVersionedType(licensev1alpha1.ConfigType, licensev1alpha1.Version),
			ocmruntime.NewUnversionedType(licensev1alpha1.ConfigType),
		},
		Build: build,
	})
	if err != nil {
		slog.Error(name+" failed", "error", err)
		os.Exit(1)
	}
}

// build creates the licence scanner. It needs no tool, no database and no background
// work: the service is ready at once.
func build(_ context.Context, b scannerapp.BuildContext) (scannerapp.Built, error) {
	cfg, err := licensev1alpha1.LookupConfig(b.Config)
	if err != nil {
		return scannerapp.Built{}, err
	}
	return scannerapp.Built{
		Scanner: license.New(),
		Server:  scannerapp.NewServerConfig(cfg.Server, cfg.MaxConcurrentScans),
	}, nil
}
