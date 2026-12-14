package conformance

import (
	"crypto/x509"
	"crypto/x509/pkix"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/require"
)

const (
	ocmv1SignerComponentName = "ocm.software/ocmv1-compat-signer-identity"
	ocmv1SignerName          = "release-signer"
	ocmv1OtherSignerName     = "release-other"
)

// Test_Integration_OCMv1SignerIdentity covers how OCM v1 binds a certificate
// signature to its signer. Without --issuer, OCM v1 expects the subject of the
// signing certificate to match the signature name, so a certificate of another
// signer under the same root CA is rejected even after its signature is renamed
// to the expected name, which anyone with write access to the repository can
// do. OCM v2 must accept and reject the same v1 signatures.
func Test_Integration_OCMv1SignerIdentity(t *testing.T) {
	v1Config := newCompatibilityConfig(t)
	v1Binary := os.Getenv("OCM_V1_BIN")
	dir := t.TempDir()

	rootKey, root := issueCompatCertificate(t, nil, nil, pkix.Name{CommonName: "compat-signer-root"}, true)
	signerKey, signer := issueCompatCertificate(t, root, rootKey, pkix.Name{CommonName: ocmv1SignerName, Organization: []string{"Acme"}}, false)
	otherKey, other := issueCompatCertificate(t, root, rootKey, pkix.Name{CommonName: ocmv1OtherSignerName, Organization: []string{"Acme"}}, false)

	rootPath := filepath.Join(dir, "root.pem")
	writeCompatPEM(t, rootPath, "CERTIFICATE", root.Raw)
	signerKeyPath := filepath.Join(dir, "signer.key")
	writeCompatPEM(t, signerKeyPath, "RSA PRIVATE KEY", x509.MarshalPKCS1PrivateKey(signerKey))
	signerPath := filepath.Join(dir, "signer.pem")
	writeCompatPEM(t, signerPath, "CERTIFICATE", signer.Raw)
	otherKeyPath := filepath.Join(dir, "other.key")
	writeCompatPEM(t, otherKeyPath, "RSA PRIVATE KEY", x509.MarshalPKCS1PrivateKey(otherKey))
	otherPath := filepath.Join(dir, "other.pem")
	writeCompatPEM(t, otherPath, "CERTIFICATE", other.Raw)

	t.Run("certificate chain of the named signer", func(t *testing.T) {
		ctfPath := prepareOCMv1SignerCTF(t, v1Config)
		v1Reference := ctfPath + "//" + ocmv1SignerComponentName + ":" + ocmv1Version
		runCompatibilityTool(t, v1Binary, "--config", v1Config, "sign", "cv", "--signature", ocmv1SignerName,
			"--private-key", signerKeyPath, "--public-key", signerPath, "--ca-cert", rootPath, v1Reference)
		// Positive control: the same rewrite as below, keeping the name, must not
		// break the signature for either version.
		renameOCMv1Signature(t, ctfPath, ocmv1SignerName, ocmv1SignerName)

		runCompatibilityTool(t, v1Binary, "--config", v1Config, "verify", "cv", "--signature", ocmv1SignerName,
			"--ca-cert", rootPath, v1Reference)
		runOCMv2Command(t, signerIdentityConfig(t, rootPath, ""), "verify", "cv", "--signature", ocmv1SignerName, "ctf::"+v1Reference)
	})

	t.Run("certificate chain of another signer renamed to the expected name", func(t *testing.T) {
		r := require.New(t)
		ctfPath := prepareOCMv1SignerCTF(t, v1Config)
		v1Reference := ctfPath + "//" + ocmv1SignerComponentName + ":" + ocmv1Version
		runCompatibilityTool(t, v1Binary, "--config", v1Config, "sign", "cv", "--signature", ocmv1OtherSignerName,
			"--private-key", otherKeyPath, "--public-key", otherPath, "--ca-cert", rootPath, v1Reference)
		renameOCMv1Signature(t, ctfPath, ocmv1OtherSignerName, ocmv1SignerName)

		output, err := runCompatibilityCommand(t, v1Binary, "--config", v1Config, "verify", "cv", "--signature", ocmv1SignerName,
			"--ca-cert", rootPath, v1Reference)
		r.Error(err, "OCM v1 must reject the renamed signature: %s", output)
		r.Contains(string(output), "issuer mismatch")

		v2Reference := "ctf::" + v1Reference
		output, err = runCompatibilityCommand(t, os.Getenv("OCM_V2_BIN"), "verify", "cv", "--signature", ocmv1SignerName, v2Reference,
			"--config", signerIdentityConfig(t, rootPath, ""), "--loglevel", "error")
		r.Error(err, "OCM v2 must reject the renamed signature: %s", output)
		r.Contains(string(output), fmt.Sprintf("does not match the signature name %q", ocmv1SignerName))

		// certificateSubject replaces the signature name as the expected signer,
		// matching OCM v1's --issuer (in OCM v1, --issuer cannot be combined
		// with --signature).
		runCompatibilityTool(t, v1Binary, "--config", v1Config, "verify", "cv",
			"--issuer", "CN="+ocmv1OtherSignerName, "--ca-cert", rootPath, v1Reference)
		runOCMv2Command(t, signerIdentityConfig(t, rootPath, "certificateSubject: CN="+ocmv1OtherSignerName),
			"verify", "cv", "--signature", ocmv1SignerName, v2Reference)

		// Partial DN matching: O=Acme matches both certs under this root.
		runCompatibilityTool(t, v1Binary, "--config", v1Config, "verify", "cv",
			"--issuer", "O=Acme", "--ca-cert", rootPath, v1Reference)
		runOCMv2Command(t, signerIdentityConfig(t, rootPath, "certificateSubject: O=Acme"),
			"verify", "cv", "--signature", ocmv1SignerName, v2Reference)

		// Mismatching --issuer / certificateSubject is rejected by both.
		output, err = runCompatibilityCommand(t, v1Binary, "--config", v1Config, "verify", "cv",
			"--issuer", "CN="+ocmv1SignerName, "--ca-cert", rootPath, v1Reference)
		r.Error(err, "OCM v1 must reject mismatching --issuer: %s", output)
		r.Contains(string(output), "issuer mismatch")

		output, err = runCompatibilityCommand(t, os.Getenv("OCM_V2_BIN"), "verify", "cv", "--signature", ocmv1SignerName, v2Reference,
			"--config", signerIdentityConfig(t, rootPath, "certificateSubject: CN="+ocmv1SignerName), "--loglevel", "error")
		r.Error(err, "OCM v2 must reject mismatching certificateSubject: %s", output)
		r.Contains(string(output), fmt.Sprintf("does not match certificateSubject %q", "CN="+ocmv1SignerName))
	})

	t.Run("plain signature verified with the signer certificate", func(t *testing.T) {
		r := require.New(t)
		ctfPath := prepareOCMv1SignerCTF(t, v1Config)
		v1Reference := ctfPath + "//" + ocmv1SignerComponentName + ":" + ocmv1Version
		runCompatibilityTool(t, v1Binary, "--config", v1Config, "sign", "cv", "--signature", ocmv1SignerName,
			"--private-key", signerKeyPath, v1Reference)

		runCompatibilityTool(t, v1Binary, "--config", v1Config, "verify", "cv", "--signature", ocmv1SignerName,
			"--public-key", signerPath, "--ca-cert", rootPath, v1Reference)
		v2Reference := "ctf::" + v1Reference
		runOCMv2Command(t, signerIdentityConfig(t, signerPath, ""), "verify", "cv", "--signature", ocmv1SignerName, v2Reference)

		// Matching keys.config.ocm.software issuers / certificateSubject succeeds
		// against the signer certificate (in OCM v1, combining --signature with
		// --issuer fails with "issuer already set", so issuers come from config).
		runCompatibilityTool(t, v1Binary, "--config", ocmv1KeysIssuerConfig(t, signerPath, "commonName: "+ocmv1SignerName),
			"verify", "cv", "--signature", ocmv1SignerName, "--ca-cert", rootPath, v1Reference)
		runOCMv2Command(t, signerIdentityConfig(t, signerPath, "certificateSubject: CN="+ocmv1SignerName),
			"verify", "cv", "--signature", ocmv1SignerName, v2Reference)

		// Mismatching issuers / certificateSubject fails against the signer certificate.
		output, err := runCompatibilityCommand(t, v1Binary, "--config", ocmv1KeysIssuerConfig(t, signerPath, "commonName: "+ocmv1OtherSignerName),
			"verify", "cv", "--signature", ocmv1SignerName, "--ca-cert", rootPath, v1Reference)
		r.Error(err, "OCM v1 must check issuers against the signer certificate: %s", output)
		r.Contains(string(output), "public key not valid: issuer")

		output, err = runCompatibilityCommand(t, os.Getenv("OCM_V2_BIN"), "verify", "cv", "--signature", ocmv1SignerName, v2Reference,
			"--config", signerIdentityConfig(t, signerPath, "certificateSubject: CN="+ocmv1OtherSignerName), "--loglevel", "error")
		r.Error(err, "OCM v2 must check certificateSubject against the certificate from the credentials: %s", output)
		r.Contains(string(output), fmt.Sprintf("does not match certificateSubject %q", "CN="+ocmv1OtherSignerName))
	})
}

// ocmv1KeysIssuerConfig returns an OCM v1 keys.config.ocm.software file with a
// public key and expected issuer fields for ocmv1SignerName.
func ocmv1KeysIssuerConfig(t *testing.T, publicKeyPath, issuerFields string) string {
	t.Helper()
	config := fmt.Sprintf(`type: generic.config.ocm.software/v1
configurations:
- type: keys.config.ocm.software
  publicKeys:
    %[1]s:
      path: %[2]q
  issuers:
    %[1]s:
      %[3]s
`, ocmv1SignerName, publicKeyPath, issuerFields)
	path := filepath.Join(t.TempDir(), "v1-keys.yaml")
	require.NoError(t, os.WriteFile(path, []byte(config), 0o600))
	return path
}

// prepareOCMv1SignerCTF builds an unsigned component version with OCM v1.
func prepareOCMv1SignerCTF(t *testing.T, v1Config string) string {
	t.Helper()
	r := require.New(t)
	dir := t.TempDir()

	constructor := fmt.Sprintf(`name: %s
version: %s
provider:
  name: ocm.software
resources:
  - name: text
    version: %s
    type: plainText
    relation: local
    input:
      type: utf8
      text: OCM v1 signer identity fixture
`, ocmv1SignerComponentName, ocmv1Version, ocmv1Version)
	constructorPath := filepath.Join(dir, "constructor.yaml")
	r.NoError(os.WriteFile(constructorPath, []byte(constructor), 0o600))

	ctfPath := filepath.Join(dir, "ctf")
	runCompatibilityTool(t, os.Getenv("OCM_V1_BIN"), "--config", v1Config, "add", "cv", "--create", "--file", ctfPath, constructorPath)

	return ctfPath
}

// signerIdentityConfig returns an OCM v2 config whose RSA credentials for the
// signature hold publicKeyPath, with an optional verifier field.
func signerIdentityConfig(t *testing.T, publicKeyPath, verifierField string) string {
	t.Helper()
	config := fmt.Sprintf(`type: generic.config.ocm.software/v1
configurations:
- type: credentials.config.ocm.software
  consumers:
  - identity:
      type: RSA/v1alpha1
      algorithm: RSASSA-PKCS1-V1_5
      signature: %s
    credentials:
    - type: Credentials/v1
      properties:
        public_key_pem_file: %q
`, ocmv1SignerName, publicKeyPath)
	if verifierField != "" {
		config += fmt.Sprintf(`- type: signing.config.ocm.software/v1alpha1
  verifier:
    type: RSASigningConfiguration/v1alpha1
    %s
`, verifierField)
	}
	path := filepath.Join(t.TempDir(), "ocmconfig.yaml")
	require.NoError(t, os.WriteFile(path, []byte(config), 0o600))

	return path
}

// runCompatibilityCommand runs binary and returns its output and error, for
// commands that are expected to fail.
func runCompatibilityCommand(t *testing.T, binary string, arguments ...string) ([]byte, error) {
	t.Helper()
	return exec.CommandContext(t.Context(), binary, arguments...).CombinedOutput()
}

// renameOCMv1Signature renames a signature in an OCM v1 CTF.
func renameOCMv1Signature(t *testing.T, ctfPath, from, to string) {
	t.Helper()
	r := require.New(t)
	rewriteCompatDescriptor(t, ctfPath, ocmv1Version, func(document map[string]any, rawYAML []byte) {
		signatures, ok := document["signatures"].([]any)
		r.True(ok, "descriptor has no signatures: %s", rawYAML)
		renamed := false
		for _, item := range signatures {
			signature, ok := item.(map[string]any)
			r.True(ok, "signature is not an object: %s", rawYAML)
			if signature["name"] == from {
				signature["name"] = to
				renamed = true
			}
		}
		r.True(renamed, "no signature %q in %s", from, rawYAML)
	})
}
