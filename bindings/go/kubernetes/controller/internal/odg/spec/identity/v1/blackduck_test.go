package v1_test

import (
	"testing"

	"github.com/stretchr/testify/require"

	"ocm.software/open-component-model/bindings/go/credentials"
	identityv1 "ocm.software/open-component-model/bindings/go/kubernetes/controller/internal/odg/spec/identity/v1"
	"ocm.software/open-component-model/bindings/go/runtime"
)

func TestBlackDuckIdentityIsRegistered(t *testing.T) {
	scheme := runtime.NewScheme()
	identityv1.MustRegisterIdentityType(scheme)
	for _, typ := range []runtime.Type{identityv1.BlackDuckVersionedType, identityv1.BlackDuckType} {
		canonical, ok := scheme.ResolveCanonicalType(typ)
		require.True(t, ok, "%s is registered", typ)
		require.Equal(t, identityv1.BlackDuckVersionedType, canonical, "%s resolves to the versioned type", typ)
		object, err := scheme.NewObject(typ)
		require.NoError(t, err)
		require.IsType(t, &identityv1.BlackDuckIdentity{}, object)
	}
	require.True(t, identityv1.Provider{}.GetConsumerIdentityTypeScheme().IsRegistered(identityv1.BlackDuckVersionedType))
}

func TestBlackDuckIdentity(t *testing.T) {
	tests := []struct {
		name, url string
		want      runtime.Identity
		wantErr   string
	}{
		{
			name: "a server at the root of its host",
			url:  "https://blackduck.example.com",
			want: runtime.Identity{"type": "BlackDuck", "scheme": "https", "hostname": "blackduck.example.com"},
		},
		{
			name: "a server with a port and below a path",
			url:  "https://tools.example.com:8443/blackduck",
			want: runtime.Identity{"type": "BlackDuck", "scheme": "https", "hostname": "tools.example.com", "port": "8443", "path": "blackduck"},
		},
		{name: "no host", url: "https://", wantErr: "the URL has no host"},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			identity, err := identityv1.BlackDuck(tc.url)
			if tc.wantErr != "" {
				require.ErrorContains(t, err, tc.wantErr)
				return
			}
			require.NoError(t, err)
			require.Equal(t, tc.want, identity)
		})
	}
}

// TestBlackDuckResolution pins how the scanner finds its API token: by the host of the
// server, whether the configuration spells the type with or without version, names
// the default port or leaves scheme and port out.
func TestBlackDuckResolution(t *testing.T) {
	resolver := graph(t, true, `
type: generic.config.ocm.software/v1
configurations:
  - type: credentials.config.ocm.software/v1
    consumers:
      - identity: {type: BlackDuck/v1, hostname: blackduck.example.com}
        credentials:
          - type: Credentials/v1
            properties: {apiToken: of-the-first}
      - identity: {type: BlackDuck, scheme: https, hostname: tools.example.com, port: "8443", path: blackduck}
        credentials:
          - type: Credentials/v1
            properties: {apiToken: of-the-second}
`)
	resolve := func(t *testing.T, url string) (string, error) {
		t.Helper()
		identity, err := identityv1.BlackDuck(url)
		require.NoError(t, err)
		resolved, err := resolver.Resolve(t.Context(), identity)
		if err != nil {
			return "", err
		}
		properties, err := identityv1.CredentialProperties(resolved)
		require.NoError(t, err)
		return properties[identityv1.CredentialAPIToken], nil
	}

	for url, want := range map[string]string{
		"https://blackduck.example.com":            "of-the-first",
		"https://blackduck.example.com:443":        "of-the-first",
		"https://tools.example.com:8443/blackduck": "of-the-second",
	} {
		token, err := resolve(t, url)
		require.NoError(t, err, url)
		require.Equal(t, want, token, url)
	}

	for _, url := range []string{"https://elsewhere.example.com", "https://tools.example.com:8443/other"} {
		_, err := resolve(t, url)
		require.ErrorIs(t, err, credentials.ErrNotFound, url)
	}
}
