package resolution

import (
	"context"
	"crypto"
	"crypto/sha256"
	"crypto/x509"
	"encoding/asn1"
	"encoding/hex"
	"encoding/json/v2"
	"encoding/pem"
	"errors"
	"log/slog"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	genericv1 "ocm.software/open-component-model/bindings/go/configuration/generic/v1/spec"
	"ocm.software/open-component-model/bindings/go/credentials"
	descriptor "ocm.software/open-component-model/bindings/go/descriptor/runtime"
	"ocm.software/open-component-model/bindings/go/kubernetes/controller/internal/setup"
	"ocm.software/open-component-model/bindings/go/kubernetes/controller/internal/test"
	"ocm.software/open-component-model/bindings/go/kubernetes/controller/internal/verification"
	rsahandler "ocm.software/open-component-model/bindings/go/rsa/signing/handler"
	rsasigningv1alpha1 "ocm.software/open-component-model/bindings/go/rsa/signing/v1alpha1"
	rsacredentialsv1 "ocm.software/open-component-model/bindings/go/rsa/spec/credentials/v1"
	"ocm.software/open-component-model/bindings/go/runtime"
	"ocm.software/open-component-model/bindings/go/signing"
	"ocm.software/open-component-model/bindings/go/signing/tsa"
)

// verificationConfig returns an OCM configuration trusting signerCert for the
// "default" RSASSA-PSS signature and, when tsaCreds is set, a TSA/v1alpha1 entry
// with these credentials.
func verificationConfig(t *testing.T, signerCert *x509.Certificate, tsaCreds map[string]any) *genericv1.Config {
	t.Helper()
	r := require.New(t)
	consumers := []any{map[string]any{
		"identity":    map[string]any{"type": "RSA/v1alpha1", "algorithm": "RSASSA-PSS", "signature": "default"},
		"credentials": []any{map[string]any{"type": "RSACredentials/v1", "publicKeyPEM": test.CertificatePEM(signerCert)}},
	}}
	if tsaCreds != nil {
		consumers = append(consumers, map[string]any{
			"identity":    map[string]any{"type": "TSA/v1alpha1"},
			"credentials": []any{tsaCreds},
		})
	}
	raw, err := json.Marshal(map[string]any{
		"type": "generic.config.ocm.software/v1",
		"configurations": []any{map[string]any{
			"type":      "credentials.config.ocm.software",
			"consumers": consumers,
		}},
	})
	r.NoError(err)
	cfg := &genericv1.Config{}
	r.NoError(json.Unmarshal(raw, cfg))
	return cfg
}

// TestGetComponentVersion_TSATimestamp verifies a PEM signature whose signing
// certificate has expired but was valid at the time a TSA attested.
func TestGetComponentVersion_TSATimestamp(t *testing.T) {
	r := require.New(t)
	now := time.Now()
	signedAt := now.Add(-48 * time.Hour).UTC().Truncate(time.Second)

	signerKey, signerCert, err := test.NewCertificate("expired signer", now.Add(-72*time.Hour), now.Add(-24*time.Hour), false)
	r.NoError(err)
	tsaKey, tsaCert, err := test.NewCertificate("test TSA", now.Add(-96*time.Hour), now.Add(time.Hour), true)
	r.NoError(err)
	_, otherTSACert, err := test.NewCertificate("other TSA", now.Add(-96*time.Hour), now.Add(time.Hour), true)
	r.NoError(err)

	desc := &descriptor.Descriptor{
		Component: descriptor.Component{
			ComponentMeta: descriptor.ComponentMeta{
				ObjectMeta: descriptor.ObjectMeta{Name: "ocm.software/tsa", Version: "1.0.0"},
			},
			Provider: descriptor.Provider{Name: "ocm.software"},
		},
	}
	digest, err := signing.GenerateDigest(t.Context(), desc, slog.New(slog.DiscardHandler), signing.LegacyNormalisationAlgo, crypto.SHA256.String())
	r.NoError(err)

	verifier := &rsasigningv1alpha1.Config{
		SignatureAlgorithm:      rsasigningv1alpha1.AlgorithmRSASSAPSS,
		SignatureEncodingPolicy: rsasigningv1alpha1.SignatureEncodingPolicyPEM,
	}
	_, err = rsasigningv1alpha1.Scheme.DefaultType(verifier)
	r.NoError(err)
	signer, err := rsahandler.New(rsasigningv1alpha1.Scheme, false)
	r.NoError(err)
	info, err := signer.Sign(t.Context(), *digest, verifier, &rsacredentialsv1.RSACredentials{
		Type:          rsacredentialsv1.VersionedType,
		PublicKeyPEM:  test.CertificatePEM(signerCert),
		PrivateKeyPEM: test.PrivateKeyPEM(signerKey),
	})
	r.NoError(err)

	hash, signatureImprint, err := tsa.SignatureImprint(digest.HashAlgorithm, []byte(info.Value))
	r.NoError(err)
	token, err := test.NewTimestampToken(tsaCert, tsaKey, hash, signatureImprint, signedAt)
	r.NoError(err)
	current := string(tsa.ToPEM(token))
	descriptorDigest, err := hex.DecodeString(digest.Value)
	r.NoError(err)
	legacyToken, err := test.NewTimestampToken(tsaCert, tsaKey, hash, descriptorDigest, signedAt)
	r.NoError(err)
	// The OCM v1 CLI stores the bare SignedData over the descriptor digest.
	var contentInfo struct {
		ContentType asn1.ObjectIdentifier
		Content     asn1.RawValue `asn1:"explicit,tag:0"`
	}
	_, err = asn1.Unmarshal(legacyToken, &contentInfo)
	r.NoError(err)
	legacy := string(pem.EncodeToMemory(&pem.Block{Type: "TIMESTAMP INFO", Bytes: contentInfo.Content.Bytes}))

	inlineRoots := func(cert *x509.Certificate) map[string]any {
		return map[string]any{"type": "TSACredentials/v1alpha1", "rootCertsPEM": test.CertificatePEM(cert)}
	}
	// A readable file with the right root: rejecting it proves the path is never read.
	rootFile := filepath.Join(t.TempDir(), "tsa-root.pem")
	r.NoError(os.WriteFile(rootFile, []byte(test.CertificatePEM(tsaCert)), 0o600))

	tests := []struct {
		name      string
		timestamp string
		tsaCreds  map[string]any
		wantErr   string
	}{
		{name: "expired certificate without timestamp", tsaCreds: inlineRoots(tsaCert), wantErr: "certificate has expired"},
		{name: "timestamp without TSA roots proves no signing time", timestamp: current, wantErr: "certificate has expired"},
		{name: "trusted timestamp validates the expired certificate", timestamp: current, tsaCreds: inlineRoots(tsaCert)},
		{name: "timestamp from an untrusted TSA", timestamp: current, tsaCreds: inlineRoots(otherTSACert), wantErr: "timestamp verification failed"},
		{name: "legacy OCM timestamp is not trusted", timestamp: legacy, tsaCreds: inlineRoots(tsaCert), wantErr: "certificate has expired"},
		{
			name:      "TSA roots from a file are rejected",
			timestamp: current,
			tsaCreds:  map[string]any{"type": "TSACredentials/v1alpha1", "rootCertsPEMFile": rootFile},
			wantErr:   "rootCertsPEMFile is not supported by the controller",
		},
		{
			name:      "TSA roots from a file in direct credentials are rejected",
			timestamp: current,
			tsaCreds:  map[string]any{"type": "Credentials/v1", "properties": map[string]any{"root_certs_pem_file": rootFile}},
			wantErr:   "rootCertsPEMFile is not supported by the controller",
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			r := require.New(t)
			cfg := verificationConfig(t, signerCert, tc.tsaCreds)
			pm, err := setup.NewPluginManager(t.Context(), cfg, slog.New(slog.DiscardHandler))
			r.NoError(err)
			graph, err := setup.NewCredentialGraph(t.Context(), cfg, setup.CredentialGraphOptions{PluginManager: pm})
			r.NoError(err)

			signed := *desc
			signed.Signatures = []descriptor.Signature{{Name: "default", Digest: *digest, Signature: info}}
			if tc.timestamp != "" {
				signed.Signatures[0].Timestamp = &descriptor.TimestampSpec{Value: tc.timestamp}
			}

			got, err := getComponentVersion(t.Context(), resolveOptions{
				component:       desc.Component.Name,
				version:         desc.Component.Version,
				repository:      &fakeRepository{desc: &signed},
				verifications:   []verification.Verification{{Signature: "default", Verifier: verifier}},
				credentialGraph: graph,
				signingRegistry: pm.SigningRegistry,
			})
			if tc.wantErr != "" {
				r.ErrorContains(err, tc.wantErr)
				return
			}
			r.NoError(err)
			r.Equal(&signed, got)
		})
	}
}

// recordingResolver records every resolved identity and answers with err.
type recordingResolver struct {
	identities *[]runtime.Identity
	err        error
}

func (r recordingResolver) Resolve(_ context.Context, id runtime.Identity) (runtime.Typed, error) {
	*r.identities = append(*r.identities, id)
	return nil, r.err
}

// TestVerifyTimestamp covers which TSA identities are looked up and how lookup failures surface.
func TestVerifyTimestamp(t *testing.T) {
	r := require.New(t)
	tsaKey, tsaCert, err := test.NewCertificate("test TSA", time.Now().Add(-time.Hour), time.Now().Add(time.Hour), true)
	r.NoError(err)
	value := "deadbeef"
	imprint := sha256.Sum256([]byte(value))
	token, err := test.NewTimestampToken(tsaCert, tsaKey, crypto.SHA256, imprint[:], time.Now().UTC().Truncate(time.Second))
	r.NoError(err)
	timestamped := descriptor.Signature{
		Name:      "default",
		Digest:    descriptor.Digest{HashAlgorithm: crypto.SHA256.String()},
		Signature: descriptor.SignatureInfo{Value: value},
		Timestamp: &descriptor.TimestampSpec{Value: string(tsa.ToPEM(token))},
	}
	failure := errors.New("credential plugin crashed")

	tests := []struct {
		name          string
		signature     descriptor.Signature
		labelValue    string
		noGraph       bool
		resolveErr    error
		wantHostnames []string
		wantErrIs     error
	}{
		{name: "no timestamp", signature: descriptor.Signature{Name: "default"}},
		{name: "URL-specific identity first, then generic", signature: timestamped, labelValue: `"https://tsa.example/ts"`, wantHostnames: []string{"tsa.example", ""}},
		{name: "generic identity without label", signature: timestamped, wantHostnames: []string{""}},
		{name: "unparsable URL falls back to generic", signature: timestamped, labelValue: `"://invalid"`, wantHostnames: []string{""}},
		{name: "structural check only without credential graph", signature: timestamped, noGraph: true},
		{name: "resolution failure is surfaced", signature: timestamped, resolveErr: failure, wantHostnames: []string{""}, wantErrIs: failure},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			r := require.New(t)
			desc := &descriptor.Descriptor{}
			if tc.labelValue != "" {
				desc.Component.Labels = []descriptor.Label{{Name: tsa.TSAURLLabelPrefix + tc.signature.Name, Value: []byte(tc.labelValue)}}
			}
			var identities []runtime.Identity
			var graph credentials.Resolver
			if !tc.noGraph {
				resolveErr := tc.resolveErr
				if resolveErr == nil {
					resolveErr = credentials.ErrNotFound
				}
				graph = recordingResolver{identities: &identities, err: resolveErr}
			}

			_, trusted, err := verifyTimestamp(t.Context(), desc, tc.signature, graph)

			hostnames := make([]string, 0, len(identities))
			for _, id := range identities {
				hostnames = append(hostnames, id["hostname"])
			}
			if tc.wantErrIs != nil {
				r.ErrorIs(err, tc.wantErrIs)
			} else {
				r.NoError(err)
			}
			r.False(trusted)
			if tc.wantHostnames == nil {
				r.Empty(hostnames)
			} else {
				r.Equal(tc.wantHostnames, hostnames)
			}
		})
	}
}
