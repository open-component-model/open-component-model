// Package handler implements RSA signing and verification for OCM.
// It supports both RSASSA-PSS and RSASSA-PKCS1-v1_5, and two encodings:
//  1. Plain: hex signature bytes without certificates.
//  2. PEM: a SIGNATURE PEM block with an embedded X.509 chain.
//
// For PEM verification, the leaf public key is taken from the chain after
// the chain validates against a trust anchor provided via credentials or,
// only when certificateSubject or certificateSubjectRegexp is set, against
// the system roots.
package handler

import (
	"context"
	"crypto"
	"crypto/rsa"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/hex"
	"errors"
	"fmt"
	"log/slog"
	"regexp"
	"strings"
	"time"

	descruntime "ocm.software/open-component-model/bindings/go/descriptor/runtime"
	rsacredentials "ocm.software/open-component-model/bindings/go/rsa/signing/handler/internal/credentials"
	"ocm.software/open-component-model/bindings/go/rsa/signing/v1alpha1"
	rsacredentialspec "ocm.software/open-component-model/bindings/go/rsa/spec/credentials"
	rsacredentialsv1 "ocm.software/open-component-model/bindings/go/rsa/spec/credentials/v1"
	identityv1 "ocm.software/open-component-model/bindings/go/rsa/spec/identity/v1"
	"ocm.software/open-component-model/bindings/go/runtime"
	"ocm.software/open-component-model/bindings/go/signing"
	rsasignature "ocm.software/open-component-model/bindings/go/signing/pem"
	"ocm.software/open-component-model/bindings/go/signing/rfc2253"
)

// Common errors for callers to test.
var (
	ErrInvalidAlgorithm  = errors.New("invalid algorithm")
	ErrMissingPrivateKey = errors.New("private key not found")
	ErrMissingPublicKey  = errors.New("missing public key, required for plain RSA signatures")
)

// Handler holds trust anchors and time source for X.509 validation.
type Handler struct {
	roots *x509.CertPool
	now   func() time.Time
}

// New returns a Handler. If useSystemRoots is true, system trust roots are loaded, otherwise an empty pool is used.
func New(scheme *runtime.Scheme, useSystemRoots bool) (*Handler, error) {
	var (
		roots *x509.CertPool
		err   error
	)
	if useSystemRoots {
		roots, err = x509.SystemCertPool()
		if err != nil {
			return nil, fmt.Errorf("load system roots: %w", err)
		}
	}
	return &Handler{
		roots: roots,
		now:   time.Now,
	}, nil
}

func (h *Handler) GetSigningHandlerScheme() *runtime.Scheme {
	return v1alpha1.Scheme
}

// ---- SPI ----

// Sign produces a signature for the given digest, using RSA and the configured
// algorithm and encoding policy. For PEM encoding, the certificate chain is
// read from credentials and embedded into the SIGNATURE block.
func (h *Handler) Sign(
	ctx context.Context,
	unsigned descruntime.Digest,
	rawCfg runtime.Typed,
	creds runtime.Typed,
) (descruntime.SignatureInfo, error) {
	var supported v1alpha1.Config
	if err := h.GetSigningHandlerScheme().Convert(rawCfg, &supported); err != nil {
		return descruntime.SignatureInfo{}, fmt.Errorf("convert config: %w", err)
	}
	algorithm := supported.GetSignatureAlgorithm()

	var rsaCreds *rsacredentialsv1.RSACredentials
	if creds != nil {
		if c, err := rsacredentialsv1.ConvertToRSACredentials(creds); err != nil {
			return descruntime.SignatureInfo{}, fmt.Errorf("parse rsa credentials: %w", err)
		} else {
			rsaCreds = c
		}
	}

	priv, err := rsacredentials.PrivateKeyFromCredentials(rsaCreds)
	if err != nil {
		return descruntime.SignatureInfo{}, fmt.Errorf("cannot load private key from credentials for signing: %w", err)
	}
	if priv == nil {
		return descruntime.SignatureInfo{}, ErrMissingPrivateKey
	}

	hash, dig, err := parseDigest(unsigned)
	if err != nil {
		return descruntime.SignatureInfo{}, err
	}

	rawSig, err := signRSA(algorithm, priv, hash, dig)
	if err != nil {
		return descruntime.SignatureInfo{}, fmt.Errorf("rsa sign: %w", err)
	}

	switch supported.GetSignatureEncodingPolicy() {
	case v1alpha1.SignatureEncodingPolicyPEM:
		slog.WarnContext(ctx, "signing with PEM encoding is experimental")
		chain, err := rsacredentials.CertificateChainFromCredentials(rsaCreds)
		if err != nil {
			return descruntime.SignatureInfo{}, fmt.Errorf("read certificate chain: %w", err)
		}
		pem := rsasignature.SignatureBytesToPem(string(algorithm), rawSig, chain...)
		info := descruntime.SignatureInfo{
			Algorithm: string(algorithm),
			MediaType: v1alpha1.MediaTypePEM,
			Value:     string(pem),
		}
		// Mirror OCM v1 and record the signer's identity (the leaf's subject DN).
		if len(chain) > 0 {
			info.Issuer = issuerForLeafCert(ctx, chain[0])
		}
		return info, nil
	case v1alpha1.SignatureEncodingPolicyPlain:
		fallthrough
	default:
		return descruntime.SignatureInfo{
			Algorithm: string(algorithm),
			MediaType: supported.GetDefaultMediaType(),
			Value:     hex.EncodeToString(rawSig),
		}, nil
	}
}

// Verify validates an OCM signature. For plain signatures, a public key must be
// present in credentials; a signer restriction from the configuration is checked
// against the certificate that public key comes from. For PEM signatures, the
// embedded chain must be valid against system roots and/or the optional trust
// anchor in credentials, and the leaf certificate must match the signer
// restriction or, without one, the signature name. Algorithm and encoding are
// taken from the signature, not from the configuration.
func (h *Handler) Verify(
	ctx context.Context,
	signed descruntime.Signature,
	rawCfg runtime.Typed,
	creds runtime.Typed,
) error {
	restriction, err := signerRestrictionFromConfig(rawCfg)
	if err != nil {
		return err
	}

	var rsaCreds *rsacredentialsv1.RSACredentials
	if creds != nil {
		if c, err := rsacredentialsv1.ConvertToRSACredentials(creds); err != nil {
			return fmt.Errorf("parse rsa credentials: %w", err)
		} else {
			rsaCreds = c
		}
	}

	pubFromCreds, err := rsacredentials.PublicKeyFromCredentials(rsaCreds)
	if err != nil {
		return fmt.Errorf("cannot load public key from credentials for verification: %w", err)
	}

	hash, dig, err := parseDigest(signed.Digest)
	if err != nil {
		return err
	}

	switch signed.Signature.MediaType {
	case v1alpha1.MediaTypePlainRSASSAPSS, v1alpha1.MediaTypePlainRSASSAPKCS1V15:
		if pubFromCreds == nil {
			return ErrMissingPublicKey
		}
		if restriction.isSet() {
			if pubFromCreds.UnderlyingCert == nil {
				return fmt.Errorf("signer restriction %s cannot be checked: neither the plain signature nor the public key in the credentials carries a certificate", restriction)
			}
			if err := restriction.check(pubFromCreds.UnderlyingCert); err != nil {
				return fmt.Errorf("signer verification failed: %w", err)
			}
		}
		sig, err := hex.DecodeString(signed.Signature.Value)
		if err != nil {
			return fmt.Errorf("decode hex signature: %w", err)
		}
		alg, err := algorithmFromPlainMedia(signed.Signature.MediaType)
		if err != nil {
			return err
		}
		return verifyRSA(alg, pubFromCreds.PublicKey, hash, dig, sig)

	case v1alpha1.MediaTypePEM:
		slog.WarnContext(ctx, "verifying signatures with PEM encoding is experimental")
		return h.verifyPEMSignature(ctx, signed, hash, dig, rsaCreds, restriction)

	default:
		return fmt.Errorf("unsupported media type %q", signed.Signature.MediaType)
	}
}

// verifyPEMSignature handles the MediaTypePEM case for Verify. It parses the
// embedded chain, classifies the credential chain into intermediates and an
// optional root anchor, merges the two intermediate pools, validates the X.509
// path, checks the leaf against the signer restriction, checks the issuer label
// against the leaf, and finally verifies the RSA signature bytes.
func (h *Handler) verifyPEMSignature(
	ctx context.Context,
	signed descruntime.Signature,
	hash crypto.Hash,
	dig []byte,
	creds *rsacredentialsv1.RSACredentials,
	restriction signerRestriction,
) error {
	sig, algFromPEM, chain, err := rsasignature.GetSignatureFromPem([]byte(signed.Signature.Value))
	if err != nil {
		return fmt.Errorf("parse pem signature: %w", err)
	}
	if len(chain) == 0 {
		return errors.New("pem signature missing certificate chain")
	}
	leaf := chain[0]
	rsaPub, ok := leaf.PublicKey.(*rsa.PublicKey)
	if !ok {
		return errors.New("leaf cert public key is not RSA")
	}

	credIntermediates, credAnchor, err := classifyCredentialChain(creds)
	if err != nil {
		return err
	}

	// The system roots trust every public CA, so a chain to them says nothing
	// about who signed. This also stops a verifier whose credentials did not
	// resolve from silently falling back to them.
	if credAnchor == nil && h.roots != nil && !restriction.isSet() {
		return fmt.Errorf("no root CA in the credentials, so the system roots would accept a certificate from any public CA: "+
			"supply the signer's root CA as credentials, or set certificateSubject or certificateSubjectRegexp on the %s/%s verifier",
			v1alpha1.ConfigType, v1alpha1.Version)
	}

	// Merge embedded chain intermediates with credential intermediates.
	allIntermediates := make([]*x509.Certificate, 0, len(chain)-1+len(credIntermediates))
	allIntermediates = append(allIntermediates, chain[1:]...)
	allIntermediates = append(allIntermediates, credIntermediates...)

	// A trusted signing time (e.g. from a verified TSA timestamp) lets a
	// certificate that has since expired validate as of when it signed.
	nowFn := h.now
	if signedAt, ok := signing.TrustedSigningTimeFrom(ctx); ok {
		nowFn = func() time.Time { return signedAt }
	}

	if err := verifyChainWithOptionalAnchor(leaf, allIntermediates, credAnchor, h.roots, nowFn); err != nil {
		return fmt.Errorf("certificate verification failed: %w", err)
	}

	expected, err := restriction.orSignatureName(signed.Name)
	if err != nil {
		return fmt.Errorf("signer verification failed: %w", err)
	}
	if err := expected.check(leaf); err != nil {
		return fmt.Errorf("signer verification failed: %w", err)
	}

	// The signature's Issuer field, when set, must name the leaf's Subject.
	if err := verifyIssuerForLeafCert(signed, leaf); err != nil {
		return fmt.Errorf("issuer verification based on leaf certificate failed: %w", err)
	}

	return verifyRSA(v1alpha1.SignatureAlgorithm(algFromPEM), rsaPub, hash, dig, sig)
}

// signerRestriction limits which certificate may sign. It comes from the
// verifier configuration or the signature name the verifier asked for, never
// from the signature's content: the issuer field is not signed, and the signer
// picks the embedded chain, so neither can tell the verifier whom to trust.
type signerRestriction struct {
	subject *pkix.Name
	// subjectRegexp is subjectRegexpExpr anchored at both ends.
	subjectRegexp     *regexp.Regexp
	subjectRegexpExpr string
	// signatureName is set when subject was derived from the signature name.
	signatureName string
}

func signerRestrictionFromConfig(rawCfg runtime.Typed) (signerRestriction, error) {
	if rawCfg == nil {
		return signerRestriction{}, nil
	}
	var cfg v1alpha1.Config
	if err := v1alpha1.Scheme.Convert(rawCfg, &cfg); err != nil {
		return signerRestriction{}, fmt.Errorf("convert config: %w", err)
	}

	switch {
	case cfg.CertificateSubject != "" && cfg.CertificateSubjectRegexp != "":
		return signerRestriction{}, errors.New("certificateSubject and certificateSubjectRegexp are mutually exclusive")
	case cfg.CertificateSubject != "":
		// Strict, so that an attribute Match would skip or overwrite fails
		// instead of accepting more signers than configured.
		name, err := rfc2253.ParseWithOptions(cfg.CertificateSubject, rfc2253.Options{Strict: true})
		if err != nil {
			return signerRestriction{}, fmt.Errorf("parse certificateSubject %q: %w", cfg.CertificateSubject, err)
		}
		return signerRestriction{subject: &name}, nil
	case cfg.CertificateSubjectRegexp != "":
		// Not redundant: an unbalanced pattern such as `x)|(y` compiles once
		// wrapped below and would escape the anchoring.
		if _, err := regexp.Compile(cfg.CertificateSubjectRegexp); err != nil {
			return signerRestriction{}, fmt.Errorf("compile certificateSubjectRegexp %q: %w", cfg.CertificateSubjectRegexp, err)
		}
		// Anchored so that a pattern which matches only part of the subject,
		// such as a longer common name or a value smuggled into another
		// attribute, fails instead of accepting another signer.
		re, err := regexp.Compile(`^(?:` + cfg.CertificateSubjectRegexp + `)$`)
		if err != nil {
			return signerRestriction{}, fmt.Errorf("compile anchored certificateSubjectRegexp %q: %w", cfg.CertificateSubjectRegexp, err)
		}
		return signerRestriction{subjectRegexp: re, subjectRegexpExpr: cfg.CertificateSubjectRegexp}, nil
	default:
		return signerRestriction{}, nil
	}
}

func (r signerRestriction) isSet() bool {
	return r.subject != nil || r.subjectRegexp != nil
}

// orSignatureName falls back to the signature name as the expected subject, as
// OCM v1 does. The verifier selects the signature by that name and resolves its
// root CA under it, so the name states whom the verifier expects, and a
// signature renamed by whoever can write the repository still has to be signed
// by that subject.
func (r signerRestriction) orSignatureName(name string) (signerRestriction, error) {
	if r.isSet() {
		return r, nil
	}
	const hint = "set certificateSubject or certificateSubjectRegexp on the " + v1alpha1.ConfigType + "/" + v1alpha1.Version + " verifier"
	if strings.TrimSpace(name) == "" {
		return signerRestriction{}, fmt.Errorf("the signature has no name that identifies the expected signer: %s", hint)
	}
	var (
		subject pkix.Name
		err     error
	)
	if strings.Contains(name, "=") {
		subject, err = rfc2253.ParseWithOptions(name, rfc2253.Options{Strict: true})
	} else {
		subject, err = rfc2253.Parse(name)
	}
	if err != nil {
		return signerRestriction{}, fmt.Errorf("signature name %q does not identify the expected signer: %s: %w", name, hint, err)
	}
	if len(subject.ToRDNSequence()) == 0 {
		return signerRestriction{}, fmt.Errorf("signature name %q names no attribute of the expected signer: %s", name, hint)
	}
	return signerRestriction{subject: &subject, signatureName: name}, nil
}

// check matches the leaf's subject the way OCM v1 matched its expected issuer:
// the subject must contain every attribute of the expected name.
func (r signerRestriction) check(leaf *x509.Certificate) error {
	switch {
	case r.subject != nil && r.signatureName != "":
		if err := rfc2253.Match(leaf.Subject, *r.subject); err != nil {
			return fmt.Errorf("subject %q of the signing certificate does not match the signature name %q, "+
				"which names the expected signer unless certificateSubject or certificateSubjectRegexp is set: %w",
				leaf.Subject.String(), r.signatureName, err)
		}
	case r.subject != nil:
		if err := rfc2253.Match(leaf.Subject, *r.subject); err != nil {
			return fmt.Errorf("subject %q of the signing certificate does not match certificateSubject %q: %w",
				leaf.Subject.String(), r.subject.String(), err)
		}
	case r.subjectRegexp != nil:
		if !r.subjectRegexp.MatchString(leaf.Subject.String()) {
			return fmt.Errorf("subject %q of the signing certificate does not match certificateSubjectRegexp %q",
				leaf.Subject.String(), r.subjectRegexpExpr)
		}
	}
	return nil
}

func (r signerRestriction) String() string {
	switch {
	case r.subject != nil:
		return fmt.Sprintf("certificateSubject %q", r.subject.String())
	case r.subjectRegexp != nil:
		return fmt.Sprintf("certificateSubjectRegexp %q", r.subjectRegexpExpr)
	default:
		return "none"
	}
}

// GetSigningCredentialConsumerIdentity requests credentials for signing.
// It encodes the algorithm and the logical signature name.
func (*Handler) GetSigningCredentialConsumerIdentity(
	_ context.Context,
	name string,
	_ descruntime.Digest,
	rawCfg runtime.Typed,
) (runtime.Identity, error) {
	var supported v1alpha1.Config
	if err := v1alpha1.Scheme.Convert(rawCfg, &supported); err != nil {
		return nil, fmt.Errorf("convert config: %w", err)
	}
	id := baseIdentity(supported.GetSignatureAlgorithm())
	id.Signature = name
	return rsaIdentityToMap(id), nil
}

// GetVerifyingCredentialConsumerIdentity requests credentials for verification.
// For plain signatures, infer algorithm from media type if empty.
// For PEM signatures, parse the PEM and ensure its algorithm matches the declared one.
// If declared is empty, use the algorithm parsed from the PEM.
func (*Handler) GetVerifyingCredentialConsumerIdentity(
	_ context.Context,
	signature descruntime.Signature,
	_ runtime.Typed,
) (runtime.Identity, error) {
	alg := signature.Signature.Algorithm

	if signature.Signature.MediaType == v1alpha1.MediaTypePEM {
		_, pemAlg, _, err := rsasignature.GetSignatureFromPem([]byte(signature.Signature.Value))
		if err != nil {
			return nil, fmt.Errorf("parse pem signature: %w", err)
		}
		if alg != "" && alg != pemAlg {
			return nil, fmt.Errorf("algorithm mismatch: declared %q, pem %q", alg, pemAlg)
		}
		if alg == "" {
			alg = pemAlg
		}
	} else if alg == "" {
		if inferred, err := algorithmFromPlainMedia(signature.Signature.MediaType); err == nil {
			alg = string(inferred)
		}
	}

	id := baseIdentity(v1alpha1.SignatureAlgorithm(alg))
	id.Signature = signature.Name
	return rsaIdentityToMap(id), nil
}

// ---- internal helpers ----

// algorithmFromPlainMedia infers the RSA algorithm from a plain media type.
func algorithmFromPlainMedia(mt string) (v1alpha1.SignatureAlgorithm, error) {
	switch mt {
	case v1alpha1.MediaTypePlainRSASSAPSS:
		return v1alpha1.AlgorithmRSASSAPSS, nil
	case v1alpha1.MediaTypePlainRSASSAPKCS1V15:
		return v1alpha1.AlgorithmRSASSAPKCS1V15, nil
	default:
		return "", fmt.Errorf("unsupported media type %q", mt)
	}
}

// isSelfSigned reports whether cert is self-signed, i.e. its Issuer equals its
// Subject and its signature can be verified with its own public key.
func isSelfSigned(cert *x509.Certificate) bool {
	return cert.CheckSignatureFrom(cert) == nil
}

// classifyCredentialChain parses the verifier-controlled credential chain and
// splits it into intermediates (non-self-signed) and an optional root anchor
// (the single self-signed cert, which must appear last if present).
// A self-signed cert at any position other than last is rejected.
func classifyCredentialChain(creds *rsacredentialsv1.RSACredentials) (intermediates []*x509.Certificate, anchor *x509.Certificate, err error) {
	chain, err := rsacredentials.CertificateChainFromCredentials(creds)
	if err != nil {
		return nil, nil, fmt.Errorf("cannot load certificate chain from credentials: %w", err)
	}
	for i, c := range chain {
		if isSelfSigned(c) {
			if i != len(chain)-1 {
				return nil, nil, fmt.Errorf("self-signed certificate %q at position %d must be the last certificate in the credential chain", c.Subject.String(), i)
			}
			anchor = c
		} else {
			intermediates = append(intermediates, c)
		}
	}
	return intermediates, anchor, nil
}

// classifyEmbeddedChain classifies certificates from the signer-controlled
// embedded chain (the certs bundled inside the PEM signature). Self-signed
// certificates are unconditionally rejected: a signer must not embed root CAs,
// because doing so would let them assert their own trust anchor and bypass the
// verifier's credential store. All non-self-signed certs go to the intermediates
// pool for path building.
func classifyEmbeddedChain(chain []*x509.Certificate, ip *x509.CertPool) (*x509.CertPool, error) {
	for _, c := range chain {
		if isSelfSigned(c) {
			return nil, fmt.Errorf("self-signed certificate %q must not be embedded in the signature; supply root CAs via credentials instead", c.Subject.String())
		}
		if ip == nil {
			ip = x509.NewCertPool()
		}
		ip.AddCert(c)
	}
	return ip, nil
}

// verifyChainWithOptionalAnchor validates leaf against a root pool.
//
// intermediates are path-building certificates merged from the embedded
// signature chain and any credential-supplied intermediates. Self-signed
// certificates in intermediates are rejected — the signer must not embed
// root CAs, and a self-signed cert is invalid as an intermediate.
//
// anchor is the self-signed root CA from credentials, or nil:
//   - nil: system roots (h.roots) are the only trust anchors.
//   - non-nil: system roots are ignored; the chain must terminate at exactly
//     this anchor. anchor is always self-signed — non-self-signed credential
//     certs are passed as intermediates, not as the anchor.
func verifyChainWithOptionalAnchor(
	leaf *x509.Certificate,
	intermediates []*x509.Certificate,
	anchor *x509.Certificate,
	roots *x509.CertPool,
	now func() time.Time,
) error {
	if anchor != nil {
		// Credential root supplied: use an isolated pool so system roots cannot
		// satisfy the chain in place of the verifier's chosen anchor.
		roots = x509.NewCertPool()
		roots.AddCert(anchor)
	} else if roots == nil {
		roots = x509.NewCertPool()
	}

	var (
		ip  *x509.CertPool
		err error
	)

	// All intermediates come pre-merged from the call site; self-signed certs
	// are forbidden here (they must only appear as the credential anchor).
	ip, err = classifyEmbeddedChain(intermediates, ip)
	if err != nil {
		return fmt.Errorf("invalid certificate chain: %w", err)
	}

	_, err = leaf.Verify(x509.VerifyOptions{
		Intermediates: ip,
		Roots:         roots,
		KeyUsages:     []x509.ExtKeyUsage{x509.ExtKeyUsageCodeSigning},
		CurrentTime:   now(),
	})
	return err
}

// verifyIssuerForLeafCert checks that the Issuer field declared in the signature
// identifies the leaf certificate. Following the OCM specification and OCM v1,
// the Issuer field holds the leaf's Subject DN, and the declared issuer must
// cover the Subject: extra attributes are accepted and Subject attributes
// without a dedicated pkix.Name field (emailAddress, UID, DC) may be left out,
// but only when the Subject has a common name; otherwise any issuer would cover
// it. Extra attributes are not vouched for by the certificate. The field is not
// covered by the signature, so this only keeps the label consistent with the
// certificate. The check is skipped when the Issuer field is empty.
func verifyIssuerForLeafCert(signed descruntime.Signature, leaf *x509.Certificate) error {
	iss := signed.Signature.Issuer
	if strings.TrimSpace(iss) == "" {
		return nil
	}

	want, err := rfc2253.Parse(iss)
	if err != nil {
		return fmt.Errorf("parsing issuer %q failed: %w", iss, err)
	}

	// Covering semantics as in OCM v1 (signutils.MatchDN), as written by other
	// producers such as cc-utils. The specification validates the issuer against
	// the common name, so a subject without one needs an exact match.
	match := rfc2253.Match
	if leaf.Subject.CommonName == "" {
		match = rfc2253.Equal
	}
	if err := match(want, leaf.Subject); err != nil {
		return fmt.Errorf("issuer mismatch: %q does not match the subject %q of the signing certificate: %w",
			want.String(), leaf.Subject.String(), err)
	}
	return nil
}

// issuerForLeafCert renders the leaf's Subject as the signature issuer,
// mirroring OCM v1. It returns "" when the Subject holds an attribute value
// that is not a string: pkix.Name.String renders such values as #hex, which
// cannot be parsed back into the same value.
func issuerForLeafCert(ctx context.Context, leaf *x509.Certificate) string {
	for _, atv := range leaf.Subject.Names {
		if _, ok := atv.Value.(string); !ok {
			slog.WarnContext(ctx, "signing certificate subject cannot be recorded as signature issuer, omitting it",
				"subject", leaf.Subject.String(), "attribute", atv.Type.String())
			return ""
		}
	}
	return leaf.Subject.String()
}

// baseIdentity builds a typed RSA credential consumer identity.
func baseIdentity(algorithm v1alpha1.SignatureAlgorithm) *identityv1.RSAIdentity {
	return &identityv1.RSAIdentity{
		Type:      identityv1.V1Alpha1Type,
		Algorithm: string(algorithm),
	}
}

// rsaIdentityToMap converts a typed RSAIdentity to a runtime.Identity map.
// Used at the Signer/Verifier interface boundary until Phase 4 migrates those to runtime.Typed.
func rsaIdentityToMap(id *identityv1.RSAIdentity) runtime.Identity {
	m := runtime.Identity{
		identityv1.IdentityAttributeAlgorithm: id.Algorithm,
		identityv1.IdentityAttributeSignature: id.Signature,
	}
	m.SetType(id.Type)
	return m
}

func (h *Handler) GetCredentialTypeScheme() *runtime.Scheme {
	return rsacredentialspec.Scheme
}

var consumerIdentityScheme = func() *runtime.Scheme {
	scheme := runtime.NewScheme()
	identityv1.MustRegisterIdentityType(scheme)
	return scheme
}()

// GetConsumerIdentityTypeScheme returns the consumer identity types this handler
// resolves credentials for (RSA/v1 and its v1alpha1 and unversioned aliases).
func (h *Handler) GetConsumerIdentityTypeScheme() *runtime.Scheme {
	return consumerIdentityScheme
}
