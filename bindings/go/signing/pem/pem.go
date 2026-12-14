// Package pem contains low-level PEM and X.509 helpers shared by the signing
// handlers. Functions here are intentionally small and dependency-free.
package pem

import (
	"crypto"
	"crypto/ecdsa"
	"crypto/ed25519"
	"crypto/rsa"
	"crypto/x509"
	"encoding/pem"
	"fmt"
	"os"
)

// PEM block types used across helpers.
const (
	CertificatePEMBlockType = "CERTIFICATE"
	pemPKCS1PrivateKey      = "RSA PRIVATE KEY"
	pemPKCS8PrivateKey      = "PRIVATE KEY"
	pemSEC1PrivateKey       = "EC PRIVATE KEY"
	pemPKIXPublicKey        = "PUBLIC KEY"
	pemPKCS1PublicKey       = "RSA PUBLIC KEY"
)

// Load returns the PEM material a credential configures, preferring inline
// content over a file path, and nil when neither is set.
func Load(inline, file string) ([]byte, error) {
	if inline != "" {
		return []byte(inline), nil
	}
	if file != "" {
		return os.ReadFile(file)
	}
	return nil, nil
}

// ParsePrivateKeyPEM scans concatenated PEM data and returns the first private
// key found, supporting PKCS#8 ("PRIVATE KEY"), PKCS#1 ("RSA PRIVATE KEY") and
// SEC1 ("EC PRIVATE KEY") containers. Unlike [ParseRSAPrivateKeyPEM] it keeps
// non-RSA keys and reports why parsing failed.
func ParsePrivateKeyPEM(pemBytes []byte) (crypto.PrivateKey, error) {
	for len(pemBytes) > 0 {
		block, rest := pem.Decode(pemBytes)
		if block == nil {
			break
		}
		switch block.Type {
		case pemPKCS8PrivateKey:
			if k, err := x509.ParsePKCS8PrivateKey(block.Bytes); err == nil {
				switch k.(type) {
				case *rsa.PrivateKey, *ecdsa.PrivateKey, ed25519.PrivateKey:
					return k, nil
				}
			}
		case pemPKCS1PrivateKey:
			if k, err := x509.ParsePKCS1PrivateKey(block.Bytes); err == nil {
				return k, nil
			}
		case pemSEC1PrivateKey:
			if k, err := x509.ParseECPrivateKey(block.Bytes); err == nil {
				return k, nil
			}
		}
		pemBytes = rest
	}
	return nil, fmt.Errorf("no supported private key PEM block found (want %q, %q, or %q)",
		pemPKCS8PrivateKey, pemPKCS1PrivateKey, pemSEC1PrivateKey)
}

// ParseRSAPrivateKeyPEM scans concatenated PEM data and returns the first RSA
// private key found. It supports PKCS#1 ("RSA PRIVATE KEY") and PKCS#8
// ("PRIVATE KEY") containers. It returns nil if no RSA key can be parsed.
func ParseRSAPrivateKeyPEM(pemBytes []byte) *rsa.PrivateKey {
	for len(pemBytes) > 0 {
		block, rest := pem.Decode(pemBytes)
		if block == nil {
			break
		}
		switch block.Type {
		case pemPKCS1PrivateKey:
			if k, err := x509.ParsePKCS1PrivateKey(block.Bytes); err == nil {
				return k
			}
		case pemPKCS8PrivateKey:
			if anyKey, err := x509.ParsePKCS8PrivateKey(block.Bytes); err == nil {
				if k, ok := anyKey.(*rsa.PrivateKey); ok {
					return k
				}
			}
		}
		pemBytes = rest
	}
	return nil
}

// RSAPublicKeyPEM holds a parsed RSA public key and optionally the original
// X.509 certificate it came from or the private key that it was derived from.
type RSAPublicKeyPEM struct {
	PublicKey      *rsa.PublicKey
	UnderlyingCert *x509.Certificate
}

func (pem *RSAPublicKeyPEM) GetOptionalUnderlyingCert() *x509.Certificate {
	if pem == nil {
		return nil
	}
	return pem.UnderlyingCert
}

// ParseRSAPublicKeyPEM scans concatenated PEM data and returns RSAPublicKeyPEM
// if one can be parsed. It supports PKCS#1 ("RSA PUBLIC KEY") and PKIX ("PUBLIC KEY")
// containers as well as X.509 certificates.
//
// If none can be parsed it returns (nil).
func ParseRSAPublicKeyPEM(pemBytes []byte) *RSAPublicKeyPEM {
	for len(pemBytes) > 0 {
		block, rest := pem.Decode(pemBytes)
		if block == nil {
			// No more PEM blocks.
			return nil
		}
		switch block.Type {
		case pemPKIXPublicKey:
			if k, err := x509.ParsePKIXPublicKey(block.Bytes); err == nil {
				if pk, ok := k.(*rsa.PublicKey); ok {
					return &RSAPublicKeyPEM{
						PublicKey: pk,
					}
				}
			}
		case pemPKCS1PublicKey:
			if pk, err := x509.ParsePKCS1PublicKey(block.Bytes); err == nil {
				return &RSAPublicKeyPEM{
					PublicKey: pk,
				}
			}
		case CertificatePEMBlockType:
			if cert, err := x509.ParseCertificate(block.Bytes); err == nil {
				if pk, ok := cert.PublicKey.(*rsa.PublicKey); ok {
					return &RSAPublicKeyPEM{
						PublicKey:      pk,
						UnderlyingCert: cert,
					}
				}
			}
		}
		pemBytes = rest
	}
	return nil
}

// ParseCertificateChain parses one or more consecutive CERTIFICATE PEM blocks
// and returns them in order. If a non-CERTIFICATE block is encountered before
// any certificate is parsed, or if no certificates are found, an error is
// returned.
func ParseCertificateChain(data []byte) ([]*x509.Certificate, error) {
	var chain []*x509.Certificate

	for len(data) > 0 {
		block, rest := pem.Decode(data)
		if block == nil {
			break
		}
		if block.Type != CertificatePEMBlockType {
			if len(chain) == 0 {
				return nil, fmt.Errorf("unexpected pem block type for certificate: %q", block.Type)
			}
			// Stop at first non-certificate after having parsed at least one.
			break
		}
		cert, err := x509.ParseCertificate(block.Bytes)
		if err != nil {
			return nil, err
		}
		chain = append(chain, cert)
		data = rest
	}

	if len(chain) == 0 {
		return nil, fmt.Errorf("invalid certificate format (expected %q PEM block)", CertificatePEMBlockType)
	}
	return chain, nil
}
