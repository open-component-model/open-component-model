package v1_test

import (
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	genericv1 "ocm.software/open-component-model/bindings/go/configuration/generic/v1/spec"
	"ocm.software/open-component-model/bindings/go/credentials"
	credentialsruntime "ocm.software/open-component-model/bindings/go/credentials/spec/config/runtime"
	credentialsv1 "ocm.software/open-component-model/bindings/go/credentials/spec/config/v1"
	identityv1 "ocm.software/open-component-model/bindings/go/kubernetes/controller/internal/odg/spec/identity/v1"
	"ocm.software/open-component-model/bindings/go/plugin/manager"
	"ocm.software/open-component-model/bindings/go/runtime"
)

func TestMustRegisterIdentityType(t *testing.T) {
	scheme := runtime.NewScheme()
	identityv1.MustRegisterIdentityType(scheme)

	tests := []struct {
		versioned, unversioned runtime.Type
		want                   runtime.Typed
	}{
		{identityv1.PostgreSQLVersionedType, identityv1.PostgreSQLType, &identityv1.PostgreSQLIdentity{}},
		{identityv1.OIDCClientVersionedType, identityv1.OIDCClientType, &identityv1.OIDCClientIdentity{}},
		{identityv1.ODGVersionedType, identityv1.ODGType, &identityv1.ODGIdentity{}},
	}
	for _, tc := range tests {
		t.Run(tc.versioned.String(), func(t *testing.T) {
			for _, typ := range []runtime.Type{tc.versioned, tc.unversioned} {
				require.True(t, scheme.IsRegistered(typ), "%s is registered", typ)
				canonical, ok := scheme.ResolveCanonicalType(typ)
				require.True(t, ok)
				assert.Equal(t, tc.versioned, canonical, "%s resolves to the versioned type", typ)
				object, err := scheme.NewObject(typ)
				require.NoError(t, err)
				assert.IsType(t, tc.want, object)
			}
		})
	}
}

func TestProvider(t *testing.T) {
	provider := identityv1.Provider{}
	require.NotNil(t, provider.GetCredentialTypeScheme(), "the registry needs a scheme, also an empty one")
	require.True(t, provider.GetConsumerIdentityTypeScheme().IsRegistered(identityv1.PostgreSQLType))
	require.True(t, provider.GetConsumerIdentityTypeScheme().IsRegistered(identityv1.OIDCClientVersionedType))
	require.True(t, provider.GetConsumerIdentityTypeScheme().IsRegistered(identityv1.ODGVersionedType))
}

func TestIdentities(t *testing.T) {
	t.Run("a database", func(t *testing.T) {
		require.Equal(t, runtime.Identity{
			"type": "PostgreSQL", "hostname": "odg-postgres", "port": "5432", "path": "odg",
		}, identityv1.PostgreSQL("odg-postgres", 5432, "odg"))
	})

	t.Run("an OIDC client", func(t *testing.T) {
		identity, err := identityv1.OIDCClient("https://idp.example.org:8443/realms/corp", "odg")
		require.NoError(t, err)
		require.Equal(t, runtime.Identity{
			"type": "OIDCClient", "scheme": "https", "hostname": "idp.example.org", "port": "8443", "path": "realms/corp", "clientID": "odg",
		}, identity)

		identity, err = identityv1.OIDCClient("https://idp.example.org", "odg")
		require.NoError(t, err)
		require.Equal(t, runtime.Identity{"type": "OIDCClient", "scheme": "https", "hostname": "idp.example.org", "clientID": "odg"}, identity)

		_, err = identityv1.OIDCClient("https://", "odg")
		require.ErrorContains(t, err, "the URL has no host")
	})

	t.Run("the service an API client talks to", func(t *testing.T) {
		identity, err := identityv1.ODG("http://ocm-k8s-toolkit-odg:80/api/v2")
		require.NoError(t, err)
		require.Equal(t, runtime.Identity{"type": "ODG", "scheme": "http", "hostname": "ocm-k8s-toolkit-odg", "port": "80"}, identity,
			"the path of the endpoint is no part of the identity")

		_, err = identityv1.ODG("")
		require.ErrorContains(t, err, "the URL has no host")
	})
}

func TestCredentialProperties(t *testing.T) {
	properties, err := identityv1.CredentialProperties(&credentialsv1.DirectCredentials{Properties: map[string]string{"clientSecret": "value"}})
	require.NoError(t, err)
	require.Equal(t, map[string]string{identityv1.CredentialClientSecret: "value"}, properties)

	_, err = identityv1.CredentialProperties(&runtime.Raw{})
	require.ErrorContains(t, err, "unsupported credentials of type *runtime.Raw: configure credentials of type Credentials/v1")
}

// graph builds the credential graph of a configuration the way a process does, with
// or without the identity types of this package registered.
func graph(t *testing.T, registered bool, config string) credentials.Resolver {
	t.Helper()
	var generic genericv1.Config
	require.NoError(t, genericv1.Scheme.Decode(strings.NewReader(config), &generic))
	credentialConfig, err := credentialsruntime.LookupCredentialConfig(&generic)
	require.NoError(t, err)

	plugins := manager.NewPluginManager(t.Context())
	if registered {
		require.NoError(t, plugins.CredentialTypeRegistry.RegisterInternalCredentialTypeSchemeProvider(identityv1.Provider{}))
	}
	resolver, err := credentials.ToGraph(t.Context(), credentialConfig, credentials.Options{
		RepositoryPluginProvider:       plugins.CredentialRepositoryRegistry,
		CredentialRepositoryTypeScheme: plugins.CredentialRepositoryRegistry.RepositoryScheme(),
		CredentialTypeSchemeProvider:   plugins.CredentialTypeRegistry,
		ConsumerIdentityTypeScheme:     plugins.CredentialTypeRegistry.GetConsumerIdentityTypeScheme(),
	})
	require.NoError(t, err)
	return resolver
}

// TestResolution pins how the identities of this package find their credentials: a
// configured identity may be spelled with or without version, lookups use the
// unversioned type, and host name, port and path all take part in matching.
func TestResolution(t *testing.T) {
	const config = `
type: generic.config.ocm.software/v1
configurations:
  - type: credentials.config.ocm.software/v1
    consumers:
      - identity: {type: PostgreSQL/v1, hostname: odg-postgres, port: "5432", path: odg}
        credentials:
          - type: Credentials/v1
            properties: {username: service, note: versioned}
      - identity: {type: PostgreSQL, hostname: other-postgres, port: "5432"}
        credentials:
          - type: Credentials/v1
            properties: {username: other, note: unversioned and without path}
      - identity: {type: OIDCClient/v1, hostname: idp.example.org, path: realms/corp, clientID: odg}
        credentials:
          - type: Credentials/v1
            properties: {clientSecret: of-odg}
      - identity: {type: ODG/v1, hostname: ocm-k8s-toolkit-odg, port: "80"}
        credentials:
          - type: Credentials/v1
            properties: {bearerTokenFile: /var/run/secrets/tokens/odg}
`
	resolver := graph(t, true, config)
	resolve := func(t *testing.T, identity runtime.Identity) (map[string]string, error) {
		t.Helper()
		resolved, err := resolver.Resolve(t.Context(), identity)
		if err != nil {
			return nil, err
		}
		return identityv1.CredentialProperties(resolved)
	}

	t.Run("a database login, configured with the versioned type", func(t *testing.T) {
		properties, err := resolve(t, identityv1.PostgreSQL("odg-postgres", 5432, "odg"))
		require.NoError(t, err)
		require.Equal(t, "service", properties[identityv1.CredentialUsername])
	})

	t.Run("a database login, configured with the unversioned type and for every database of the server", func(t *testing.T) {
		properties, err := resolve(t, identityv1.PostgreSQL("other-postgres", 5432, "anything"))
		require.NoError(t, err)
		require.Equal(t, "other", properties[identityv1.CredentialUsername])
	})

	t.Run("another database, another port and another host have no login", func(t *testing.T) {
		for _, identity := range []runtime.Identity{
			identityv1.PostgreSQL("odg-postgres", 5432, "legacy"),
			identityv1.PostgreSQL("odg-postgres", 5433, "odg"),
			identityv1.PostgreSQL("elsewhere", 5432, "odg"),
		} {
			_, err := resolve(t, identity)
			require.ErrorIs(t, err, credentials.ErrNotFound, "%s", identity)
		}
	})

	t.Run("a client secret, configured without scheme and port", func(t *testing.T) {
		identity, err := identityv1.OIDCClient("https://idp.example.org/realms/corp", "odg")
		require.NoError(t, err)
		properties, err := resolve(t, identity)
		require.NoError(t, err)
		require.Equal(t, "of-odg", properties[identityv1.CredentialClientSecret])

		other, err := identityv1.OIDCClient("https://idp.example.org/realms/corp", "another-client")
		require.NoError(t, err)
		_, err = resolve(t, other)
		require.ErrorIs(t, err, credentials.ErrNotFound, "the client id is part of the identity")
	})

	t.Run("the token of an API client, for an endpoint that names the default port or leaves it out", func(t *testing.T) {
		for _, endpoint := range []string{"http://ocm-k8s-toolkit-odg:80", "http://ocm-k8s-toolkit-odg"} {
			identity, err := identityv1.ODG(endpoint)
			require.NoError(t, err)
			properties, err := resolve(t, identity)
			require.NoError(t, err, endpoint)
			require.Equal(t, "/var/run/secrets/tokens/odg", properties[identityv1.CredentialBearerTokenFile])
		}
	})

	t.Run("without the provider registered, only the exact spelling of the configuration is found", func(t *testing.T) {
		unregistered := graph(t, false, config)
		_, err := unregistered.Resolve(t.Context(), identityv1.PostgreSQL("odg-postgres", 5432, "odg"))
		require.ErrorIs(t, err, credentials.ErrNotFound, "which is why a process registers the provider before it builds its graph")
	})
}
