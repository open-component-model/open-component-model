// Package notation provides Notary Project (Notation) signing and verification
// for OCM component descriptors.
//
// Signing and verification run fully in-process via the notation-go blob API:
// there is no external notation binary and no on-disk notation configuration.
// All key, certificate, and trust material is resolved from OCM credentials.
//
// # Handler Configuration Types
//
// The handler registers two config types in its runtime.Scheme:
//   - NotationSigningConfiguration/v1alpha1: set as the "signer" of a
//     signing.config.ocm.software/v1alpha1 OCM configuration entry
//   - NotationVerificationConfiguration/v1alpha1: set as the "verifier" of the
//     same entry
//
// # Wire Format
//
// Signatures carry signature.algorithm "Notation/v1alpha1" and a
// signature.mediaType of either "application/jose+json" (JWS, the default) or
// "application/cose" (COSE). signature.value is the base64-encoded Notary
// Project signature envelope, which embeds the signer certificate chain.
//
// # Credentials
//
// Both operations resolve a NotationCredentials/v1 credential
// (spec/credentials/v1.NotationCredentials) against a Notation/v1 consumer
// identity (spec/identity/v1.NotationIdentity) carrying the signature name.
// Signing uses the private key and certificate chain; verification uses the
// trusted CA certificates. There is no system-root fallback: verification
// without trusted CA certificates fails.
//
// # Verification Policy
//
// Verification builds an in-memory trust store and a single global blob trust
// policy. Revocation is always skipped, because verification must not depend on
// OCSP/CRL reachability, and authenticity is always enforced, so the
// "permissive" and "audit" verification levels only relax expiry and timestamp
// checks and never accept a chain outside the configured trust store.
package notation
