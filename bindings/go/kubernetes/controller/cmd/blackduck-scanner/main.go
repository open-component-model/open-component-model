// Command blackduck-scanner is the Black Duck scanner service of Open Delivery Gear: it
// serves the scanner contract, imports the SBOMs it is sent into a Black Duck server,
// reports what Black Duck knows about them, remediation states included, and sets the
// remediations it is asked to write back.
//
// It is configured by OCM configuration files only (--ocm-config, repeatable):
// blackduck.scanner.config.ocm.software for the scanner, credentials.config.ocm.software
// for the API token (a consumer with an identity of type BlackDuck/v1 for the URL of the
// server and the property apiToken), and telemetry, http and filesystem configuration
// for the process.
package main

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"os"

	genericv1 "ocm.software/open-component-model/bindings/go/configuration/generic/v1/spec"
	"ocm.software/open-component-model/bindings/go/credentials"
	"ocm.software/open-component-model/bindings/go/kubernetes/controller/internal/odg/scannerapp"
	"ocm.software/open-component-model/bindings/go/kubernetes/controller/internal/odg/scannerapp/credentialgraph"
	identityv1 "ocm.software/open-component-model/bindings/go/kubernetes/controller/internal/odg/spec/identity/v1"
	ocmruntime "ocm.software/open-component-model/bindings/go/runtime"
	"ocm.software/open-component-model/bindings/go/scan/blackduck"
	blackduckv1alpha1 "ocm.software/open-component-model/bindings/go/scan/blackduck/spec/config/v1alpha1"
)

// name is the name of the binary in its telemetry.
const name = "odg-blackduck-scanner"

func main() {
	err := scannerapp.Run(context.Background(), scannerapp.Options{
		Name: name,
		ConfigTypes: []ocmruntime.Type{
			ocmruntime.NewVersionedType(blackduckv1alpha1.ConfigType, blackduckv1alpha1.Version),
			ocmruntime.NewUnversionedType(blackduckv1alpha1.ConfigType),
		},
		Build: build,
	})
	if err != nil {
		slog.Error(name+" failed", "error", err)
		os.Exit(1)
	}
}

// build creates the Black Duck driver from the configuration and the API token the
// credentials of the configuration hold for the server. The driver connects to Black
// Duck in the background: the service is alive at once and ready when Black Duck has
// accepted the token.
func build(ctx context.Context, b scannerapp.BuildContext) (scannerapp.Built, error) {
	cfg, err := blackduckv1alpha1.LookupConfig(b.Config)
	if err != nil {
		return scannerapp.Built{}, err
	}
	token, err := apiToken(ctx, b.Config, cfg.URL)
	if err != nil {
		return scannerapp.Built{}, err
	}
	scanner, err := blackduck.NewFromConfig(cfg, token, b.HTTPClient)
	if err != nil {
		return scannerapp.Built{}, err
	}
	return scannerapp.Built{
		Scanner:    scanner,
		Server:     scannerapp.NewServerConfig(cfg.Server, cfg.MaxConcurrentScans),
		Background: scanner.Run,
	}, nil
}

// apiToken returns the API token for the Black Duck server at the given URL: the
// property apiToken of the credentials the configuration holds for the consumer
// identity of the server.
func apiToken(ctx context.Context, cfg *genericv1.Config, server string) (string, error) {
	identity, err := identityv1.BlackDuck(server)
	if err != nil {
		return "", fmt.Errorf("black duck server: %w", err)
	}
	missing := func(cause error) error {
		return fmt.Errorf("no credentials for BlackDuck server %s: credentials.config.ocm.software needs a consumer with the identity %s "+
			"and credentials with the property %s: %w", server, describe(identity), identityv1.CredentialAPIToken, cause)
	}

	graph, err := credentialgraph.New(ctx, cfg, identityv1.Provider{})
	if err != nil {
		return "", fmt.Errorf("credentials of the configuration: %w", err)
	}
	resolved, err := graph.Resolve(ctx, identity)
	if errors.Is(err, credentials.ErrNotFound) {
		return "", missing(err)
	}
	if err != nil {
		return "", fmt.Errorf("resolving the credentials for BlackDuck server %s: %w", server, err)
	}
	properties, err := identityv1.CredentialProperties(resolved)
	if err != nil {
		return "", fmt.Errorf("credentials for BlackDuck server %s: %w", server, err)
	}
	token := properties[identityv1.CredentialAPIToken]
	if token == "" {
		return "", missing(fmt.Errorf("the credentials have no %s", identityv1.CredentialAPIToken))
	}
	return token, nil
}

// describe writes the identity of a Black Duck server the way a configuration spells
// it.
func describe(identity ocmruntime.Identity) string {
	description := "{type: " + identityv1.BlackDuckVersionedType.String()
	for _, attribute := range [...]string{
		ocmruntime.IdentityAttributeScheme, ocmruntime.IdentityAttributeHostname,
		ocmruntime.IdentityAttributePort, ocmruntime.IdentityAttributePath,
	} {
		value, ok := identity[attribute]
		if !ok {
			continue
		}
		if attribute == ocmruntime.IdentityAttributePort {
			// A port is a string in a configuration.
			value = `"` + value + `"`
		}
		description += ", " + attribute + ": " + value
	}
	return description + "}"
}
