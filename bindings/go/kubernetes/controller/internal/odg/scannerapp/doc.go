// Package scannerapp is the one wiring of a scanner service binary: everything a scanner
// process does besides scanning.
//
// A scanner binary is a driver, that is an implementation of
// ocm.software/open-component-model/bindings/go/scan.Scanner, plus [Run]: the OCM
// configuration files of --ocm-config, logging, telemetry, the HTTP client, a temporary
// directory, the scanner contract of
// ocm.software/open-component-model/bindings/go/scan/service on an HTTP listener with
// health, readiness and metrics endpoints, and a shutdown that lets running scans end.
//
// The main function of a scanner binary names the binary and the configuration types of
// its driver, and says how the driver is built from the configuration:
//
//	err := scannerapp.Run(context.Background(), scannerapp.Options{
//		Name:        "odg-example-scanner",
//		ConfigTypes: []runtime.Type{runtime.NewVersionedType(examplev1alpha1.ConfigType, examplev1alpha1.Version)},
//		Build: func(ctx context.Context, b scannerapp.BuildContext) (scannerapp.Built, error) {
//			cfg, err := examplev1alpha1.LookupConfig(b.Config)
//			if err != nil {
//				return scannerapp.Built{}, err
//			}
//			return scannerapp.Built{
//				Scanner: example.New(cfg, b.HTTPClient, b.TempDir),
//				Server:  scannerapp.ServerConfig{BindAddress: cfg.Server.BindAddress, MaxConcurrentScans: cfg.MaxConcurrentScans},
//			}, nil
//		},
//	})
//
// The package uses no Kubernetes API. A scanner process needs no service account.
package scannerapp
