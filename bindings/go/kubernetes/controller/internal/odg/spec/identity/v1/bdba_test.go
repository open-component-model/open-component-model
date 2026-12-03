package v1_test

import (
	"testing"

	"github.com/stretchr/testify/require"

	"ocm.software/open-component-model/bindings/go/credentials"
	identityv1 "ocm.software/open-component-model/bindings/go/kubernetes/controller/internal/odg/spec/identity/v1"
	"ocm.software/open-component-model/bindings/go/runtime"
)

func TestBDBAIdentityIsRegistered(t *testing.T) {
	scheme := runtime.NewScheme()
	identityv1.MustRegisterIdentityType(scheme)
	for _, typ := range []runtime.Type{identityv1.BDBAVersionedType, identityv1.BDBAType} {
		canonical, ok := scheme.ResolveCanonicalType(typ)
		require.True(t, ok, "%s is registered", typ)
		require.Equal(t, identityv1.BDBAVersionedType, canonical, "%s resolves to the versioned type", typ)
		object, err := scheme.NewObject(typ)
		require.NoError(t, err)
		require.IsType(t, &identityv1.BDBAIdentity{}, object)
	}
	require.True(t, identityv1.Provider{}.GetConsumerIdentityTypeScheme().IsRegistered(identityv1.BDBAVersionedType))
}

func TestBDBAIdentity(t *testing.T) {
	tests := []struct {
		name, url string
		want      runtime.Identity
		wantErr   string
	}{
		{
			name: "a server at the root of its host",
			url:  "https://bdba.example.com",
			want: runtime.Identity{"type": "BDBA", "scheme": "https", "hostname": "bdba.example.com"},
		},
		{
			name: "a server with a port and below a path",
			url:  "https://tools.example.com:8443/bdba",
			want: runtime.Identity{"type": "BDBA", "scheme": "https", "hostname": "tools.example.com", "port": "8443", "path": "bdba"},
		},
		{name: "no host", url: "https://", wantErr: "the URL has no host"},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			identity, err := identityv1.BDBA(tc.url)
			if tc.wantErr != "" {
				require.ErrorContains(t, err, tc.wantErr)
				return
			}
			require.NoError(t, err)
			require.Equal(t, tc.want, identity)
		})
	}
}

// TestBDBAResolution pins how the scanner finds its API token: by the host of the
// server, whether the configuration spells the type with or without version, names the
// default port or leaves scheme and port out; and that the token of a Black Duck server
// on the same host is not the token of BDBA.
func TestBDBAResolution(t *testing.T) {
	resolver := graph(t, true, `
type: generic.config.ocm.software/v1
configurations:
  - type: credentials.config.ocm.software/v1
    consumers:
      - identity: {type: BDBA/v1, hostname: bdba.example.com}
        credentials:
          - type: Credentials/v1
            properties: {apiToken: of-the-first}
      - identity: {type: BDBA, scheme: https, hostname: tools.example.com, port: "8443", path: bdba}
        credentials:
          - type: Credentials/v1
            properties: {apiToken: of-the-second}
      - identity: {type: BlackDuck/v1, hostname: shared.example.com}
        credentials:
          - type: Credentials/v1
            properties: {apiToken: of-black-duck}
`)
	resolve := func(t *testing.T, url string) (string, error) {
		t.Helper()
		identity, err := identityv1.BDBA(url)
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
		"https://bdba.example.com":            "of-the-first",
		"https://bdba.example.com:443":        "of-the-first",
		"https://tools.example.com:8443/bdba": "of-the-second",
	} {
		token, err := resolve(t, url)
		require.NoError(t, err, url)
		require.Equal(t, want, token, url)
	}

	for _, url := range []string{"https://elsewhere.example.com", "https://tools.example.com:8443/other", "https://shared.example.com"} {
		_, err := resolve(t, url)
		require.ErrorIs(t, err, credentials.ErrNotFound, url)
	}
}
