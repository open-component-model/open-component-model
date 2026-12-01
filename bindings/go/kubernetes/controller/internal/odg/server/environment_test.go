package server_test

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/require"

	"ocm.software/open-component-model/bindings/go/credentials"
	credentialsv1 "ocm.software/open-component-model/bindings/go/credentials/spec/config/v1"
	"ocm.software/open-component-model/bindings/go/kubernetes/controller/internal/odg/server"
	odgv1alpha1 "ocm.software/open-component-model/bindings/go/kubernetes/controller/internal/odg/spec/config/v1alpha1"
	identityv1 "ocm.software/open-component-model/bindings/go/kubernetes/controller/internal/odg/spec/identity/v1"
	ocmruntime "ocm.software/open-component-model/bindings/go/runtime"
)

func TestConfigTypes(t *testing.T) {
	var names []string
	for _, typ := range server.ConfigTypes() {
		names = append(names, typ.String())
	}
	require.ElementsMatch(t, []string{
		"odg.config.ocm.software/v1alpha1", "odg.config.ocm.software",
		"scan.config.ocm.software/v1alpha1", "scan.config.ocm.software",
		"triage.config.ocm.software/v1alpha1", "triage.config.ocm.software",
		"telemetry.config.ocm.software/v1alpha1", "telemetry.config.ocm.software",
		"credentials.config.ocm.software/v1", "credentials.config.ocm.software",
		"http.config.ocm.software/v1alpha1", "http.config.ocm.software",
		"resolvers.config.ocm.software/v1alpha1", "resolvers.config.ocm.software",
		"versioning.config.ocm.software/v1alpha1", "versioning.config.ocm.software",
		"filesystem.config.ocm.software/v1alpha1", "filesystem.config.ocm.software",
		"oci.cache.config.ocm.software/v1alpha1", "oci.cache.config.ocm.software",
	}, names)
}

func TestLoadConfig(t *testing.T) {
	write := func(t *testing.T, document string) string {
		t.Helper()
		path := filepath.Join(t.TempDir(), "config.yaml")
		require.NoError(t, os.WriteFile(path, []byte(document), 0o600))
		return path
	}
	first := write(t, "type: generic.config.ocm.software/v1\nconfigurations:\n"+
		"  - type: odg.config.ocm.software/v1alpha1\n    roles: [scheduler]\n    database: {host: first, name: odg}\n")
	second := write(t, "type: generic.config.ocm.software/v1\nconfigurations:\n"+
		"  - type: odg.config.ocm.software\n    database: {host: second}\n  - type: scan.config.ocm.software/v1alpha1\n")

	cfg, err := server.LoadConfig(first, second)
	require.NoError(t, err)
	require.Len(t, cfg.Configurations, 3)
	odg, err := odgv1alpha1.LookupConfig(cfg)
	require.NoError(t, err)
	require.Equal(t, "second", odg.Database.Host, "entries of later files win")
	require.Equal(t, "odg", odg.Database.Name)

	t.Run("a type the service does not read is refused by name", func(t *testing.T) {
		// A configuration of the scanner processes, which a service does not read.
		_, err := server.LoadConfig(first, write(t, "type: generic.config.ocm.software/v1\nconfigurations:\n  - type: trivy.scanner.config.ocm.software/v1alpha1\n"))
		require.ErrorContains(t, err, "trivy.scanner.config.ocm.software/v1alpha1")
	})

	t.Run("a file that is not there", func(t *testing.T) {
		_, err := server.LoadConfig(filepath.Join(t.TempDir(), "missing.yaml"))
		require.Error(t, err)
	})
}

// resolver is a credential graph that answers every identity the same way.
type resolver struct {
	credentials ocmruntime.Typed
	err         error
	asked       []ocmruntime.Identity
}

func (r *resolver) Resolve(_ context.Context, identity ocmruntime.Identity) (ocmruntime.Typed, error) {
	r.asked = append(r.asked, identity)
	return r.credentials, r.err
}

func TestDatabaseLogin(t *testing.T) {
	login := func(r *resolver) (string, string, error) {
		return server.DatabaseLogin(t.Context(), r, "odg-postgres", 5432, "odg")
	}
	// Values are made up from the names of the tests: no literal looks like a secret.
	properties := func(pairs ...string) *credentialsv1.DirectCredentials {
		direct := &credentialsv1.DirectCredentials{Properties: map[string]string{}}
		for i := 0; i+1 < len(pairs); i += 2 {
			direct.Properties[pairs[i]] = pairs[i+1]
		}
		return direct
	}

	t.Run("the login is what the credential graph has for the identity of the database", func(t *testing.T) {
		graph := &resolver{credentials: properties(identityv1.CredentialUsername, "service", identityv1.CredentialPassword, t.Name())}
		user, password, err := login(graph)
		require.NoError(t, err)
		require.Equal(t, "service", user)
		require.Equal(t, t.Name(), password)
		require.Equal(t, []ocmruntime.Identity{{"type": "PostgreSQL", "hostname": "odg-postgres", "port": "5432", "path": "odg"}}, graph.asked,
			"it is asked once, with the unversioned type")
	})

	t.Run("without credentials the error names the identity to configure", func(t *testing.T) {
		_, _, err := login(&resolver{err: errors.Join(credentials.ErrNotFound, errors.New("nothing matches"))})
		require.ErrorIs(t, err, credentials.ErrNotFound)
		require.ErrorContains(t, err, `no credentials for PostgreSQL database "odg" on odg-postgres:5432`)
		require.ErrorContains(t, err, `{type: PostgreSQL/v1, hostname: odg-postgres, port: "5432", path: odg}`)
		require.ErrorContains(t, err, "properties username and password")
	})

	t.Run("credentials without a user are no login", func(t *testing.T) {
		_, _, err := login(&resolver{credentials: properties(identityv1.CredentialPassword, t.Name())})
		require.ErrorContains(t, err, "no credentials for PostgreSQL")
		require.ErrorContains(t, err, "the credentials have no username")
		require.NotContains(t, err.Error(), t.Name(), "a secret is never part of an error")
	})

	t.Run("a login without password is passed on: the database decides", func(t *testing.T) {
		user, password, err := login(&resolver{credentials: properties(identityv1.CredentialUsername, "peer")})
		require.NoError(t, err)
		require.Equal(t, "peer", user)
		require.Empty(t, password)
	})

	t.Run("credentials of another type are refused", func(t *testing.T) {
		_, _, err := login(&resolver{credentials: &ocmruntime.Raw{}})
		require.ErrorContains(t, err, "unsupported credentials of type *runtime.Raw")
	})

	t.Run("a graph that fails is not the same as no credentials", func(t *testing.T) {
		_, _, err := login(&resolver{err: errors.New("the credential plugin crashed")})
		require.ErrorContains(t, err, "resolving the credentials for PostgreSQL database")
		require.NotContains(t, err.Error(), "no credentials for PostgreSQL")
	})
}

func TestProposedTriagePolicy(t *testing.T) {
	builtIn, err := server.ProposedTriagePolicy(nil)
	require.NoError(t, err)
	require.Len(t, builtIn.Hash, 64, "without a triage.config the built-in policy is proposed")
}
