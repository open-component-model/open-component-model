// Command odg is the Open Delivery Gear service: the central API for scan policies,
// findings and triage, with its scheduler and its dispatcher.
//
//	odg --ocm-config <file> [--ocm-config <file>…] serve
//	odg --ocm-config <file> migrate
//	odg --ocm-config <file> triage-policy list
//	odg --ocm-config <file> triage-policy activate <hash>
//
// It is configured by OCM configuration files only: odg.config.ocm.software says which
// roles a process runs, where it listens and which database it uses; scanners, the
// proposed triage policy, telemetry, credentials and HTTP settings are the
// configuration types of the subsystems the service uses. There are no other flags and
// no environment variables.
//
// The commands and the parts of the service this binary is built with are in
// ocm.software/open-component-model/bindings/go/kubernetes/controller/cmd/odg/app.
package main

import (
	"context"
	"os"

	"ocm.software/open-component-model/bindings/go/kubernetes/controller/cmd/odg/app"
)

func main() {
	os.Exit(app.Main(context.Background(), os.Args[1:]))
}
