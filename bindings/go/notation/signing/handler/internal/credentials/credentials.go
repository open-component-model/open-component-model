// Package credentials loads Notation signing/verification key and trust
// material from typed NotationCredentials, honoring the inline-over-file
// precedence used across OCM credential types. PEM parsing is shared with the
// RSA handler via signing/pem.
package credentials

import (
	"crypto"
	"crypto/x509"
	"fmt"

	notationcredsv1 "ocm.software/open-component-model/bindings/go/notation/spec/credentials/v1"
	signingpem "ocm.software/open-component-model/bindings/go/signing/pem"
)

// PrivateKeyFromCredentials parses the signing private key (PKCS#8, PKCS#1 or
// SEC1 EC) from credentials. Returns (nil, nil) when no key material is
// configured.
func PrivateKeyFromCredentials(creds *notationcredsv1.NotationCredentials) (crypto.PrivateKey, error) {
	if creds == nil {
		return nil, nil
	}
	b, err := signingpem.Load(creds.PrivateKeyPEM, creds.PrivateKeyPEMFile)
	if err != nil {
		return nil, fmt.Errorf("failed loading private key PEM: %w", err)
	}
	if len(b) == 0 {
		return nil, nil
	}
	return signingpem.ParsePrivateKeyPEM(b)
}

// CertificateChainFromCredentials parses the signer certificate chain (leaf
// first, then intermediates and the self-signed root) from credentials.
// Returns (nil, nil) when no chain is configured.
func CertificateChainFromCredentials(creds *notationcredsv1.NotationCredentials) ([]*x509.Certificate, error) {
	if creds == nil {
		return nil, nil
	}
	b, err := signingpem.Load(creds.CertificateChainPEM, creds.CertificateChainPEMFile)
	if err != nil {
		return nil, fmt.Errorf("failed loading certificate chain PEM: %w", err)
	}
	if len(b) == 0 {
		return nil, nil
	}
	return signingpem.ParseCertificateChain(b)
}

// TrustedCACertificatesFromCredentials parses the verifier trust anchors from
// credentials. Returns (nil, nil) when no CA material is configured.
func TrustedCACertificatesFromCredentials(creds *notationcredsv1.NotationCredentials) ([]*x509.Certificate, error) {
	if creds == nil {
		return nil, nil
	}
	b, err := signingpem.Load(creds.TrustedCACertificatesPEM, creds.TrustedCACertificatesPEMFile)
	if err != nil {
		return nil, fmt.Errorf("failed loading trusted CA certificates PEM: %w", err)
	}
	if len(b) == 0 {
		return nil, nil
	}
	return signingpem.ParseCertificateChain(b)
}
