// Package handler implements Notation signing and verification for OCM using
// the Notary Project's notation-go blob API, fully in-process.
//
// Signing takes OCM's precomputed descriptor digest (hex), feeds the decoded
// bytes to notation.SignBlob using a private key and X.509 certificate chain
// resolved from credentials, and stores the resulting signature envelope
// (JWS "application/jose+json" by default, or COSE "application/cose") as the
// base64-encoded SignatureInfo.Value.
//
// Verification decodes the same digest bytes and the envelope, builds an
// in-memory trust store from CA certificates supplied via credentials plus an
// in-code blob trust policy, and calls notation.VerifyBlob. Verification
// confirms the envelope binds the re-hashed bytes and that the signing chain
// terminates at a trusted CA and matches the configured trusted identities.
//
// Unlike the Sigstore handler, this handler does not shell out to an external
// binary and does not read notation's on-disk configuration; all key and trust
// material comes from OCM credentials.
package handler

import (
	"bytes"
	"context"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/base64"
	"encoding/hex"
	"errors"
	"fmt"
	"log/slog"
	"strings"

	// Register the hash implementations that notation-go's blob descriptor
	// generator selects from the signing key. crypto/sha512 provides both
	// SHA-384 and SHA-512.
	_ "crypto/sha256"
	_ "crypto/sha512"

	"github.com/notaryproject/notation-core-go/signature/cose"
	"github.com/notaryproject/notation-core-go/signature/jws"
	"github.com/notaryproject/notation-go"
	notationsigner "github.com/notaryproject/notation-go/signer"
	"github.com/notaryproject/notation-go/verifier"
	"github.com/notaryproject/notation-go/verifier/trustpolicy"

	descruntime "ocm.software/open-component-model/bindings/go/descriptor/runtime"
	"ocm.software/open-component-model/bindings/go/notation/signing/handler/internal"
	notationcreds "ocm.software/open-component-model/bindings/go/notation/signing/handler/internal/credentials"
	"ocm.software/open-component-model/bindings/go/notation/signing/v1alpha1"
	notationcredsspec "ocm.software/open-component-model/bindings/go/notation/spec/credentials"
	notationcredsv1 "ocm.software/open-component-model/bindings/go/notation/spec/credentials/v1"
	identityv1 "ocm.software/open-component-model/bindings/go/notation/spec/identity/v1"
	"ocm.software/open-component-model/bindings/go/runtime"
	"ocm.software/open-component-model/bindings/go/signing"
	"ocm.software/open-component-model/bindings/go/signing/rfc2253"
)

var _ signing.Handler = (*Handler)(nil)

// Common errors for callers to test.
var (
	// ErrMissingPrivateKey is returned by Sign when no signing key is available.
	ErrMissingPrivateKey = errors.New("private key not found")
	// ErrMissingCertificateChain is returned by Sign when no certificate chain is available.
	ErrMissingCertificateChain = errors.New("certificate chain not found")
	// ErrMissingTrustedCACertificates is returned by Verify when no trust anchor is available.
	ErrMissingTrustedCACertificates = errors.New("trusted CA certificates not found")
)

// trustPolicyName is the fixed statement name used in the in-code blob trust
// policy and referenced by verify options.
const trustPolicyName = "ocm"

// Handler implements signing.Handler using the notation-go blob API.
// Safe for concurrent use.
type Handler struct{}

// New creates a Handler.
func New() *Handler {
	return &Handler{}
}

// GetSigningHandlerScheme returns the runtime.Scheme containing registered config types.
func (h *Handler) GetSigningHandlerScheme() *runtime.Scheme {
	return v1alpha1.Scheme
}

// GetCredentialTypeScheme returns the scheme of credential types this handler consumes.
func (h *Handler) GetCredentialTypeScheme() *runtime.Scheme {
	return notationcredsspec.Scheme
}

var consumerIdentityScheme = func() *runtime.Scheme {
	scheme := runtime.NewScheme()
	identityv1.MustRegisterIdentityType(scheme)
	return scheme
}()

// GetConsumerIdentityTypeScheme returns the consumer identity types this handler
// resolves credentials for (Notation/v1 and its unversioned alias).
func (h *Handler) GetConsumerIdentityTypeScheme() *runtime.Scheme {
	return consumerIdentityScheme
}

// Sign signs the descriptor digest via notation.SignBlob using the private key
// and certificate chain resolved from credentials, and returns the base64
// signature envelope.
func (h *Handler) Sign(
	ctx context.Context,
	unsigned descruntime.Digest,
	rawCfg runtime.Typed,
	creds runtime.Typed,
) (descruntime.SignatureInfo, error) {
	ctx = internal.WithSlogLogger(ctx)
	var cfg v1alpha1.SignConfig
	if err := v1alpha1.Scheme.Convert(rawCfg, &cfg); err != nil {
		return descruntime.SignatureInfo{}, fmt.Errorf("convert config: %w", err)
	}
	if err := cfg.Validate(); err != nil {
		return descruntime.SignatureInfo{}, fmt.Errorf("invalid signing config: %w", err)
	}
	algorithm := cfg.GetSignatureAlgorithm()
	envelopeMediaType := cfg.GetEnvelopeMediaType()

	digestBytes, err := hex.DecodeString(unsigned.Value)
	if err != nil {
		return descruntime.SignatureInfo{}, fmt.Errorf("decode digest hex value: %w", err)
	}
	if len(digestBytes) == 0 {
		return descruntime.SignatureInfo{}, fmt.Errorf("digest value must not be empty")
	}

	var notationCreds *notationcredsv1.NotationCredentials
	if creds != nil {
		notationCreds, err = notationcredsv1.ConvertToNotationCredentials(creds)
		if err != nil {
			return descruntime.SignatureInfo{}, fmt.Errorf("convert credentials for signing: %w", err)
		}
	}

	privateKey, err := notationcreds.PrivateKeyFromCredentials(notationCreds)
	if err != nil {
		return descruntime.SignatureInfo{}, fmt.Errorf("load private key: %w", err)
	}
	if privateKey == nil {
		return descruntime.SignatureInfo{}, ErrMissingPrivateKey
	}

	chain, err := notationcreds.CertificateChainFromCredentials(notationCreds)
	if err != nil {
		return descruntime.SignatureInfo{}, fmt.Errorf("load certificate chain: %w", err)
	}
	if len(chain) == 0 {
		return descruntime.SignatureInfo{}, ErrMissingCertificateChain
	}

	blobSigner, err := notationsigner.NewGenericSigner(privateKey, chain)
	if err != nil {
		return descruntime.SignatureInfo{}, fmt.Errorf("create notation signer: %w", err)
	}

	opts := notation.SignBlobOptions{
		SignerSignOptions: notation.SignerSignOptions{
			SignatureMediaType: notationEnvelopeMediaType(envelopeMediaType),
			ExpiryDuration:     cfg.GetExpiryDuration(),
		},
		ContentMediaType: contentMediaType,
	}

	envelope, _, err := notation.SignBlob(ctx, blobSigner, bytes.NewReader(digestBytes), opts)
	if err != nil {
		return descruntime.SignatureInfo{}, fmt.Errorf("notation sign blob: %w", err)
	}

	info := descruntime.SignatureInfo{
		Algorithm: string(algorithm),
		MediaType: envelopeMediaType,
		Value:     base64.StdEncoding.EncodeToString(envelope),
	}
	// Mirror the RSA/PEM handler and record the signer's identity (the leaf's
	// subject DN) so consumers can pin it without decoding the envelope.
	info.Issuer = issuerForLeafCert(ctx, chain[0])
	return info, nil
}

// Verify checks a Notation blob signature via notation.VerifyBlob against an
// in-memory trust store built from credential-supplied CA certificates.
func (h *Handler) Verify(
	ctx context.Context,
	signed descruntime.Signature,
	rawCfg runtime.Typed,
	creds runtime.Typed,
) error {
	ctx = internal.WithSlogLogger(ctx)
	// Notation has no RFC 3161 support in OCM: the envelope carries its own
	// timestamp model, and the chain is always validated at verification time.
	// Surface that instead of silently ignoring a TSA-attested signing time.
	if signedAt, ok := signing.TrustedSigningTimeFrom(ctx); ok {
		slog.WarnContext(ctx, "notation verification ignores the trusted signing time from the signature timestamp; the certificate chain is validated at the current time",
			"signature", signed.Name, "trustedSigningTime", signedAt)
	}
	var cfg v1alpha1.VerifyConfig
	if rawCfg != nil {
		if err := v1alpha1.Scheme.Convert(rawCfg, &cfg); err != nil {
			return fmt.Errorf("convert config: %w", err)
		}
	}
	if err := cfg.Validate(); err != nil {
		return fmt.Errorf("invalid verification config: %w", err)
	}

	if err := validateSignatureEnvelope(signed.Signature); err != nil {
		return fmt.Errorf("verify: %w", err)
	}

	digestBytes, err := hex.DecodeString(signed.Digest.Value)
	if err != nil {
		return fmt.Errorf("decode digest hex: %w", err)
	}
	if len(digestBytes) == 0 {
		return fmt.Errorf("digest value must not be empty")
	}

	envelope, err := base64.StdEncoding.DecodeString(signed.Signature.Value)
	if err != nil {
		return fmt.Errorf("decode signature envelope base64: %w", err)
	}

	var notationCreds *notationcredsv1.NotationCredentials
	if creds != nil {
		notationCreds, err = notationcredsv1.ConvertToNotationCredentials(creds)
		if err != nil {
			return fmt.Errorf("convert credentials for verify: %w", err)
		}
	}
	caCerts, err := notationcreds.TrustedCACertificatesFromCredentials(notationCreds)
	if err != nil {
		return fmt.Errorf("load trusted CA certificates: %w", err)
	}
	if len(caCerts) == 0 {
		return ErrMissingTrustedCACertificates
	}

	trustStore := internal.NewInMemoryTrustStore(caCerts)
	policy := blobTrustPolicy(cfg)

	blobVerifier, err := verifier.NewVerifierWithOptions(trustStore, verifier.VerifierOptions{
		BlobTrustPolicy: policy,
	})
	if err != nil {
		return fmt.Errorf("create notation verifier: %w", err)
	}

	opts := notation.VerifyBlobOptions{
		BlobVerifierVerifyOptions: notation.BlobVerifierVerifyOptions{
			SignatureMediaType: notationEnvelopeMediaType(signed.Signature.MediaType),
			TrustPolicyName:    trustPolicyName,
		},
		ContentMediaType: contentMediaType,
	}

	_, outcome, err := notation.VerifyBlob(ctx, blobVerifier, bytes.NewReader(digestBytes), envelope, opts)
	if err != nil {
		return fmt.Errorf("notation verify blob: %w", err)
	}

	// The signature's Issuer field, when set, must name the verified leaf.
	if err := verifyIssuerForLeafCert(signed, verifiedLeaf(outcome)); err != nil {
		return fmt.Errorf("issuer verification based on leaf certificate failed: %w", err)
	}
	return nil
}

func (*Handler) GetSigningCredentialConsumerIdentity(
	_ context.Context,
	name string,
	_ descruntime.Digest,
	_ runtime.Typed,
) (runtime.Identity, error) {
	id := runtime.Identity{}
	id.SetType(identityv1.VersionedType)
	id[identityv1.IdentityAttributeSignature] = name
	return id, nil
}

func (*Handler) GetVerifyingCredentialConsumerIdentity(
	_ context.Context,
	signature descruntime.Signature,
	_ runtime.Typed,
) (runtime.Identity, error) {
	if err := validateSignatureEnvelope(signature.Signature); err != nil {
		return nil, fmt.Errorf("verifying credential identity: %w", err)
	}
	id := runtime.Identity{}
	id.SetType(identityv1.VersionedType)
	id[identityv1.IdentityAttributeSignature] = signature.Name
	return id, nil
}

// contentMediaType is the blob content media type declared to notation. The
// value is opaque to OCM: signing and verification use the same constant so the
// descriptor the envelope binds is reproducible.
const contentMediaType = "application/octet-stream"

// notationEnvelopeMediaType maps the OCM-facing envelope media type to the
// notation-go envelope constant. It falls back to JWS for any unexpected value;
// callers validate the media type before reaching this point.
func notationEnvelopeMediaType(mediaType string) string {
	switch mediaType {
	case v1alpha1.MediaTypeCOSEEnvelope:
		return cose.MediaTypeEnvelope
	default:
		return jws.MediaTypeEnvelope
	}
}

// validateSignatureEnvelope checks the signature carries the known OCM Notation
// algorithm and an acceptable envelope MediaType. Empty Algorithm is rejected
// (not defaulted): an OCM signature without a declared algorithm is foreign or
// malformed.
func validateSignatureEnvelope(sig descruntime.SignatureInfo) error {
	if sig.Algorithm == "" {
		return fmt.Errorf("signature.Algorithm is required for notation verification")
	}
	if v1alpha1.SignatureAlgorithm(sig.Algorithm) != v1alpha1.AlgorithmNotationV1Alpha1 {
		return fmt.Errorf("%w: %q", v1alpha1.ErrUnknownAlgorithm, sig.Algorithm)
	}
	switch sig.MediaType {
	case v1alpha1.MediaTypeJWSEnvelope, v1alpha1.MediaTypeCOSEEnvelope:
	default:
		return fmt.Errorf("unsupported media type %q for notation verification", sig.MediaType)
	}
	return nil
}

// blobTrustPolicy builds a single global blob trust policy from the verify
// config. Two enforcement actions are fixed regardless of the configured
// level:
//
//   - Revocation is skipped: OCM verification is offline and must not depend
//     on OCSP/CRL network reachability.
//   - Authenticity is enforced: the "audit" level downgrades it to logging,
//     which would accept a signature whose chain does not terminate at a
//     trusted CA and whose identity does not match the trusted identities.
//     Trust in the CA is the whole point of this handler, so "audit" only
//     relaxes expiry and timestamp checks.
func blobTrustPolicy(cfg v1alpha1.VerifyConfig) *trustpolicy.BlobDocument {
	return &trustpolicy.BlobDocument{
		Version: "1.0",
		TrustPolicies: []trustpolicy.BlobTrustPolicy{
			{
				Name: trustPolicyName,
				SignatureVerification: trustpolicy.SignatureVerification{
					VerificationLevel: cfg.GetVerificationLevel(),
					Override: map[trustpolicy.ValidationType]trustpolicy.ValidationAction{
						trustpolicy.TypeRevocation:   trustpolicy.ActionSkip,
						trustpolicy.TypeAuthenticity: trustpolicy.ActionEnforce,
					},
				},
				TrustStores:       []string{"ca:" + internal.NamedStore},
				TrustedIdentities: cfg.GetTrustedIdentities(),
				GlobalPolicy:      true,
			},
		},
	}
}

// verifiedLeaf returns the signing certificate notation verified the envelope
// against, or nil when the outcome carries no chain.
func verifiedLeaf(outcome *notation.VerificationOutcome) *x509.Certificate {
	if outcome == nil || outcome.EnvelopeContent == nil {
		return nil
	}
	chain := outcome.EnvelopeContent.SignerInfo.CertificateChain
	if len(chain) == 0 {
		return nil
	}
	return chain[0]
}

// verifyIssuerForLeafCert checks that the Issuer field declared in the
// signature identifies the verified leaf certificate. Following the
// SignatureInfo.Issuer contract, the declared issuer may name either the
// leaf's Subject or the distinguished name of the authority that issued it.
// Matching uses the same covering semantics as the RSA/PEM handler: extra
// attributes are accepted unless the compared name has no common name, in
// which case it must match exactly. The field is not covered by the signature,
// so this only keeps the label consistent with the certificate the envelope
// was verified against. The check is skipped when Issuer is empty.
func verifyIssuerForLeafCert(signed descruntime.Signature, leaf *x509.Certificate) error {
	// Only the emptiness check trims: an issuer may legitimately end in an
	// escaped space ("CN=alice\ "), and trimming it leaves a dangling escape
	// that no longer parses.
	iss := signed.Signature.Issuer
	if strings.TrimSpace(iss) == "" {
		return nil
	}
	if leaf == nil {
		return fmt.Errorf("signature declares issuer %q but the verified envelope carries no signing certificate", iss)
	}

	want, err := rfc2253.Parse(iss)
	if err != nil {
		return fmt.Errorf("parsing issuer %q failed: %w", iss, err)
	}

	subjectErr := matchDN(want, leaf.Subject)
	if subjectErr == nil {
		return nil
	}
	if authorityErr := matchDN(want, leaf.Issuer); authorityErr == nil {
		return nil
	}
	return fmt.Errorf("issuer mismatch: %q matches neither the subject %q nor the issuing authority %q of the signing certificate: %w",
		want.String(), leaf.Subject.String(), leaf.Issuer.String(), subjectErr)
}

// matchDN compares a declared distinguished name against one taken from a
// certificate, requiring an exact match when the certificate's name has no
// common name to cover (otherwise any name would cover it).
func matchDN(want, have pkix.Name) error {
	if have.CommonName == "" {
		return rfc2253.Equal(want, have)
	}
	return rfc2253.Match(want, have)
}

// issuerForLeafCert renders the leaf's Subject as the signature issuer. It
// returns "" when the Subject holds a non-string attribute value, because
// pkix.Name.String renders those as #hex, which cannot be parsed back into the
// same value.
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
