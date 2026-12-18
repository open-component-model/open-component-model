package setup_test

import (
	"context"
	"log/slog"
	"testing"

	"github.com/stretchr/testify/require"

	"ocm.software/open-component-model/bindings/go/cli/internal/plugin/builtin"
	filesystemv1alpha1 "ocm.software/open-component-model/bindings/go/configuration/filesystem/v1alpha1/spec"
	"ocm.software/open-component-model/bindings/go/credentials"
	credconfigruntime "ocm.software/open-component-model/bindings/go/credentials/spec/config/runtime"
	credv1 "ocm.software/open-component-model/bindings/go/credentials/spec/config/v1"
	gitcredsv1 "ocm.software/open-component-model/bindings/go/git/spec/credentials/v1"
	gpgcredsv1alpha1 "ocm.software/open-component-model/bindings/go/gpg/spec/credentials/v1alpha1"
	gpgidentityv1alpha1 "ocm.software/open-component-model/bindings/go/gpg/spec/identity/v1alpha1"
	helmcredsv1 "ocm.software/open-component-model/bindings/go/helm/spec/credentials/v1"
	helmidentityv1 "ocm.software/open-component-model/bindings/go/helm/spec/identity/v1"
	httpv1alpha1 "ocm.software/open-component-model/bindings/go/http/spec/config/v1alpha1"
	ocicredsv1 "ocm.software/open-component-model/bindings/go/oci/spec/credentials/v1"
	credidentityv1 "ocm.software/open-component-model/bindings/go/oci/spec/identity/v1"
	"ocm.software/open-component-model/bindings/go/plugin/manager"
	rsacredsv1 "ocm.software/open-component-model/bindings/go/rsa/spec/credentials/v1"
	rsaidentityv1 "ocm.software/open-component-model/bindings/go/rsa/spec/identity/v1"
	"ocm.software/open-component-model/bindings/go/runtime"
	tsacredsv1alpha1 "ocm.software/open-component-model/bindings/go/signing/tsa/spec/credentials/v1alpha1"
	tsaidentityv1alpha1 "ocm.software/open-component-model/bindings/go/signing/tsa/spec/identity/v1alpha1"
	oidctokenv1alpha1 "ocm.software/open-component-model/bindings/go/sigstore/spec/credentials/oidcidentitytoken/v1alpha1"
	trustedrootv1alpha1 "ocm.software/open-component-model/bindings/go/sigstore/spec/credentials/trustedroot/v1alpha1"
	sigstoresignerv1alpha1 "ocm.software/open-component-model/bindings/go/sigstore/spec/identity/signer/v1alpha1"
	sigstoreverifierv1alpha1 "ocm.software/open-component-model/bindings/go/sigstore/spec/identity/verifier/v1alpha1"
)

// TestCredentialTypeSchemePopulatedByBuiltinRegister verifies that calling builtin.Register
// populates the credential type scheme inside PluginManager.CredentialTypeRegistry with
// the typed consumer credential structs declared by each built-in binding
func TestCredentialTypeSchemePopulatedByBuiltinRegister(t *testing.T) {
	pm := manager.NewPluginManager(context.Background())
	require.NoError(t, builtin.Register(pm, &filesystemv1alpha1.Config{}, &httpv1alpha1.Config{}, nil, nil, slog.Default()))

	scheme := pm.CredentialTypeRegistry.GetCredentialTypeScheme()
	require.NotNil(t, scheme)

	tests := []struct {
		name          string
		versionedType runtime.Type
	}{
		{"GitHTTPSCredentials/v1", runtime.NewVersionedType(gitcredsv1.GitHTTPSCredentialsType, gitcredsv1.Version)},
		{"GitBearerCredentials/v1", runtime.NewVersionedType(gitcredsv1.GitBearerCredentialsType, gitcredsv1.Version)},
		{"GitSSHCredentials/v1", runtime.NewVersionedType(gitcredsv1.GitSSHCredentialsType, gitcredsv1.Version)},
		{"OCICredentials/v1", runtime.NewVersionedType(ocicredsv1.OCICredentialsType, ocicredsv1.Version)},
		{"HelmHTTPCredentials/v1", runtime.NewVersionedType(helmcredsv1.HelmHTTPCredentialsType, helmcredsv1.Version)},
		{"RSACredentials/v1", rsacredsv1.VersionedType},
		{"GPGCredentials/v1alpha1", runtime.NewVersionedType(gpgcredsv1alpha1.GPGCredentialsType, gpgcredsv1alpha1.Version)},
		{"OIDCIdentityToken/v1alpha1", oidctokenv1alpha1.VersionedType},
		{"TrustedRoot/v1alpha1", trustedrootv1alpha1.VersionedType},
		{"TSACredentials/v1alpha1", tsacredsv1alpha1.VersionedType},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			require.True(t, scheme.IsRegistered(tc.versionedType),
				"%s must be registered in the credential type scheme", tc.name)
		})
	}
}

// TestCredentialGraphResolvesTypedCredentials verifies that a credential graph built with
// PluginManager.CredentialRepositoryRegistry as the scheme provider resolves each built-in
// typed credential to its concrete Go type.
func TestCredentialGraphResolvesTypedCredentials(t *testing.T) {
	ctx := t.Context()

	pm := manager.NewPluginManager(ctx)
	require.NoError(t, builtin.Register(pm, &filesystemv1alpha1.Config{}, &httpv1alpha1.Config{}, nil, nil, slog.Default()))

	tests := []struct {
		name       string
		identity   runtime.Identity
		credential runtime.Typed
		assertType func(t *testing.T, resolved runtime.Typed)
	}{
		{
			name:       "GitHTTPSCredentials/v1",
			identity:   runtime.Identity{"type": "Git", "hostname": "git.example.com"},
			credential: &gitcredsv1.GitHTTPSCredentials{Type: runtime.NewVersionedType(gitcredsv1.GitHTTPSCredentialsType, gitcredsv1.Version), Username: "user", Password: "access-token"},
			assertType: func(t *testing.T, resolved runtime.Typed) {
				t.Helper()
				require.Equal(t, &gitcredsv1.GitHTTPSCredentials{Type: runtime.NewVersionedType(gitcredsv1.GitHTTPSCredentialsType, gitcredsv1.Version), Username: "user", Password: "access-token"}, resolved)
			},
		},
		{
			name:       "GitBearerCredentials/v1",
			identity:   runtime.Identity{"type": "Git", "hostname": "git.example.com"},
			credential: &gitcredsv1.GitBearerCredentials{Type: runtime.NewVersionedType(gitcredsv1.GitBearerCredentialsType, gitcredsv1.Version), Token: "access-token"},
			assertType: func(t *testing.T, resolved runtime.Typed) {
				t.Helper()
				require.Equal(t, &gitcredsv1.GitBearerCredentials{Type: runtime.NewVersionedType(gitcredsv1.GitBearerCredentialsType, gitcredsv1.Version), Token: "access-token"}, resolved)
			},
		},
		{
			name:       "GitSSHCredentials/v1",
			identity:   runtime.Identity{"type": "Git", "hostname": "git.example.com"},
			credential: &gitcredsv1.GitSSHCredentials{Type: runtime.NewVersionedType(gitcredsv1.GitSSHCredentialsType, gitcredsv1.Version), Username: "git", PrivateKey: "/keys/key", Passphrase: "key-passphrase"},
			assertType: func(t *testing.T, resolved runtime.Typed) {
				t.Helper()
				require.Equal(t, &gitcredsv1.GitSSHCredentials{Type: runtime.NewVersionedType(gitcredsv1.GitSSHCredentialsType, gitcredsv1.Version), Username: "git", PrivateKey: "/keys/key", Passphrase: "key-passphrase"}, resolved)
			},
		},
		{
			name: "OCICredentials/v1",
			identity: runtime.Identity{
				"type":     credidentityv1.Type.String(),
				"hostname": "ghcr.io",
			},
			credential: &ocicredsv1.OCICredentials{
				Type:     runtime.NewVersionedType(ocicredsv1.OCICredentialsType, ocicredsv1.Version),
				Username: "myuser",
				Password: "mypass",
			},
			assertType: func(t *testing.T, resolved runtime.Typed) {
				t.Helper()
				creds, ok := resolved.(*ocicredsv1.OCICredentials)
				require.True(t, ok, "expected *OCICredentials, got %T", resolved)
				require.Equal(t, "myuser", creds.Username)
				require.Equal(t, "mypass", creds.Password)
			},
		},
		{
			name: "HelmHTTPCredentials/v1",
			identity: runtime.Identity{
				"type":     helmidentityv1.VersionedType.String(),
				"hostname": "charts.example.com",
			},
			credential: &helmcredsv1.HelmHTTPCredentials{
				Type:     runtime.NewVersionedType(helmcredsv1.HelmHTTPCredentialsType, helmcredsv1.Version),
				Username: "helmuser",
				Password: "helmpass",
			},
			assertType: func(t *testing.T, resolved runtime.Typed) {
				t.Helper()
				creds, ok := resolved.(*helmcredsv1.HelmHTTPCredentials)
				require.True(t, ok, "expected *HelmHTTPCredentials, got %T", resolved)
				require.Equal(t, "helmuser", creds.Username)
			},
		},
		{
			name: "RSACredentials/v1",
			identity: runtime.Identity{
				"type":      rsaidentityv1.V1Alpha1Type.String(),
				"algorithm": "RSASSA-PSS",
				"signature": "default",
			},
			credential: &rsacredsv1.RSACredentials{
				Type:          rsacredsv1.VersionedType,
				PrivateKeyPEM: "placeholder",
				PublicKeyPEM:  "placeholder",
			},
			assertType: func(t *testing.T, resolved runtime.Typed) {
				t.Helper()
				creds, ok := resolved.(*rsacredsv1.RSACredentials)
				require.True(t, ok, "expected *RSACredentials, got %T", resolved)
				require.Equal(t, "placeholder", creds.PrivateKeyPEM)
			},
		},
		{
			name: "GPGCredentials/v1alpha1",
			identity: runtime.Identity{
				"type":      gpgidentityv1alpha1.V1Alpha1Type.String(),
				"signature": "default",
			},
			credential: &gpgcredsv1alpha1.GPGCredentials{
				Type:          runtime.NewVersionedType(gpgcredsv1alpha1.GPGCredentialsType, gpgcredsv1alpha1.Version),
				PrivateKeyPGP: "placeholder",
				PublicKeyPGP:  "placeholder",
			},
			assertType: func(t *testing.T, resolved runtime.Typed) {
				t.Helper()
				creds, ok := resolved.(*gpgcredsv1alpha1.GPGCredentials)
				require.True(t, ok, "expected *GPGCredentials, got %T", resolved)
				require.Equal(t, "placeholder", creds.PrivateKeyPGP)
			},
		},
		{
			name: "OIDCIdentityToken/v1alpha1",
			identity: runtime.Identity{
				"type": sigstoresignerv1alpha1.VersionedType.String(),
			},
			credential: &oidctokenv1alpha1.OIDCIdentityToken{
				Type:  oidctokenv1alpha1.VersionedType,
				Token: "placeholder-token",
			},
			assertType: func(t *testing.T, resolved runtime.Typed) {
				t.Helper()
				creds, ok := resolved.(*oidctokenv1alpha1.OIDCIdentityToken)
				require.True(t, ok, "expected *OIDCIdentityToken, got %T", resolved)
				require.Equal(t, "placeholder-token", creds.Token)
			},
		},
		{
			name: "TrustedRoot/v1alpha1",
			identity: runtime.Identity{
				"type": sigstoreverifierv1alpha1.VersionedType.String(),
			},
			credential: &trustedrootv1alpha1.TrustedRoot{
				Type:            trustedrootv1alpha1.VersionedType,
				TrustedRootJSON: "{}",
			},
			assertType: func(t *testing.T, resolved runtime.Typed) {
				t.Helper()
				creds, ok := resolved.(*trustedrootv1alpha1.TrustedRoot)
				require.True(t, ok, "expected *TrustedRoot, got %T", resolved)
				require.Equal(t, "{}", creds.TrustedRootJSON)
			},
		},
		{
			name: "TSACredentials/v1alpha1",
			identity: runtime.Identity{
				"type": tsaidentityv1alpha1.VersionedType.String(),
			},
			credential: &tsacredsv1alpha1.TSACredentials{
				Type:             tsacredsv1alpha1.VersionedType,
				RootCertsPEMFile: "/path/to/tsa-root.pem",
			},
			assertType: func(t *testing.T, resolved runtime.Typed) {
				t.Helper()
				creds, ok := resolved.(*tsacredsv1alpha1.TSACredentials)
				require.True(t, ok, "expected *TSACredentials, got %T", resolved)
				require.Equal(t, "/path/to/tsa-root.pem", creds.RootCertsPEMFile)
			},
		},
		{
			name: "Credentials/v1 falls back to DirectCredentials",
			identity: runtime.Identity{
				"type":     credidentityv1.Type.String(),
				"hostname": "legacy.example.com",
			},
			credential: &credv1.DirectCredentials{
				Type:       runtime.NewVersionedType("Credentials", "v1"),
				Properties: map[string]string{"username": "legacyuser", "password": "legacypass"},
			},
			assertType: func(t *testing.T, resolved runtime.Typed) {
				t.Helper()
				creds, ok := resolved.(*credv1.DirectCredentials)
				require.True(t, ok, "expected *DirectCredentials, got %T", resolved)
				require.Equal(t, "legacyuser", creds.Properties["username"])
			},
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			cfg := &credconfigruntime.Config{
				Consumers: []credconfigruntime.Consumer{
					{Identities: []runtime.Identity{tc.identity}, Credentials: []runtime.Typed{tc.credential}},
				},
			}

			graph, err := credentials.ToGraph(ctx, cfg, credentials.Options{
				CredentialTypeSchemeProvider: pm.CredentialTypeRegistry,
				ConsumerIdentityTypeScheme:   pm.CredentialTypeRegistry.GetConsumerIdentityTypeScheme(),
			})
			require.NoError(t, err)

			resolved, err := graph.Resolve(ctx, tc.identity)
			require.NoError(t, err)
			require.NotNil(t, resolved)

			tc.assertType(t, resolved)
		})
	}
}

// TestCredentialGraphResolvesConsumerIdentitySpellings verifies that builtin.Register
// populates ConsumerIdentityTypeScheme for every built-in consumer identity so that
// versioned, unversioned, and aliased consumer identity types in user configs all match
// the lookup identities emitted by the corresponding producers.
func TestCredentialGraphResolvesConsumerIdentitySpellings(t *testing.T) {
	ctx := t.Context()

	pm := manager.NewPluginManager(ctx)
	require.NoError(t, builtin.Register(pm, &filesystemv1alpha1.Config{}, &httpv1alpha1.Config{}, nil, nil, slog.Default()))

	tests := []struct {
		name           string
		configuredType string
		lookupType     string
		attrs          map[string]string
	}{
		{
			name:           "HelmChartRepository/v1 matches HelmChartRepository lookup",
			configuredType: "HelmChartRepository/v1",
			lookupType:     "HelmChartRepository",
			attrs:          map[string]string{"hostname": "charts.example.com", "path": "stable"},
		},
		{
			name:           "HelmChartRepository matches HelmChartRepository lookup",
			configuredType: "HelmChartRepository",
			lookupType:     "HelmChartRepository",
			attrs:          map[string]string{"hostname": "charts.example.com", "path": "stable"},
		},
		{
			name:           "OCIRegistry/v1 matches OCIRegistry lookup",
			configuredType: "OCIRegistry/v1",
			lookupType:     "OCIRegistry",
			attrs:          map[string]string{"hostname": "ghcr.io"},
		},
		{
			name:           "HTTP/v1 matches Wget lookup",
			configuredType: "HTTP/v1",
			lookupType:     "Wget",
			attrs:          map[string]string{"hostname": "downloads.example.com"},
		},
		{
			name:           "Wget/v1 matches Wget lookup",
			configuredType: "Wget/v1",
			lookupType:     "Wget",
			attrs:          map[string]string{"hostname": "downloads.example.com"},
		},
		{
			name:           "S3/v1 matches S3 lookup",
			configuredType: "S3/v1",
			lookupType:     "S3",
			attrs:          map[string]string{"bucket": "my-bucket"},
		},
		{
			name:           "Git/v1 matches Git lookup",
			configuredType: "Git/v1",
			lookupType:     "Git",
			attrs:          map[string]string{"hostname": "git.example.com"},
		},
		{
			name:           "TSA/v1alpha1 matches TSA lookup",
			configuredType: "TSA/v1alpha1",
			lookupType:     "TSA",
			attrs:          map[string]string{"hostname": "tsa.example.com"},
		},
		{
			name:           "RSA/v1 matches RSA/v1alpha1 lookup",
			configuredType: "RSA/v1",
			lookupType:     "RSA/v1alpha1",
			attrs:          map[string]string{"algorithm": "RSASSA-PSS", "signature": "default"},
		},
		{
			name:           "RSA matches RSA/v1alpha1 lookup",
			configuredType: "RSA",
			lookupType:     "RSA/v1alpha1",
			attrs:          map[string]string{"algorithm": "RSASSA-PSS", "signature": "default"},
		},
		{
			name:           "GPG matches GPG/v1alpha1 lookup",
			configuredType: "GPG",
			lookupType:     "GPG/v1alpha1",
			attrs:          map[string]string{"signature": "default"},
		},
		{
			name:           "GPG/v1alpha1 matches GPG/v1alpha1 lookup",
			configuredType: "GPG/v1alpha1",
			lookupType:     "GPG/v1alpha1",
			attrs:          map[string]string{"signature": "default"},
		},
		{
			name:           "Notation matches Notation/v1 lookup",
			configuredType: "Notation",
			lookupType:     "Notation/v1",
			attrs:          map[string]string{"signature": "default"},
		},
		{
			name:           "SigstoreSigner matches SigstoreSigner/v1alpha1 lookup",
			configuredType: "SigstoreSigner",
			lookupType:     "SigstoreSigner/v1alpha1",
			attrs:          map[string]string{"signature": "default"},
		},
		{
			name:           "SigstoreVerifier matches SigstoreVerifier/v1alpha1 lookup",
			configuredType: "SigstoreVerifier",
			lookupType:     "SigstoreVerifier/v1alpha1",
			attrs:          map[string]string{"signature": "default"},
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			configuredID := runtime.Identity{runtime.IdentityAttributeType: tc.configuredType}
			lookupID := runtime.Identity{runtime.IdentityAttributeType: tc.lookupType}
			for k, v := range tc.attrs {
				configuredID[k] = v
				lookupID[k] = v
			}

			cfg := &credconfigruntime.Config{
				Consumers: []credconfigruntime.Consumer{{
					Identities: []runtime.Identity{configuredID},
					Credentials: []runtime.Typed{&credv1.DirectCredentials{
						Type:       runtime.NewVersionedType(credv1.CredentialsType, credv1.Version),
						Properties: map[string]string{"username": "test-user"},
					}},
				}},
			}

			graph, err := credentials.ToGraph(ctx, cfg, credentials.Options{
				CredentialTypeSchemeProvider: pm.CredentialTypeRegistry,
				ConsumerIdentityTypeScheme:   pm.CredentialTypeRegistry.GetConsumerIdentityTypeScheme(),
			})
			require.NoError(t, err)

			resolved, err := graph.Resolve(ctx, lookupID)
			require.NoError(t, err)
			dc, ok := resolved.(*credv1.DirectCredentials)
			require.True(t, ok, "expected *DirectCredentials, got %T", resolved)
			require.Equal(t, "test-user", dc.Properties["username"])
		})
	}
}
