package test

import (
	"context"
	"crypto"
	"crypto/rand"
	"crypto/rsa"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/asn1"
	"encoding/hex"
	"encoding/pem"
	"fmt"
	"math/big"
	"time"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	"github.com/digitorus/timestamp"

	"ocm.software/open-component-model/bindings/go/descriptor/normalisation/json/v4alpha1"
	descruntime "ocm.software/open-component-model/bindings/go/descriptor/runtime"
	"ocm.software/open-component-model/bindings/go/plugin/manager"
	signingv1alpha1 "ocm.software/open-component-model/bindings/go/rsa/signing/v1alpha1"
	rsacredentialsv1 "ocm.software/open-component-model/bindings/go/rsa/spec/credentials/v1"
	"ocm.software/open-component-model/bindings/go/signing/tsa"
)

// NewCertificate returns a self-signed CA certificate valid between notBefore and notAfter. With timestamping
// it carries the critical id-kp-timeStamping extended key usage that a TSA certificate needs.
func NewCertificate(cn string, notBefore, notAfter time.Time, timestamping bool) (*rsa.PrivateKey, *x509.Certificate, error) {
	key, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		return nil, nil, fmt.Errorf("generating key: %w", err)
	}
	serial, err := rand.Int(rand.Reader, new(big.Int).Lsh(big.NewInt(1), 128))
	if err != nil {
		return nil, nil, fmt.Errorf("generating serial: %w", err)
	}
	tmpl := &x509.Certificate{
		SerialNumber:          serial,
		Subject:               pkix.Name{CommonName: cn},
		NotBefore:             notBefore,
		NotAfter:              notAfter,
		KeyUsage:              x509.KeyUsageDigitalSignature | x509.KeyUsageCertSign,
		BasicConstraintsValid: true,
		IsCA:                  true,
	}
	if timestamping {
		eku, err := asn1.Marshal([]asn1.ObjectIdentifier{{1, 3, 6, 1, 5, 5, 7, 3, 8}})
		if err != nil {
			return nil, nil, fmt.Errorf("encoding extended key usage: %w", err)
		}
		tmpl.ExtraExtensions = []pkix.Extension{{Id: asn1.ObjectIdentifier{2, 5, 29, 37}, Critical: true, Value: eku}}
	}
	der, err := x509.CreateCertificate(rand.Reader, tmpl, tmpl, &key.PublicKey, key)
	if err != nil {
		return nil, nil, fmt.Errorf("creating certificate: %w", err)
	}
	cert, err := x509.ParseCertificate(der)
	if err != nil {
		return nil, nil, fmt.Errorf("parsing certificate: %w", err)
	}
	return key, cert, nil
}

// NewTimestampResponse returns a granted DER RFC 3161 response for ts, signed by cert. A TSA must echo the
// request's nonce in ts.
func NewTimestampResponse(cert *x509.Certificate, key *rsa.PrivateKey, ts timestamp.Timestamp) ([]byte, error) {
	ts.Policy = asn1.ObjectIdentifier{1, 3, 6, 1, 4, 1, 0}
	resp, err := ts.CreateResponseWithOpts(cert, key, crypto.SHA256)
	if err != nil {
		return nil, fmt.Errorf("creating timestamp response: %w", err)
	}
	return resp, nil
}

// NewTimestampToken returns a DER timestamp token over imprint that attests genTime and embeds cert.
func NewTimestampToken(cert *x509.Certificate, key *rsa.PrivateKey, hash crypto.Hash, imprint []byte, genTime time.Time) ([]byte, error) {
	resp, err := NewTimestampResponse(cert, key, timestamp.Timestamp{
		HashAlgorithm:     hash,
		HashedMessage:     imprint,
		Time:              genTime,
		AddTSACertificate: true,
	})
	if err != nil {
		return nil, err
	}
	ts, err := timestamp.ParseResponse(resp)
	if err != nil {
		return nil, fmt.Errorf("parsing timestamp response: %w", err)
	}
	return ts.RawToken, nil
}

// CertificatePEM returns cert PEM-encoded.
func CertificatePEM(cert *x509.Certificate) string {
	return string(pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: cert.Raw}))
}

// PrivateKeyPEM returns key PEM-encoded in PKCS#1.
func PrivateKeyPEM(key *rsa.PrivateKey) string {
	return string(pem.EncodeToMemory(&pem.Block{Type: "RSA PRIVATE KEY", Bytes: x509.MarshalPKCS1PrivateKey(key)}))
}

// ExpiredSignature is an RSA/PEM signature whose certificate expired a day ago, with a TSA timestamp attesting
// a time two days ago, when the certificate was still valid.
type ExpiredSignature struct {
	Signature descruntime.Signature
	// SignerCertPEM is the expired signing certificate, the verifier's trust anchor.
	SignerCertPEM string
	// TSARootPEM is the certificate of the TSA that issued the timestamp.
	TSARootPEM string
}

// SignWithExpiredCertificate signs the normalised descriptor through the RSA handler with PEM encoding and an
// expired certificate, then attaches a timestamp from a test TSA.
func SignWithExpiredCertificate(ctx context.Context, signatureName string, normalised []byte, pm *manager.PluginManager) ExpiredSignature {
	GinkgoHelper()

	now := time.Now()
	signerKey, signerCert, err := NewCertificate("expired signer", now.Add(-72*time.Hour), now.Add(-24*time.Hour), false)
	Expect(err).ToNot(HaveOccurred())
	tsaKey, tsaCert, err := NewCertificate("test TSA", now.Add(-96*time.Hour), now.Add(time.Hour), true)
	Expect(err).ToNot(HaveOccurred())

	cfg := &signingv1alpha1.Config{
		SignatureAlgorithm:      signingv1alpha1.AlgorithmRSASSAPSS,
		SignatureEncodingPolicy: signingv1alpha1.SignatureEncodingPolicyPEM,
	}
	handler, err := pm.SigningRegistry.GetPlugin(ctx, cfg)
	Expect(err).ToNot(HaveOccurred())

	h := crypto.SHA256.New()
	_, err = h.Write(normalised)
	Expect(err).ToNot(HaveOccurred())
	digest := descruntime.Digest{
		HashAlgorithm:          crypto.SHA256.String(),
		NormalisationAlgorithm: v4alpha1.Algorithm,
		Value:                  hex.EncodeToString(h.Sum(nil)),
	}

	info, err := handler.Sign(ctx, digest, cfg, &rsacredentialsv1.RSACredentials{
		Type:          rsacredentialsv1.VersionedType,
		PublicKeyPEM:  CertificatePEM(signerCert),
		PrivateKeyPEM: PrivateKeyPEM(signerKey),
	})
	Expect(err).ToNot(HaveOccurred())

	hash, imprint, err := tsa.SignatureImprint(digest.HashAlgorithm, []byte(info.Value))
	Expect(err).ToNot(HaveOccurred())
	token, err := NewTimestampToken(tsaCert, tsaKey, hash, imprint, now.Add(-48*time.Hour).UTC().Truncate(time.Second))
	Expect(err).ToNot(HaveOccurred())

	return ExpiredSignature{
		Signature: descruntime.Signature{
			Name:      signatureName,
			Digest:    digest,
			Signature: info,
			Timestamp: &descruntime.TimestampSpec{Value: string(tsa.ToPEM(token))},
		},
		SignerCertPEM: CertificatePEM(signerCert),
		TSARootPEM:    CertificatePEM(tsaCert),
	}
}
