package handler

import (
	"crypto"
	"crypto/rand"
	"crypto/rsa"
	"crypto/sha256"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/hex"
	"encoding/pem"
	"math/big"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	credentialsv1 "ocm.software/open-component-model/bindings/go/credentials/spec/config/v1"
	descruntime "ocm.software/open-component-model/bindings/go/descriptor/runtime"
	internalpem "ocm.software/open-component-model/bindings/go/rsa/signing/handler/internal/pem"
	"ocm.software/open-component-model/bindings/go/rsa/signing/v1alpha1"
	rsacredentialsv1 "ocm.software/open-component-model/bindings/go/rsa/spec/credentials/v1"
	identityv1 "ocm.software/open-component-model/bindings/go/rsa/spec/identity/v1"
	"ocm.software/open-component-model/bindings/go/runtime"
	"ocm.software/open-component-model/bindings/go/signing"
)

func Test_RSA_Handler(t *testing.T) {
	// signer A
	aKey := mustKey(t)
	aCert := mustSelfSigned(t, "signer", aKey)
	aPriv, aPub := writeKeyAndChain(t, t.TempDir(), aKey, aCert)

	// signer B (mismatch)
	bKey := mustKey(t)
	bCert := mustSelfSigned(t, "other", bKey)
	_, bPub := writeKeyAndChain(t, t.TempDir(), bKey, bCert)

	h, err := New(v1alpha1.Scheme, false)
	require.NoError(t, err)

	testData := []byte("hello world")

	// test both signature schemes and both hashes
	for _, hashCfg := range []crypto.Hash{
		crypto.SHA256,
		crypto.SHA512,
	} {
		t.Run(hashCfg.String(), func(t *testing.T) {
			for _, alg := range []v1alpha1.SignatureAlgorithm{
				v1alpha1.AlgorithmRSASSAPSS,
				v1alpha1.AlgorithmRSASSAPKCS1V15,
			} {
				d := digestHex(hashCfg, testData)

				t.Run(string(alg), func(t *testing.T) {
					type tc struct {
						name string
						// build/creds are for cases with independent signature and credentials;
						// setup is for cases whose credentials depend on state created while
						// building the signature, which must stay local to the case.
						build   func(t *testing.T) descruntime.Signature
						creds   func(t *testing.T) runtime.Typed
						setup   func(t *testing.T) (descruntime.Signature, runtime.Typed)
						wantErr string
					}

					signPlain := func(t *testing.T, privPath string) descruntime.Signature {
						t.Helper()
						cfg := v1alpha1.Config{
							SignatureAlgorithm:      alg,
							SignatureEncodingPolicy: v1alpha1.SignatureEncodingPolicyPlain,
						}
						si, err := h.Sign(t.Context(), d, &cfg, &rsacredentialsv1.RSACredentials{
							Type:              rsacredentialsv1.VersionedType,
							PrivateKeyPEMFile: privPath,
						})
						require.NoError(t, err)
						return descruntime.Signature{Name: si.Issuer, Digest: d, Signature: si}
					}

					signPEM := func(t *testing.T, privPath, pubPath string) descruntime.Signature {
						t.Helper()
						cfg := v1alpha1.Config{
							SignatureAlgorithm:      alg,
							SignatureEncodingPolicy: v1alpha1.SignatureEncodingPolicyPEM,
						}
						si, err := h.Sign(t.Context(), d, &cfg, &rsacredentialsv1.RSACredentials{
							Type:              rsacredentialsv1.VersionedType,
							PrivateKeyPEMFile: privPath,
							PublicKeyPEMFile:  pubPath, // embeds chain
						})
						require.NoError(t, err)
						return descruntime.Signature{Name: si.Issuer, Digest: d, Signature: si}
					}

					// buildLeafOnlyPEM creates a PEM signature for a fresh chain instance,
					// embedding only the leaf cert. Used by tests that exercise credential
					// chains independently of the signing chain.
					buildLeafOnlyPEM := func(t *testing.T) descruntime.Signature {
						t.Helper()
						c := buildChain(t)
						dir := t.TempDir()
						privPath := filepath.Join(dir, "leaf.key")
						writePEMFile(t, privPath, "RSA PRIVATE KEY", x509.MarshalPKCS1PrivateKey(c.leafKey))
						leafOnly := writeCertsPEM(t, dir, "leaf.pem", c.leaf)
						return signPEM(t, privPath, leafOnly)
					}

					tests := []tc{
						{
							name: "plain_hex_signature_with_matching_pub",
							build: func(t *testing.T) descruntime.Signature {
								t.Helper()
								return signPlain(t, aPriv)
							},
							creds: func(t *testing.T) runtime.Typed {
								t.Helper()
								return &rsacredentialsv1.RSACredentials{
									Type:             rsacredentialsv1.VersionedType,
									PublicKeyPEMFile: aPub,
								}
							},
						},
						{
							name: "plain_hex_signature_with_matching_pkix_public_key",
							build: func(t *testing.T) descruntime.Signature {
								t.Helper()
								return signPlain(t, aPriv)
							},
							creds: func(t *testing.T) runtime.Typed {
								t.Helper()
								p := writePKIXPublicKeyPEM(t, t.TempDir(), &aKey.PublicKey)
								return &rsacredentialsv1.RSACredentials{
									Type: rsacredentialsv1.VersionedType, PublicKeyPEMFile: p,
								}
							},
						},
						{
							name: "plain_hex_signature_with_matching_pkcs1_public_key",
							build: func(t *testing.T) descruntime.Signature {
								t.Helper()
								return signPlain(t, aPriv)
							},
							creds: func(t *testing.T) runtime.Typed {
								t.Helper()
								p := writePKCS1PublicKeyPEM(t, t.TempDir(), &aKey.PublicKey)
								return &rsacredentialsv1.RSACredentials{
									Type: rsacredentialsv1.VersionedType, PublicKeyPEMFile: p,
								}
							},
						},
						{
							name: "plain_hex_signature_with_only_priv",
							build: func(t *testing.T) descruntime.Signature {
								t.Helper()
								return signPlain(t, aPriv)
							},
							creds: func(t *testing.T) runtime.Typed {
								t.Helper()
								return &rsacredentialsv1.RSACredentials{
									Type: rsacredentialsv1.VersionedType, PrivateKeyPEMFile: aPriv,
								}
							},
						},
						{
							name: "plain_hex_signature_with_pkcs8_private_key",
							build: func(t *testing.T) descruntime.Signature {
								t.Helper()
								dir := t.TempDir()
								pkcs8Path := writePKCS8PrivateKeyPEM(t, dir, aKey)

								cfg := v1alpha1.Config{
									SignatureAlgorithm:      alg,
									SignatureEncodingPolicy: v1alpha1.SignatureEncodingPolicyPlain,
								}
								si, err := h.Sign(t.Context(), d, &cfg, &rsacredentialsv1.RSACredentials{
									Type: rsacredentialsv1.VersionedType, PrivateKeyPEMFile: pkcs8Path,
								})
								require.NoError(t, err)
								return descruntime.Signature{Name: si.Issuer, Digest: d, Signature: si}
							},
							creds: func(t *testing.T) runtime.Typed {
								t.Helper()
								return &rsacredentialsv1.RSACredentials{
									Type: rsacredentialsv1.VersionedType, PublicKeyPEMFile: aPub,
								}
							},
						},
						{
							name: "pem_signature_extracts_pub_from_signature_no_credentials",
							build: func(t *testing.T) descruntime.Signature {
								t.Helper()
								return signPEM(t, aPriv, aPub)
							},
							creds: func(t *testing.T) runtime.Typed {
								t.Helper()
								return nil
							},
							wantErr: "certificate signed by unknown authority",
						},
						{
							name: "pem_signature_with_matching_credentials_pub",
							build: func(t *testing.T) descruntime.Signature {
								t.Helper()
								return signPEM(t, aPriv, aPub)
							},
							creds: func(t *testing.T) runtime.Typed {
								t.Helper()
								return &rsacredentialsv1.RSACredentials{
									Type: rsacredentialsv1.VersionedType, PublicKeyPEMFile: aPub,
								}
							},
						},
						{
							// OCM v1 (signutils.MatchDN) accepts an issuer that covers the
							// subject, i.e. carries additional attributes.
							name: "pem_signature_issuer_covers_leaf_subject_with_extra_attributes",
							build: func(t *testing.T) descruntime.Signature {
								t.Helper()
								s := signPEM(t, aPriv, aPub)
								s.Signature.Issuer = "CN=signer,O=Acme,OU=Engineering"
								return s
							},
							creds: func(t *testing.T) runtime.Typed {
								t.Helper()
								return &rsacredentialsv1.RSACredentials{
									Type: rsacredentialsv1.VersionedType, PublicKeyPEMFile: aPub,
								}
							},
						},
						{
							name: "pem_signature_with_matching_credentials_pub_issuer_mismatch",
							build: func(t *testing.T) descruntime.Signature {
								t.Helper()
								s := signPEM(t, aPriv, aPub)
								s.Signature.Issuer = "cn=mismatch"
								return s
							},
							creds: func(t *testing.T) runtime.Typed {
								t.Helper()
								return &rsacredentialsv1.RSACredentials{
									Type: rsacredentialsv1.VersionedType, PublicKeyPEMFile: aPub,
								}
							},
							wantErr: "issuer mismatch: \"CN=mismatch\" does not match the subject \"CN=signer\" of the signing certificate",
						},
						{
							name: "pem_signature_with_mismatched_credentials_pub_fails",
							build: func(t *testing.T) descruntime.Signature {
								t.Helper()
								return signPEM(t, aPriv, aPub)
							},
							creds: func(t *testing.T) runtime.Typed {
								t.Helper()
								return &rsacredentialsv1.RSACredentials{
									Type: rsacredentialsv1.VersionedType, PublicKeyPEMFile: bPub,
								}
							},
							wantErr: "certificate signed by unknown authority",
						},
						{
							name: "pem_signature_full_chain_in_signature_root_in_credentials_ok",
							setup: func(t *testing.T) (descruntime.Signature, runtime.Typed) {
								t.Helper()
								c := buildChain(t)

								dir := t.TempDir()
								privPath := filepath.Join(dir, "leaf.key")
								writePEMFile(t, privPath, "RSA PRIVATE KEY", x509.MarshalPKCS1PrivateKey(c.leafKey))

								embedded := writeCertsPEM(t, dir, "embedded.pem", c.leaf, c.interm)

								cfg := v1alpha1.Config{
									SignatureAlgorithm:      alg,
									SignatureEncodingPolicy: v1alpha1.SignatureEncodingPolicyPEM,
								}
								si, err := h.Sign(t.Context(), d, &cfg, &rsacredentialsv1.RSACredentials{
									Type:              rsacredentialsv1.VersionedType,
									PrivateKeyPEMFile: privPath,
									PublicKeyPEMFile:  embedded,
								})
								require.NoError(t, err)

								rootDir := t.TempDir()
								rootPEM := writeCertsPEM(t, rootDir, "root.pem", c.root)

								return descruntime.Signature{Name: si.Issuer, Digest: d, Signature: si}, &rsacredentialsv1.RSACredentials{
									Type: rsacredentialsv1.VersionedType, PublicKeyPEMFile: rootPEM,
								}
							},
						},
						{
							// A signer must not embed a self-signed root CA in the signature —
							// root trust must come from the verifier's credentials only.
							name: "pem_signature_embedded_root_rejected",
							build: func(t *testing.T) descruntime.Signature {
								t.Helper()
								c := buildChain(t)

								dir := t.TempDir()
								privPath := filepath.Join(dir, "leaf.key")
								writePEMFile(t, privPath, "RSA PRIVATE KEY", x509.MarshalPKCS1PrivateKey(c.leafKey))

								// Embed full chain including the self-signed root.
								embedded := writeCertsPEM(t, dir, "embedded.pem", c.leaf, c.interm, c.root)

								cfg := v1alpha1.Config{
									SignatureAlgorithm:      alg,
									SignatureEncodingPolicy: v1alpha1.SignatureEncodingPolicyPEM,
								}
								si, err := h.Sign(t.Context(), d, &cfg, &rsacredentialsv1.RSACredentials{
									Type:              rsacredentialsv1.VersionedType,
									PrivateKeyPEMFile: privPath,
									PublicKeyPEMFile:  embedded,
								})
								require.NoError(t, err)

								return descruntime.Signature{Name: si.Issuer, Digest: d, Signature: si}
							},
							creds: func(t *testing.T) runtime.Typed {
								t.Helper()
								return nil
							},
							wantErr: "must not be embedded in the signature",
						},
						{
							// The signature Issuer field names the leaf's Subject, not the CA that
							// signed it: neither the specification nor OCM v1 accept the leaf's
							// X.509 Issuer, so a label claiming the intermediate must be rejected.
							name: "pem_signature_issuer_set_to_leaf_issuer_field_fails",
							setup: func(t *testing.T) (descruntime.Signature, runtime.Typed) {
								t.Helper()
								c := buildChain(t)

								dir := t.TempDir()
								privPath := filepath.Join(dir, "leaf.key")
								writePEMFile(t, privPath, "RSA PRIVATE KEY", x509.MarshalPKCS1PrivateKey(c.leafKey))
								// Root is NOT embedded — it will come from credentials.
								embedded := writeCertsPEM(t, dir, "embedded.pem", c.leaf, c.interm)

								cfg := v1alpha1.Config{
									SignatureAlgorithm:      alg,
									SignatureEncodingPolicy: v1alpha1.SignatureEncodingPolicyPEM,
								}
								si, err := h.Sign(t.Context(), d, &cfg, &rsacredentialsv1.RSACredentials{
									Type:              rsacredentialsv1.VersionedType,
									PrivateKeyPEMFile: privPath,
									PublicKeyPEMFile:  embedded,
								})
								require.NoError(t, err)

								rootPEM := writeCertsPEM(t, t.TempDir(), "root.pem", c.root)

								require.Equal(t, c.leaf.Issuer.String(), c.interm.Subject.String())
								sig := descruntime.Signature{
									Name:   c.leaf.Subject.String(),
									Digest: d,
									Signature: descruntime.SignatureInfo{
										Algorithm: si.Algorithm,
										MediaType: si.MediaType,
										Value:     si.Value,
										Issuer:    c.interm.Subject.String(),
									},
								}

								return sig, &rsacredentialsv1.RSACredentials{
									Type: rsacredentialsv1.VersionedType, PublicKeyPEMFile: rootPEM,
								}
							},
							wantErr: "issuer mismatch",
						},
						{
							// OCM v1 writes the Subject of the signing certificate into the
							// signature Issuer field, so a v1 certificate-chain signature must
							// verify even though the Subject differs from the leaf's X.509 Issuer.
							name: "pem_signature_issuer_matches_leaf_subject_field",
							setup: func(t *testing.T) (descruntime.Signature, runtime.Typed) {
								t.Helper()
								c := buildChain(t)

								dir := t.TempDir()
								privPath := filepath.Join(dir, "leaf.key")
								writePEMFile(t, privPath, "RSA PRIVATE KEY", x509.MarshalPKCS1PrivateKey(c.leafKey))
								// Root is NOT embedded — it will come from credentials.
								embedded := writeCertsPEM(t, dir, "embedded.pem", c.leaf, c.interm)

								cfg := v1alpha1.Config{
									SignatureAlgorithm:      alg,
									SignatureEncodingPolicy: v1alpha1.SignatureEncodingPolicyPEM,
								}
								si, err := h.Sign(t.Context(), d, &cfg, &rsacredentialsv1.RSACredentials{
									Type:              rsacredentialsv1.VersionedType,
									PrivateKeyPEMFile: privPath,
									PublicKeyPEMFile:  embedded,
								})
								require.NoError(t, err)

								rootPEM := writeCertsPEM(t, t.TempDir(), "root.pem", c.root)

								require.NotEqual(t, c.leaf.Subject.String(), c.leaf.Issuer.String())
								sig := descruntime.Signature{
									Name:   c.leaf.Subject.String(),
									Digest: d,
									Signature: descruntime.SignatureInfo{
										Algorithm: si.Algorithm,
										MediaType: si.MediaType,
										Value:     si.Value,
										Issuer:    c.leaf.Subject.String(),
									},
								}

								return sig, &rsacredentialsv1.RSACredentials{
									Type: rsacredentialsv1.VersionedType, PublicKeyPEMFile: rootPEM,
								}
							},
						},
						{
							// Setting the signature Issuer field to a DN that does not match the
							// leaf's Subject (here the root's Subject) must be rejected.
							name: "pem_signature_issuer_set_to_root_subject_fails",
							setup: func(t *testing.T) (descruntime.Signature, runtime.Typed) {
								t.Helper()
								c := buildChain(t)

								dir := t.TempDir()
								privPath := filepath.Join(dir, "leaf.key")
								writePEMFile(t, privPath, "RSA PRIVATE KEY", x509.MarshalPKCS1PrivateKey(c.leafKey))
								// Root is NOT embedded — it will come from credentials.
								embedded := writeCertsPEM(t, dir, "embedded.pem", c.leaf, c.interm)

								cfg := v1alpha1.Config{
									SignatureAlgorithm:      alg,
									SignatureEncodingPolicy: v1alpha1.SignatureEncodingPolicyPEM,
								}
								si, err := h.Sign(t.Context(), d, &cfg, &rsacredentialsv1.RSACredentials{
									Type:              rsacredentialsv1.VersionedType,
									PrivateKeyPEMFile: privPath,
									PublicKeyPEMFile:  embedded,
								})
								require.NoError(t, err)

								rootPEM := writeCertsPEM(t, t.TempDir(), "root.pem", c.root)

								sig := descruntime.Signature{
									Name:   c.leaf.Subject.String(),
									Digest: d,
									Signature: descruntime.SignatureInfo{
										Algorithm: si.Algorithm,
										MediaType: si.MediaType,
										Value:     si.Value,
										Issuer:    c.root.Subject.String(),
									},
								}

								return sig, &rsacredentialsv1.RSACredentials{
									Type: rsacredentialsv1.VersionedType, PublicKeyPEMFile: rootPEM,
								}
							},
							wantErr: "issuer mismatch",
						},
						{
							// an intermediate CA embedded in the chain
							// must NOT be trusted as a root anchor. Without a root in the chain
							// or credentials, verification must fail.
							name: "pem_signature_intermediate_not_trusted_as_root",
							build: func(t *testing.T) descruntime.Signature {
								t.Helper()
								c := buildChain(t)
								dir := t.TempDir()
								privPath := filepath.Join(dir, "leaf.key")
								writePEMFile(t, privPath, "RSA PRIVATE KEY", x509.MarshalPKCS1PrivateKey(c.leafKey))
								// Embed leaf + intermediate only — no root.
								embedded := writeCertsPEM(t, dir, "embedded.pem", c.leaf, c.interm)
								return signPEM(t, privPath, embedded)
							},
							// No credentials anchor either — interm must not be elevated to root.
							creds: func(t *testing.T) runtime.Typed {
								t.Helper()
								return nil
							},
							wantErr: "certificate signed by unknown authority",
						},
						{
							// A credentials anchor (root cert) does not make the anchor's Subject
							// a valid signature Issuer: the field must still name the leaf.
							name: "pem_signature_issuer_set_to_anchor_subject_fails",
							setup: func(t *testing.T) (descruntime.Signature, runtime.Typed) {
								t.Helper()
								c := buildChain(t)

								dir := t.TempDir()
								privPath := filepath.Join(dir, "leaf.key")
								writePEMFile(t, privPath, "RSA PRIVATE KEY", x509.MarshalPKCS1PrivateKey(c.leafKey))
								embedded := writeCertsPEM(t, dir, "embedded.pem", c.leaf, c.interm)

								cfg := v1alpha1.Config{
									SignatureAlgorithm:      alg,
									SignatureEncodingPolicy: v1alpha1.SignatureEncodingPolicyPEM,
								}
								si, err := h.Sign(t.Context(), d, &cfg, &rsacredentialsv1.RSACredentials{
									Type:              rsacredentialsv1.VersionedType,
									PrivateKeyPEMFile: privPath,
									PublicKeyPEMFile:  embedded,
								})
								require.NoError(t, err)

								rootDir := t.TempDir()
								rootPEM := writeCertsPEM(t, rootDir, "root.pem", c.root)

								sig := descruntime.Signature{
									Name:   c.leaf.Subject.String(),
									Digest: d,
									Signature: descruntime.SignatureInfo{
										Algorithm: si.Algorithm,
										MediaType: si.MediaType,
										Value:     si.Value,
										Issuer:    c.root.Subject.String(),
									},
								}

								return sig, &rsacredentialsv1.RSACredentials{
									Type: rsacredentialsv1.VersionedType, PublicKeyPEMFile: rootPEM,
								}
							},
							wantErr: "issuer mismatch",
						},
						{
							// build and creds use independent buildChain() calls, producing
							// certificates with different keys. The leaf in the signature was
							// signed by a different intermediate than the one in credentials,
							// so verification must fail even though the credential PEM contains
							// both an intermediate and a self-signed root.
							name: "pem_signature_leaf_only_cred_chain_mismatched_instances_fails",
							build: func(t *testing.T) descruntime.Signature {
								t.Helper()
								c := buildChain(t)
								dir := t.TempDir()
								privPath := filepath.Join(dir, "leaf.key")
								writePEMFile(t, privPath, "RSA PRIVATE KEY", x509.MarshalPKCS1PrivateKey(c.leafKey))
								leafOnly := writeCertsPEM(t, dir, "leaf.pem", c.leaf)
								return signPEM(t, privPath, leafOnly)
							},
							creds: func(t *testing.T) runtime.Typed {
								t.Helper()
								c := buildChain(t) // different chain — interm/root don't match the leaf above
								chainPath := writeCertsPEM(t, t.TempDir(), "chain.pem", c.interm, c.root)
								return &rsacredentialsv1.RSACredentials{
									Type: rsacredentialsv1.VersionedType, PublicKeyPEMFile: chainPath,
								}
							},
							wantErr: "certificate signed by unknown authority",
						},
						{
							// Credentials contain a multi-cert PEM [interm, root] from the same
							// chain as the signature. The handler routes the intermediate to the
							// intermediates pool and the self-signed root to the roots pool, so
							// the full path leaf→interm→root can be verified successfully.
							name: "pem_signature_leaf_only_cred_chain_interm_and_root_ok",
							setup: func(t *testing.T) (descruntime.Signature, runtime.Typed) {
								t.Helper()
								c := buildChain(t)
								dir := t.TempDir()
								privPath := filepath.Join(dir, "leaf.key")
								writePEMFile(t, privPath, "RSA PRIVATE KEY", x509.MarshalPKCS1PrivateKey(c.leafKey))
								leafOnly := writeCertsPEM(t, dir, "leaf.pem", c.leaf)

								cfg := v1alpha1.Config{
									SignatureAlgorithm:      alg,
									SignatureEncodingPolicy: v1alpha1.SignatureEncodingPolicyPEM,
								}
								si, err := h.Sign(t.Context(), d, &cfg, &rsacredentialsv1.RSACredentials{
									Type:              rsacredentialsv1.VersionedType,
									PrivateKeyPEMFile: privPath,
									PublicKeyPEMFile:  leafOnly,
								})
								require.NoError(t, err)

								rootPEM := writeCertsPEM(t, t.TempDir(), "chain.pem", c.interm, c.root)

								sig := descruntime.Signature{Name: si.Issuer, Digest: d, Signature: si}

								return sig, &rsacredentialsv1.RSACredentials{
									Type: rsacredentialsv1.VersionedType, PublicKeyPEMFile: rootPEM,
								}
							},
						},
						{
							// Credentials contain only a non-self-signed intermediate (no root).
							// The intermediate goes to the intermediates pool; no root exists
							// anywhere → verification must fail.
							name:  "pem_signature_cred_chain_interm_only_no_root_fails",
							build: buildLeafOnlyPEM,
							creds: func(t *testing.T) runtime.Typed {
								t.Helper()
								c := buildChain(t)
								intermOnly := writeCertsPEM(t, t.TempDir(), "interm.pem", c.interm)
								return &rsacredentialsv1.RSACredentials{
									Type: rsacredentialsv1.VersionedType, PublicKeyPEMFile: intermOnly,
								}
							},
							wantErr: "certificate signed by unknown authority",
						},
						{
							// A self-signed cert in credentials must be the last cert in the chain.
							// Placing it before a non-self-signed cert indicates a malformed chain.
							name:  "pem_signature_cred_chain_self_signed_not_last_fails",
							build: buildLeafOnlyPEM,
							creds: func(t *testing.T) runtime.Typed {
								t.Helper()
								c := buildChain(t)
								// Deliberately wrong order: [root, interm] — self-signed root is not last.
								badChain := writeCertsPEM(t, t.TempDir(), "bad.pem", c.root, c.interm)
								return &rsacredentialsv1.RSACredentials{
									Type: rsacredentialsv1.VersionedType, PublicKeyPEMFile: badChain,
								}
							},
							wantErr: "must be the last certificate in the credential chain",
						},
						{
							// The signature embeds only the leaf cert; credentials supply only
							// the root CA (not the intermediate). Because the intermediate that
							// signed the leaf is absent from both the embedded chain and
							// credentials, the path from leaf to root cannot be built and
							// verification must fail.
							name:  "pem_signature_leaf_only_signature_only_root_in_credentials_fails",
							build: buildLeafOnlyPEM,
							creds: func(t *testing.T) runtime.Typed {
								t.Helper()
								c := buildChain(t)
								rootPath := writeCertsPEM(t, t.TempDir(), "root.pem", c.root)
								return &rsacredentialsv1.RSACredentials{
									Type: rsacredentialsv1.VersionedType, PublicKeyPEMFile: rootPath,
								}
							},
							wantErr: "certificate signed by unknown authority",
						},
					}

					for _, tt := range tests {
						t.Run(tt.name, func(t *testing.T) {
							t.Parallel()
							var (
								sig   descruntime.Signature
								creds runtime.Typed
							)
							if tt.setup != nil {
								sig, creds = tt.setup(t)
							} else {
								sig, creds = tt.build(t), tt.creds(t)
							}
							err := h.Verify(t.Context(), sig, nil, creds)
							if tt.wantErr == "" {
								require.NoError(t, err)
								return
							}
							require.Error(t, err)
							require.Contains(t, err.Error(), tt.wantErr)
						})
					}
				})
			}
		})
	}
}

// Test_RSA_Credentials_Override_SystemRoots verifies the anchor isolation rules:
//   - Self-signed anchor in credentials: system roots are ignored entirely;
//     the chain must terminate at exactly that anchor.
//   - Non-self-signed cert in credentials: treated as an intermediate for path
//     building, never as a root anchor. Without a self-signed root, verification
//     falls back to system roots; if no system root covers the chain it fails.
func Test_RSA_Credentials_Override_SystemRoots(t *testing.T) {
	// Use a handler that has system roots loaded.
	h, err := New(v1alpha1.Scheme, true)
	if err != nil {
		t.Skipf("cannot load system roots: %v", err)
	}

	key := mustKey(t)
	cert := mustSelfSigned(t, "system-trusted-signer", key)
	dir := t.TempDir()
	privPath, chainPath := writeKeyAndChain(t, dir, key, cert)

	sum := sha256.Sum256([]byte("payload"))
	d := descruntime.Digest{HashAlgorithm: crypto.SHA256.String(), Value: hex.EncodeToString(sum[:])}

	cfg := v1alpha1.Config{
		SignatureAlgorithm:      v1alpha1.AlgorithmRSASSAPSS,
		SignatureEncodingPolicy: v1alpha1.SignatureEncodingPolicyPEM,
	}
	si, err := h.Sign(t.Context(), d, &cfg, &rsacredentialsv1.RSACredentials{
		Type:              rsacredentialsv1.VersionedType,
		PrivateKeyPEMFile: privPath,
		PublicKeyPEMFile:  chainPath,
	})
	require.NoError(t, err)
	sig := descruntime.Signature{Name: si.Issuer, Digest: d, Signature: si}

	// Self-signed anchor: correct cert succeeds.
	t.Run("self_signed_anchor_correct_succeeds", func(t *testing.T) {
		err := h.Verify(t.Context(), sig, nil, &rsacredentialsv1.RSACredentials{
			Type: rsacredentialsv1.VersionedType, PublicKeyPEMFile: chainPath,
		})
		require.NoError(t, err)
	})

	// Self-signed anchor: a different root in credentials must fail even though
	// system roots are loaded — a self-signed anchor isolates the root pool.
	t.Run("self_signed_anchor_wrong_cert_fails_despite_system_roots", func(t *testing.T) {
		otherKey := mustKey(t)
		otherCert := mustSelfSigned(t, "unrelated-root", otherKey)
		otherPath := writeCertsPEM(t, t.TempDir(), "other.pem", otherCert)

		err := h.Verify(t.Context(), sig, nil, &rsacredentialsv1.RSACredentials{
			Type: rsacredentialsv1.VersionedType, PublicKeyPEMFile: otherPath,
		})
		require.Error(t, err)
		require.Contains(t, err.Error(), "certificate verification failed")
	})

	// Non-self-signed certs in credentials are intermediates, not anchors.
	// Supplying only an intermediate (without a self-signed root) must not
	// allow the chain to terminate there — it still needs a root in the pool.
	t.Run("non_self_signed_credential_cert_is_intermediate_not_anchor", func(t *testing.T) {
		c := buildChain(t)

		leafDir := t.TempDir()
		leafPrivPath := filepath.Join(leafDir, "leaf.key")
		writePEMFile(t, leafPrivPath, "RSA PRIVATE KEY", x509.MarshalPKCS1PrivateKey(c.leafKey))
		// Embed only the leaf; interm and root come from credentials.
		leafOnly := writeCertsPEM(t, leafDir, "leaf.pem", c.leaf)

		leafSI, err := h.Sign(t.Context(), d, &cfg, &rsacredentialsv1.RSACredentials{
			Type:              rsacredentialsv1.VersionedType,
			PrivateKeyPEMFile: leafPrivPath,
			PublicKeyPEMFile:  leafOnly,
		})
		require.NoError(t, err)
		leafSig := descruntime.Signature{Name: leafSI.Issuer, Digest: d, Signature: leafSI}

		// Credentials supply [interm, root]: interm → intermediates pool,
		// root (self-signed, last) → isolated anchor. Must succeed.
		chainPath := writeCertsPEM(t, t.TempDir(), "chain.pem", c.interm, c.root)
		err = h.Verify(t.Context(), leafSig, nil, &rsacredentialsv1.RSACredentials{
			Type:             rsacredentialsv1.VersionedType,
			PublicKeyPEMFile: chainPath,
		})
		require.NoError(t, err)

		// Credentials supply only [interm] (no self-signed root). The intermediate
		// goes to the intermediates pool; no root exists to terminate the chain.
		// Must fail — a non-self-signed cert is never elevated to an anchor.
		// The system roots are the only anchors left, which require a signer
		// restriction before the chain is checked at all.
		intermPath := writeCertsPEM(t, t.TempDir(), "interm.pem", c.interm)
		err = h.Verify(t.Context(), leafSig, &v1alpha1.Config{CertificateSubject: "CN=" + c.leaf.Subject.CommonName}, &rsacredentialsv1.RSACredentials{
			Type:             rsacredentialsv1.VersionedType,
			PublicKeyPEMFile: intermPath,
		})
		require.Error(t, err)
		require.Contains(t, err.Error(), "certificate verification failed")
	})
}

func Test_RSA_Verify_ErrorPaths_BothAlgs(t *testing.T) {
	for _, alg := range []v1alpha1.SignatureAlgorithm{v1alpha1.AlgorithmRSASSAPSS, v1alpha1.AlgorithmRSASSAPKCS1V15} {
		t.Run(string(alg), func(t *testing.T) {
			h, err := New(v1alpha1.Scheme, false)
			require.NoError(t, err)

			// Keys and certs.
			key := mustKey(t)
			cert := mustSelfSigned(t, "cn=signer", key)
			dir := t.TempDir()
			privPath, chainPath := writeKeyAndChain(t, dir, key, cert)

			// Base digest.
			sum := sha256.Sum256([]byte("payload"))
			d := descruntime.Digest{HashAlgorithm: crypto.SHA256.String(), Value: hex.EncodeToString(sum[:])}

			// Sign a PEM signature that embeds the cert.
			cfgPEM := v1alpha1.Config{
				SignatureAlgorithm:      alg,
				SignatureEncodingPolicy: v1alpha1.SignatureEncodingPolicyPEM,
			}
			si, err := h.Sign(t.Context(), d, &cfgPEM, &rsacredentialsv1.RSACredentials{
				Type:              rsacredentialsv1.VersionedType,
				PrivateKeyPEMFile: privPath,
				PublicKeyPEMFile:  chainPath,
			})
			require.NoError(t, err)

			t.Run("missing public key for plain media", func(t *testing.T) {
				cfgPlain := v1alpha1.Config{
					SignatureAlgorithm:      alg,
					SignatureEncodingPolicy: v1alpha1.SignatureEncodingPolicyPlain,
				}
				plain, err := h.Sign(t.Context(), d, &cfgPlain, &rsacredentialsv1.RSACredentials{
					Type:              rsacredentialsv1.VersionedType,
					PrivateKeyPEMFile: privPath,
				})
				require.NoError(t, err)

				err = h.Verify(t.Context(), descruntime.Signature{Name: plain.Issuer, Digest: d, Signature: plain}, nil, nil)
				require.Error(t, err)
				require.Contains(t, err.Error(), "missing public key, required for plain RSA signatures")
			})

			t.Run("missing hash algorithm", func(t *testing.T) {
				s := descruntime.Signature{Name: si.Issuer, Digest: descruntime.Digest{HashAlgorithm: "", Value: d.Value}, Signature: si}
				err := h.Verify(t.Context(), s, nil, &rsacredentialsv1.RSACredentials{
					Type:             rsacredentialsv1.VersionedType,
					PublicKeyPEMFile: chainPath,
				})
				require.Error(t, err)
				require.Contains(t, err.Error(), "missing hash algorithm")
			})

			t.Run("missing digest value", func(t *testing.T) {
				s := descruntime.Signature{Name: si.Issuer, Digest: descruntime.Digest{HashAlgorithm: "sha256", Value: ""}, Signature: si}
				err := h.Verify(t.Context(), s, nil, &rsacredentialsv1.RSACredentials{
					Type:             rsacredentialsv1.VersionedType,
					PublicKeyPEMFile: chainPath,
				})
				require.Error(t, err)
				require.Contains(t, err.Error(), "missing digest value")
			})

			t.Run("unsupported hash algorithm", func(t *testing.T) {
				s := descruntime.Signature{Name: si.Issuer, Digest: descruntime.Digest{HashAlgorithm: "sha1", Value: d.Value}, Signature: si}
				err := h.Verify(t.Context(), s, nil, &rsacredentialsv1.RSACredentials{
					Type:             rsacredentialsv1.VersionedType,
					PublicKeyPEMFile: chainPath,
				})
				require.Error(t, err)
				require.Contains(t, err.Error(), "unsupported hash algorithm")
			})

			t.Run("hash name mapping accepts SHA-256", func(t *testing.T) {
				s := descruntime.Signature{Name: si.Issuer, Digest: descruntime.Digest{HashAlgorithm: "SHA-256", Value: d.Value}, Signature: si}
				err := h.Verify(t.Context(), s, nil, &rsacredentialsv1.RSACredentials{
					Type:             rsacredentialsv1.VersionedType,
					PublicKeyPEMFile: chainPath,
				})
				require.NoError(t, err)
			})

			t.Run("tampered digest causes verification error", func(t *testing.T) {
				sum2 := sha256.Sum256([]byte("different"))
				d2 := descruntime.Digest{HashAlgorithm: crypto.SHA256.String(), Value: hex.EncodeToString(sum2[:])}
				err := h.Verify(t.Context(), descruntime.Signature{Name: si.Issuer, Digest: d2, Signature: si}, nil, &rsacredentialsv1.RSACredentials{
					Type:             rsacredentialsv1.VersionedType,
					PublicKeyPEMFile: chainPath,
				})
				require.Error(t, err)
				require.Contains(t, err.Error(), "verification error")
			})

			t.Run("PEM with no certificate chain", func(t *testing.T) {
				// Remove all CERTIFICATE blocks from the signed PEM.
				pemOnlySig := stripCertBlocks(si.Value)
				err := h.Verify(t.Context(), descruntime.Signature{
					Digest: d, Signature: descruntime.SignatureInfo{
						Algorithm: si.Algorithm,
						MediaType: si.MediaType,
						Value:     pemOnlySig,
					},
				}, nil, &rsacredentialsv1.RSACredentials{
					Type:             rsacredentialsv1.VersionedType,
					PublicKeyPEMFile: chainPath,
				})
				require.Error(t, err)
				require.Contains(t, err.Error(), "invalid certificate format (expected \"CERTIFICATE\" PEM block)")
			})

			t.Run("PEM with mismatched Algorithm header", func(t *testing.T) {
				bad := strings.Replace(si.Value, string("Algorithm: "+alg), "Algorithm: ED25519", 1)
				err := h.Verify(t.Context(), descruntime.Signature{
					Name:   si.Issuer,
					Digest: d, Signature: descruntime.SignatureInfo{
						Algorithm: si.Algorithm,
						MediaType: si.MediaType,
						Value:     bad,
					},
				}, nil, &rsacredentialsv1.RSACredentials{
					Type:             rsacredentialsv1.VersionedType,
					PublicKeyPEMFile: chainPath,
				})
				require.Error(t, err)
				require.Contains(t, err.Error(), "invalid algorithm")
			})

			t.Run("issuer match succeeds when issuer matches leaf cert subject", func(t *testing.T) {
				s := descruntime.Signature{Name: si.Issuer, Digest: d, Signature: si}
				s.Signature.Issuer = cert.Subject.String()
				err := h.Verify(t.Context(), s, nil, &rsacredentialsv1.RSACredentials{
					Type:             rsacredentialsv1.VersionedType,
					PublicKeyPEMFile: chainPath,
				})
				require.NoError(t, err)
			})

			t.Run("unsupported media type", func(t *testing.T) {
				s := descruntime.Signature{
					Digest: d,
					Signature: descruntime.SignatureInfo{
						Algorithm: string(alg),
						MediaType: "application/unknown",
						Value:     "deadbeef",
					},
				}
				err := h.Verify(t.Context(), s, nil, nil)
				require.Error(t, err)
				require.Contains(t, err.Error(), "unsupported media type")
			})
		})
	}
}

func Test_RSA_Identity(t *testing.T) {
	h, err := New(v1alpha1.Scheme, false)
	require.NoError(t, err)

	d := descruntime.Digest{HashAlgorithm: "sha256", Value: "00"} // value irrelevant for identity

	t.Run("GetSigningCredentialConsumerIdentity", func(t *testing.T) {
		for _, alg := range []v1alpha1.SignatureAlgorithm{v1alpha1.AlgorithmRSASSAPSS, v1alpha1.AlgorithmRSASSAPKCS1V15} {
			t.Run(string(alg), func(t *testing.T) {
				cfg := v1alpha1.Config{
					SignatureAlgorithm:      alg,
					SignatureEncodingPolicy: v1alpha1.SignatureEncodingPolicyPlain,
				}
				id, err := h.GetSigningCredentialConsumerIdentity(t.Context(), "sigA", d, &cfg)
				require.NoError(t, err)
				require.Equal(t, string(alg), id[identityv1.IdentityAttributeAlgorithm])
				require.Equal(t, "sigA", id[identityv1.IdentityAttributeSignature])
			})
		}
	})

	t.Run("GetVerifyingCredentialConsumerIdentity", func(t *testing.T) {
		type tc struct {
			name string
			sig  descruntime.Signature
			want string // expected algorithm attribute (may be "")
		}
		tests := []tc{
			{
				name: "plain_pss_algorithm_set",
				sig: descruntime.Signature{
					Name:   "pss-plain",
					Digest: descruntime.Digest{HashAlgorithm: "sha256", Value: "aa"},
					Signature: descruntime.SignatureInfo{
						Algorithm: string(v1alpha1.AlgorithmRSASSAPSS),
						MediaType: v1alpha1.MediaTypePlainRSASSAPSS,
						Value:     "deadbeef",
					},
				},
				want: string(v1alpha1.AlgorithmRSASSAPSS),
			},
			{
				name: "plain_pkcs1_infer_algorithm_from_media_when_empty",
				sig: descruntime.Signature{
					Name:   "pkcs1-plain",
					Digest: descruntime.Digest{HashAlgorithm: "sha256", Value: "bb"},
					Signature: descruntime.SignatureInfo{
						MediaType: v1alpha1.MediaTypePlainRSASSAPKCS1V15,
						Value:     "deadbeef",
					},
				},
				want: string(v1alpha1.AlgorithmRSASSAPKCS1V15),
			},
		}

		for _, tt := range tests {
			t.Run(tt.name, func(t *testing.T) {
				id, err := h.GetVerifyingCredentialConsumerIdentity(t.Context(), tt.sig, nil)
				require.NoError(t, err)
				require.Equal(t, tt.want, id[identityv1.IdentityAttributeAlgorithm])
				require.Equal(t, tt.sig.Name, id[identityv1.IdentityAttributeSignature])
			})
		}
	})

	t.Run("GetVerifyingCredentialConsumerIdentity_PEM_awareness", func(t *testing.T) {
		// helper to build a minimal SIGNATURE PEM for a given algorithm
		newPEM := func(t *testing.T, alg string) string {
			t.Helper()
			cert := mustSelfSigned(t, "cn=signer", mustKey(t))
			// dummy bytes, no chain needed for identity parsing
			return string(internalpem.SignatureBytesToPem(alg, []byte{0x01}, cert))
		}
		tests := []struct {
			name    string
			sig     descruntime.Signature
			wantAlg string
			wantErr string
		}{
			{
				name: "pem_pss_declared_matches",
				sig: descruntime.Signature{
					Name:   "pem-pss",
					Digest: d,
					Signature: descruntime.SignatureInfo{
						Algorithm: string(v1alpha1.AlgorithmRSASSAPSS),
						MediaType: v1alpha1.MediaTypePEM,
						Value:     newPEM(t, string(v1alpha1.AlgorithmRSASSAPSS)),
					},
				},
				wantAlg: string(v1alpha1.AlgorithmRSASSAPSS),
			},
			{
				name: "pem_pkcs1_declared_matches",
				sig: descruntime.Signature{
					Name:   "pem-pkcs1",
					Digest: d,
					Signature: descruntime.SignatureInfo{
						Algorithm: string(v1alpha1.AlgorithmRSASSAPKCS1V15),
						MediaType: v1alpha1.MediaTypePEM,
						Value:     newPEM(t, string(v1alpha1.AlgorithmRSASSAPKCS1V15)),
					},
				},
				wantAlg: string(v1alpha1.AlgorithmRSASSAPKCS1V15),
			},
			{
				name: "pem_declared_empty_uses_pem_alg",
				sig: descruntime.Signature{
					Name:   "pem-empty-declared",
					Digest: d,
					Signature: descruntime.SignatureInfo{
						Algorithm: "",
						MediaType: v1alpha1.MediaTypePEM,
						Value:     newPEM(t, string(v1alpha1.AlgorithmRSASSAPSS)),
					},
				},
				wantAlg: string(v1alpha1.AlgorithmRSASSAPSS),
			},
			{
				name: "pem_declared_mismatch_errors",
				sig: descruntime.Signature{
					Name:   "pem-mismatch",
					Digest: d,
					Signature: descruntime.SignatureInfo{
						Algorithm: string(v1alpha1.AlgorithmRSASSAPSS),
						MediaType: v1alpha1.MediaTypePEM,
						Value:     newPEM(t, string(v1alpha1.AlgorithmRSASSAPKCS1V15)),
					},
				},
				wantErr: "algorithm mismatch",
			},
			{
				name: "pem_invalid_parse_error",
				sig: descruntime.Signature{
					Name:   "pem-invalid",
					Digest: d,
					Signature: descruntime.SignatureInfo{
						Algorithm: string(v1alpha1.AlgorithmRSASSAPSS),
						MediaType: v1alpha1.MediaTypePEM,
						Value:     "-----BEGIN SIGNATURE-----\nnot-pem\n-----END SIGNATURE-----",
					},
				},
				wantErr: "parse pem signature",
			},
		}

		for _, tt := range tests {
			t.Run(tt.name, func(t *testing.T) {
				id, err := h.GetVerifyingCredentialConsumerIdentity(t.Context(), tt.sig, nil)
				if tt.wantErr != "" {
					require.Error(t, err)
					require.Contains(t, err.Error(), tt.wantErr)
					return
				}
				require.NoError(t, err)
				require.Equal(t, tt.wantAlg, id[identityv1.IdentityAttributeAlgorithm])
				require.Equal(t, tt.sig.Name, id[identityv1.IdentityAttributeSignature])
			})
		}
	})
}

func Test_RSA_Verify_TrustedSigningTime(t *testing.T) {
	h, err := New(v1alpha1.Scheme, false)
	require.NoError(t, err)

	key := mustKey(t)
	cert := mustSelfSigned(t, "expiring-signer", key)
	privPath, chainPath := writeKeyAndChain(t, t.TempDir(), key, cert)

	d := digestHex(crypto.SHA256, []byte("payload"))
	si, err := h.Sign(t.Context(), d, &v1alpha1.Config{
		SignatureAlgorithm:      v1alpha1.AlgorithmRSASSAPSS,
		SignatureEncodingPolicy: v1alpha1.SignatureEncodingPolicyPEM,
	}, &rsacredentialsv1.RSACredentials{
		Type:              rsacredentialsv1.VersionedType,
		PrivateKeyPEMFile: privPath,
		PublicKeyPEMFile:  chainPath,
	})
	require.NoError(t, err)
	sig := descruntime.Signature{Name: si.Issuer, Digest: d, Signature: si}

	// Verify after the signing certificate has expired.
	h.now = func() time.Time { return cert.NotAfter.Add(time.Hour) }

	tests := []struct {
		name        string
		trustedTime *time.Time
		creds       runtime.Typed
		wantErr     bool
	}{
		{
			name:    "expired certificate without trusted signing time fails",
			creds:   &rsacredentialsv1.RSACredentials{Type: rsacredentialsv1.VersionedType, PublicKeyPEMFile: chainPath},
			wantErr: true,
		},
		{
			name:        "trusted signing time within certificate validity verifies",
			trustedTime: new(cert.NotBefore.Add(time.Minute)),
			creds:       &rsacredentialsv1.RSACredentials{Type: rsacredentialsv1.VersionedType, PublicKeyPEMFile: chainPath},
		},
		{
			name:        "trusted signing time after certificate expiry fails",
			trustedTime: new(cert.NotAfter.Add(time.Minute)),
			creds:       &rsacredentialsv1.RSACredentials{Type: rsacredentialsv1.VersionedType, PublicKeyPEMFile: chainPath},
			wantErr:     true,
		},
		{
			name: "verified time supplied as credential property is ignored",
			creds: &credentialsv1.DirectCredentials{
				Type: runtime.NewVersionedType(credentialsv1.CredentialsType, credentialsv1.Version),
				Properties: map[string]string{
					"publicKeyPEMFile":  chainPath,
					"tsa_verified_time": cert.NotBefore.Add(time.Minute).Format(time.RFC3339),
				},
			},
			wantErr: true,
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			r := require.New(t)
			ctx := t.Context()
			if tc.trustedTime != nil {
				ctx = signing.WithTrustedSigningTime(ctx, *tc.trustedTime)
			}
			err := h.Verify(ctx, sig, nil, tc.creds)
			if tc.wantErr {
				r.ErrorContains(err, "certificate verification failed")
				return
			}
			r.NoError(err)
		})
	}
}

func digestHex(algorithm crypto.Hash, b []byte) descruntime.Digest {
	h := algorithm.New()
	h.Write(b)
	hashSum := h.Sum(nil)
	return descruntime.Digest{HashAlgorithm: algorithm.String(), Value: hex.EncodeToString(hashSum)}
}

func mustKey(t *testing.T) *rsa.PrivateKey {
	t.Helper()
	k, err := rsa.GenerateKey(rand.Reader, 2048)
	require.NoError(t, err)
	return k
}

func mustSelfSigned(t *testing.T, cn string, key *rsa.PrivateKey) *x509.Certificate {
	t.Helper()
	tmpl := &x509.Certificate{
		SerialNumber:          mustRand128(t),
		Subject:               pkix.Name{CommonName: cn},
		NotBefore:             time.Now().Add(-time.Hour),
		NotAfter:              time.Now().Add(24 * time.Hour),
		KeyUsage:              x509.KeyUsageDigitalSignature | x509.KeyUsageKeyEncipherment | x509.KeyUsageCertSign | x509.KeyUsageCRLSign,
		BasicConstraintsValid: true,
		IsCA:                  true,
	}
	der, err := x509.CreateCertificate(rand.Reader, tmpl, tmpl, &key.PublicKey, key)
	require.NoError(t, err)
	cert, err := x509.ParseCertificate(der)
	require.NoError(t, err)
	return cert
}

func mustRand128(t *testing.T) *big.Int {
	t.Helper()
	n, err := rand.Int(rand.Reader, new(big.Int).Lsh(big.NewInt(1), 128))
	require.NoError(t, err)
	return n
}

func writePEMFile(t *testing.T, path, typ string, der []byte) {
	t.Helper()
	require.NoError(t, os.WriteFile(path, pem.EncodeToMemory(&pem.Block{Type: typ, Bytes: der}), 0o600))
}

func writeKeyAndChain(t *testing.T, dir string, priv *rsa.PrivateKey, chain ...*x509.Certificate) (privPath, chainPath string) {
	t.Helper()
	privPath = filepath.Join(dir, "key.pem")
	writePEMFile(t, privPath, "RSA PRIVATE KEY", x509.MarshalPKCS1PrivateKey(priv))
	chainPath = writeCertsPEM(t, dir, "chain.pem", chain...)
	return
}

func writePKCS8PrivateKeyPEM(t *testing.T, dir string, key *rsa.PrivateKey) string {
	t.Helper()
	der, err := x509.MarshalPKCS8PrivateKey(key)
	require.NoError(t, err)
	p := filepath.Join(dir, "key_pkcs8.pem")
	writePEMFile(t, p, "PRIVATE KEY", der)
	return p
}

func issueCert(t *testing.T, parent *x509.Certificate, parentKey *rsa.PrivateKey, subjectcn string, isCA bool, pub *rsa.PublicKey) *x509.Certificate {
	t.Helper()
	tmpl := &x509.Certificate{
		SerialNumber:          mustRand128(t),
		Subject:               pkix.Name{CommonName: subjectcn},
		NotBefore:             time.Now().Add(-time.Hour),
		NotAfter:              time.Now().Add(7 * 24 * time.Hour),
		KeyUsage:              x509.KeyUsageDigitalSignature,
		BasicConstraintsValid: isCA,
		IsCA:                  isCA,
	}
	if isCA {
		tmpl.KeyUsage |= x509.KeyUsageCertSign | x509.KeyUsageCRLSign
	}
	if parent == nil {
		parent = tmpl
	}
	if parentKey == nil {
		parentKey = mustKey(t)
		if pub == nil {
			pub = &parentKey.PublicKey
		}
	}
	if pub == nil {
		priv := mustKey(t)
		pub = &priv.PublicKey
	}
	der, err := x509.CreateCertificate(rand.Reader, tmpl, parent, pub, parentKey)
	require.NoError(t, err)
	cert, err := x509.ParseCertificate(der)
	require.NoError(t, err)
	return cert
}

type chain struct {
	root, interm, leaf          *x509.Certificate
	rootKey, intermKey, leafKey *rsa.PrivateKey
}

func buildChain(t *testing.T) chain {
	t.Helper()
	rootKey := mustKey(t)
	// Self-sign the root with rootKey so CheckSignatureFrom(root) passes.
	root := issueCert(t, nil, rootKey, "cn=root", true, &rootKey.PublicKey)

	intermKey := mustKey(t)
	interm := issueCert(t, root, rootKey, "cn=intermediate", true, &intermKey.PublicKey)

	leafKey := mustKey(t)
	leaf := issueCert(t, interm, intermKey, "cn=leaf", false, &leafKey.PublicKey)

	return chain{root, interm, leaf, rootKey, intermKey, leafKey}
}

func writeCertsPEM(t *testing.T, dir, name string, certs ...*x509.Certificate) string {
	t.Helper()
	var blob []byte
	for _, c := range certs {
		blob = append(blob, pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: c.Raw})...)
	}
	p := filepath.Join(dir, name)
	require.NoError(t, os.WriteFile(p, blob, 0o600))
	return p
}

func writePKIXPublicKeyPEM(t *testing.T, dir string, pub *rsa.PublicKey) string {
	t.Helper()
	der, err := x509.MarshalPKIXPublicKey(pub)
	require.NoError(t, err)
	p := filepath.Join(dir, "pub_pkix.pem")
	writePEMFile(t, p, "PUBLIC KEY", der)
	return p
}

func writePKCS1PublicKeyPEM(t *testing.T, dir string, pub *rsa.PublicKey) string {
	t.Helper()
	der := x509.MarshalPKCS1PublicKey(pub)
	p := filepath.Join(dir, "pub_pkcs1.pem")
	writePEMFile(t, p, "RSA PUBLIC KEY", der)
	return p
}

func stripCertBlocks(pemWithChain string) string {
	var out []string
	inCert := false
	for line := range strings.SplitSeq(pemWithChain, "\n") {
		switch line {
		case "-----BEGIN CERTIFICATE-----":
			inCert = true
			continue
		case "-----END CERTIFICATE-----":
			inCert = false
			continue
		}
		if !inCert {
			out = append(out, line)
		}
	}
	return strings.Join(out, "\n")
}

func Test_RSA_Sign_PEM_Records_Issuer(t *testing.T) {
	h, err := New(v1alpha1.Scheme, false)
	require.NoError(t, err)
	d := digestHex(crypto.SHA256, []byte("hello world"))
	c := buildChain(t)
	rootPath := writeCertsPEM(t, t.TempDir(), "root.pem", c.root)

	oidEmail := []int{1, 2, 840, 113549, 1, 9, 1}
	oidUID := []int{0, 9, 2342, 19200300, 100, 1, 1}

	// OCM v1 records the same pkix.Name.String() value, so verifying these also
	// covers v1-signed issuers, including escaped trailing spaces.
	tests := []struct {
		name       string
		subject    pkix.Name
		wantIssuer string
	}{
		{name: "plain", subject: pkix.Name{CommonName: "leaf"}, wantIssuer: "CN=leaf"},
		{name: "specials", subject: pkix.Name{CommonName: `a,b+c="d"\e<f>;#g `, Organization: []string{"Acme, Inc."}}, wantIssuer: `CN=a\,b\+c=\"d\"\\e\<f\>\;#g\ ,O=Acme\, Inc.`},
		{name: "unicode", subject: pkix.Name{CommonName: "Jürgen 署名"}, wantIssuer: "CN=Jürgen 署名"},
		{name: "serial and multi OU", subject: pkix.Name{CommonName: "x", SerialNumber: "42", OrganizationalUnit: []string{"a", "b"}}, wantIssuer: "SERIALNUMBER=42,CN=x,OU=a+OU=b"},
		{name: "street and postal", subject: pkix.Name{CommonName: "x", StreetAddress: []string{"Main St 1"}, PostalCode: []string{"12345"}, Country: []string{"DE"}}, wantIssuer: "CN=x,POSTALCODE=12345,STREET=Main St 1,C=DE"},
		{name: "emailAddress", subject: pkix.Name{CommonName: "x", ExtraNames: []pkix.AttributeTypeAndValue{{Type: oidEmail, Value: "a@b.c"}}}, wantIssuer: "CN=x,1.2.840.113549.1.9.1=a@b.c"},
		{name: "uid", subject: pkix.Name{CommonName: "x", ExtraNames: []pkix.AttributeTypeAndValue{{Type: oidUID, Value: "jdoe"}}}, wantIssuer: "CN=x,0.9.2342.19200300.100.1.1=jdoe"},
		{name: "trailing space CN", subject: pkix.Name{CommonName: "signer "}, wantIssuer: `CN=signer\ `},
		{name: "two trailing spaces CN", subject: pkix.Name{CommonName: "signer  "}, wantIssuer: `CN=signer \ `},
		{name: "trailing space last RDN", subject: pkix.Name{CommonName: "signer", Country: []string{"DE "}}, wantIssuer: `CN=signer,C=DE\ `},
		{name: "trailing non-breaking space CN", subject: pkix.Name{CommonName: "signer\u00a0"}, wantIssuer: "CN=signer\u00a0"},
		{name: "trailing tab CN", subject: pkix.Name{CommonName: "signer\t"}, wantIssuer: "CN=signer\t"},
		{name: "non-string attribute is omitted", subject: pkix.Name{CommonName: "x", ExtraNames: []pkix.AttributeTypeAndValue{{Type: []int{1, 2, 3, 4}, Value: 42}}}},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			leafKey := mustKey(t)
			tmpl := &x509.Certificate{
				SerialNumber: mustRand128(t),
				Subject:      tc.subject,
				NotBefore:    time.Now().Add(-time.Hour),
				NotAfter:     time.Now().Add(24 * time.Hour),
				KeyUsage:     x509.KeyUsageDigitalSignature,
			}
			der, err := x509.CreateCertificate(rand.Reader, tmpl, c.interm, &leafKey.PublicKey, c.intermKey)
			require.NoError(t, err)
			leaf, err := x509.ParseCertificate(der)
			require.NoError(t, err)

			dir := t.TempDir()
			privPath := filepath.Join(dir, "leaf.key")
			writePEMFile(t, privPath, "RSA PRIVATE KEY", x509.MarshalPKCS1PrivateKey(leafKey))
			creds := &rsacredentialsv1.RSACredentials{
				Type:              rsacredentialsv1.VersionedType,
				PrivateKeyPEMFile: privPath,
				PublicKeyPEMFile:  writeCertsPEM(t, dir, "chain.pem", leaf, c.interm),
			}

			si, err := h.Sign(t.Context(), d, &v1alpha1.Config{
				SignatureAlgorithm:      v1alpha1.AlgorithmRSASSAPSS,
				SignatureEncodingPolicy: v1alpha1.SignatureEncodingPolicyPEM,
			}, creds)
			require.NoError(t, err)
			require.Equal(t, tc.wantIssuer, si.Issuer)

			// The signature is named after its signer. Without a recorded issuer,
			// the plain common name of these subjects is enough.
			name := si.Issuer
			if name == "" {
				name = "CN=" + tc.subject.CommonName
			}
			require.NoError(t, h.Verify(t.Context(), descruntime.Signature{Name: name, Digest: d, Signature: si}, nil,
				&rsacredentialsv1.RSACredentials{Type: rsacredentialsv1.VersionedType, PublicKeyPEMFile: rootPath}))
		})
	}

	t.Run("plain leaves issuer empty", func(t *testing.T) {
		dir := t.TempDir()
		privPath := filepath.Join(dir, "leaf.key")
		writePEMFile(t, privPath, "RSA PRIVATE KEY", x509.MarshalPKCS1PrivateKey(c.leafKey))
		si, err := h.Sign(t.Context(), d, &v1alpha1.Config{
			SignatureAlgorithm:      v1alpha1.AlgorithmRSASSAPSS,
			SignatureEncodingPolicy: v1alpha1.SignatureEncodingPolicyPlain,
		}, &rsacredentialsv1.RSACredentials{
			Type:              rsacredentialsv1.VersionedType,
			PrivateKeyPEMFile: privPath,
			PublicKeyPEMFile:  writeCertsPEM(t, dir, "chain.pem", c.leaf, c.interm),
		})
		require.NoError(t, err)
		require.Empty(t, si.Issuer)
	})
}

func Test_RSA_Verify_PEM_Issuer(t *testing.T) {
	tests := []struct {
		name    string
		subject pkix.Name
		san     []string
		issuer  string
		wantErr string
	}{
		{
			name:    "covering issuer accepted for a subject with a common name",
			subject: pkix.Name{CommonName: "build-bot", Organization: []string{"Acme"}},
			issuer:  "CN=build-bot,O=Acme,OU=Engineering",
		},
		{
			name: "covering issuer may omit subject attributes without a dedicated name field",
			subject: pkix.Name{CommonName: "build-bot", Organization: []string{"Acme"}, ExtraNames: []pkix.AttributeTypeAndValue{
				{Type: []int{1, 2, 840, 113549, 1, 9, 1}, Value: "a@b.c"},
				{Type: []int{0, 9, 2342, 19200300, 100, 1, 1}, Value: "jdoe"},
				{Type: []int{0, 9, 2342, 19200300, 100, 1, 25}, Value: "example"},
			}},
			issuer: "CN=build-bot,O=Acme",
		},
		{
			name:    "exact issuer accepted for a subject without a common name",
			subject: pkix.Name{Organization: []string{"Acme"}},
			issuer:  "O=Acme",
		},
		{
			name:    "covering issuer rejected for a subject without a common name",
			subject: pkix.Name{Organization: []string{"Acme"}},
			issuer:  "CN=OCM Release Signing Key,O=Acme",
			wantErr: "issuer mismatch",
		},
		{
			name:    "issuer with an unknown attribute keyword rejected",
			subject: pkix.Name{Organization: []string{"Acme"}},
			issuer:  "commonName=OCM Release Signing Key,O=Acme",
			wantErr: `unknown attribute "commonName"`,
		},
		{
			name:    "issuer without the escaped trailing space rejected",
			subject: pkix.Name{CommonName: "signer "},
			issuer:  "CN=signer",
			wantErr: "issuer mismatch",
		},
		{
			name:    "any issuer rejected for an empty subject",
			subject: pkix.Name{},
			san:     []string{"build-bot.example"},
			issuer:  "CN=OCM Release Signing Key,O=Trusted Release Org",
			wantErr: "issuer mismatch",
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			r := require.New(t)
			sig, creds := signWithLeafSubject(t, tc.subject, tc.san)
			sig.Signature.Issuer = tc.issuer
			h, err := New(v1alpha1.Scheme, false)
			r.NoError(err)

			// Any signer is accepted so that only the issuer label is checked.
			err = h.Verify(t.Context(), sig, &v1alpha1.Config{CertificateSubjectRegexp: ".*"}, creds)
			if tc.wantErr != "" {
				r.ErrorContains(err, tc.wantErr)
				return
			}
			r.NoError(err)
		})
	}
}

// signWithLeafSubject signs as PEM with a leaf of the given subject under a
// fresh chain and returns the signature and root-only verify credentials.
func signWithLeafSubject(t *testing.T, subject pkix.Name, san []string) (descruntime.Signature, *rsacredentialsv1.RSACredentials) {
	t.Helper()
	r := require.New(t)
	c := buildChain(t)
	leafKey := mustKey(t)
	der, err := x509.CreateCertificate(rand.Reader, &x509.Certificate{
		SerialNumber: mustRand128(t),
		Subject:      subject,
		DNSNames:     san,
		NotBefore:    time.Now().Add(-time.Hour),
		NotAfter:     time.Now().Add(24 * time.Hour),
		KeyUsage:     x509.KeyUsageDigitalSignature,
	}, c.interm, &leafKey.PublicKey, c.intermKey)
	r.NoError(err)
	leaf, err := x509.ParseCertificate(der)
	r.NoError(err)

	h, err := New(v1alpha1.Scheme, false)
	r.NoError(err)
	dir := t.TempDir()
	privPath := filepath.Join(dir, "leaf.key")
	writePEMFile(t, privPath, "RSA PRIVATE KEY", x509.MarshalPKCS1PrivateKey(leafKey))
	d := digestHex(crypto.SHA256, []byte("hello world"))
	si, err := h.Sign(t.Context(), d, &v1alpha1.Config{
		SignatureAlgorithm:      v1alpha1.AlgorithmRSASSAPSS,
		SignatureEncodingPolicy: v1alpha1.SignatureEncodingPolicyPEM,
	}, &rsacredentialsv1.RSACredentials{
		Type:              rsacredentialsv1.VersionedType,
		PrivateKeyPEMFile: privPath,
		PublicKeyPEMFile:  writeCertsPEM(t, dir, "chain.pem", leaf, c.interm),
	})
	r.NoError(err)
	return descruntime.Signature{Name: si.Issuer, Digest: d, Signature: si}, &rsacredentialsv1.RSACredentials{
		Type:             rsacredentialsv1.VersionedType,
		PublicKeyPEMFile: writeCertsPEM(t, t.TempDir(), "root.pem", c.root),
	}
}

func Test_RSA_Verify_PEM_SignerRestriction(t *testing.T) {
	subject := pkix.Name{
		CommonName:         "release-bot-1",
		Organization:       []string{"Acme"},
		OrganizationalUnit: []string{"Release"},
		Country:            []string{"DE"},
		ExtraNames:         []pkix.AttributeTypeAndValue{{Type: []int{1, 2, 840, 113549, 1, 9, 1}, Value: "bot@acme.example"}},
	}
	tests := []struct {
		name    string
		cfg     v1alpha1.Config
		wantErr string
	}{
		{name: "no restriction"},
		{
			name: "full subject",
			cfg:  v1alpha1.Config{CertificateSubject: "CN=release-bot-1,OU=Release,O=Acme,C=DE,emailAddress=bot@acme.example"},
		},
		{
			name: "attributes in a different order",
			cfg:  v1alpha1.Config{CertificateSubject: "C=DE,O=Acme,CN=release-bot-1"},
		},
		{
			name: "partial subject accepts every certificate that carries it",
			cfg:  v1alpha1.Config{CertificateSubject: "O=Acme"},
		},
		{
			name:    "other common name",
			cfg:     v1alpha1.Config{CertificateSubject: "CN=release-bot-2,O=Acme"},
			wantErr: `does not match certificateSubject "CN=release-bot-2,O=Acme"`,
		},
		{
			name:    "attribute the subject lacks",
			cfg:     v1alpha1.Config{CertificateSubject: "O=Acme,L=Berlin"},
			wantErr: "does not match certificateSubject",
		},
		{
			name:    "other email address",
			cfg:     v1alpha1.Config{CertificateSubject: "O=Acme,emailAddress=evil@acme.example"},
			wantErr: "missing extra attribute",
		},
		{
			name: "anchored regexp",
			cfg:  v1alpha1.Config{CertificateSubjectRegexp: `^CN=release-bot-\d+,OU=Release,O=Acme,C=DE,1\.2\.840\.113549\.1\.9\.1=bot@acme\.example$`},
		},
		{
			name:    "regexp must match the whole subject",
			cfg:     v1alpha1.Config{CertificateSubjectRegexp: `O=Acme`},
			wantErr: "does not match certificateSubjectRegexp",
		},
		{
			name:    "regexp mismatch",
			cfg:     v1alpha1.Config{CertificateSubjectRegexp: `^CN=release-bot-\d+,O=Evil`},
			wantErr: "does not match certificateSubjectRegexp",
		},
		{
			name:    "both set",
			cfg:     v1alpha1.Config{CertificateSubject: "O=Acme", CertificateSubjectRegexp: "O=Acme"},
			wantErr: "mutually exclusive",
		},
		{
			name:    "invalid regexp",
			cfg:     v1alpha1.Config{CertificateSubjectRegexp: "CN=("},
			wantErr: "compile certificateSubjectRegexp",
		},
		{
			name:    "malformed attribute is rejected instead of dropped",
			cfg:     v1alpha1.Config{CertificateSubject: "O=Acme,release-bot-1"},
			wantErr: `missing '=' in AVA "release-bot-1"`,
		},
		{
			name:    "bare name is rejected",
			cfg:     v1alpha1.Config{CertificateSubject: "release-bot-1"},
			wantErr: "parse certificateSubject",
		},
		{
			name:    "unknown attribute",
			cfg:     v1alpha1.Config{CertificateSubject: "commonName=release-bot-1"},
			wantErr: `unknown attribute "commonName"`,
		},
		{
			name:    "subject without a value",
			cfg:     v1alpha1.Config{CertificateSubject: "CN="},
			wantErr: `empty value in AVA "CN="`,
		},
		{
			name:    "empty common name is rejected instead of skipped",
			cfg:     v1alpha1.Config{CertificateSubject: "CN=,O=Acme"},
			wantErr: `empty value in AVA "CN="`,
		},
		{
			name:    "empty serial number is rejected instead of skipped",
			cfg:     v1alpha1.Config{CertificateSubject: "SERIALNUMBER=,O=Acme"},
			wantErr: `empty value in AVA "SERIALNUMBER="`,
		},
		{
			name:    "repeated common name is rejected instead of overwritten",
			cfg:     v1alpha1.Config{CertificateSubject: "CN=release-bot-2,CN=release-bot-1,O=Acme"},
			wantErr: `repeated common name in AVA "CN=release-bot-1"`,
		},
		{
			name:    "repeated serial number is rejected instead of overwritten",
			cfg:     v1alpha1.Config{CertificateSubject: "SERIALNUMBER=1,SERIALNUMBER=2"},
			wantErr: `repeated serial number in AVA "SERIALNUMBER=2"`,
		},
		{
			name:    "dotted OID of a named attribute",
			cfg:     v1alpha1.Config{CertificateSubject: "2.5.4.10=Acme"},
			wantErr: `attribute "2.5.4.10" has a name, use it instead of the OID`,
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			r := require.New(t)
			sig, creds := signWithLeafSubject(t, subject, nil)
			h, err := New(v1alpha1.Scheme, false)
			r.NoError(err)

			cfg := tc.cfg
			cfg.Type = runtime.NewVersionedType(v1alpha1.ConfigType, v1alpha1.Version)
			err = h.Verify(t.Context(), sig, &cfg, creds)
			if tc.wantErr != "" {
				r.ErrorContains(err, tc.wantErr)
				return
			}
			r.NoError(err)
		})
	}

	t.Run("restriction from generic config", func(t *testing.T) {
		r := require.New(t)
		sig, creds := signWithLeafSubject(t, subject, nil)
		h, err := New(v1alpha1.Scheme, false)
		r.NoError(err)

		raw := &runtime.Raw{
			Type: runtime.NewUnversionedType(v1alpha1.ConfigType),
			Data: []byte(`{"type":"RSASigningConfiguration","certificateSubject":"CN=someone-else"}`),
		}
		r.ErrorContains(h.Verify(t.Context(), sig, raw, creds), `does not match certificateSubject "CN=someone-else"`)
	})

	t.Run("plain signature with a restriction", func(t *testing.T) {
		r := require.New(t)
		key := mustKey(t)
		dir := t.TempDir()
		privPath := filepath.Join(dir, "key.pem")
		writePEMFile(t, privPath, "RSA PRIVATE KEY", x509.MarshalPKCS1PrivateKey(key))
		pubPath := filepath.Join(dir, "pub.pem")
		writePEMFile(t, pubPath, "RSA PUBLIC KEY", x509.MarshalPKCS1PublicKey(&key.PublicKey))
		h, err := New(v1alpha1.Scheme, false)
		r.NoError(err)

		d := digestHex(crypto.SHA256, []byte("hello world"))
		si, err := h.Sign(t.Context(), d, &v1alpha1.Config{SignatureEncodingPolicy: v1alpha1.SignatureEncodingPolicyPlain},
			&rsacredentialsv1.RSACredentials{Type: rsacredentialsv1.VersionedType, PrivateKeyPEMFile: privPath})
		r.NoError(err)
		sig := descruntime.Signature{Name: si.Issuer, Digest: d, Signature: si}
		creds := &rsacredentialsv1.RSACredentials{Type: rsacredentialsv1.VersionedType, PublicKeyPEMFile: pubPath}

		r.NoError(h.Verify(t.Context(), sig, &v1alpha1.Config{}, creds))
		r.ErrorContains(h.Verify(t.Context(), sig, &v1alpha1.Config{CertificateSubject: "O=Acme"}, creds),
			"neither the plain signature nor the public key in the credentials carries a certificate")
	})
}

func Test_RSA_Verify_PEM_SubjectRegexpIsAnchored(t *testing.T) {
	tests := []struct {
		name    string
		subject pkix.Name
		regexp  string
		wantErr string
	}{
		{name: "whole subject", subject: pkix.Name{CommonName: "release-bot", Organization: []string{"Acme"}}, regexp: `CN=release-bot,O=Acme`},
		{name: "explicit anchors still work", subject: pkix.Name{CommonName: "release-bot", Organization: []string{"Acme"}}, regexp: `^CN=release-bot,O=Acme$`},
		{name: "wildcards match a part on purpose", subject: pkix.Name{CommonName: "release-bot", Organization: []string{"Acme"}}, regexp: `.*,O=Acme`},
		{name: "escaped comma in a value is part of the matched subject", subject: pkix.Name{CommonName: "release-bot", Organization: []string{"Acme, Inc."}}, regexp: `CN=release-bot,O=Acme\\, Inc\.`},
		{name: "alternation is anchored as a whole", subject: pkix.Name{CommonName: "evil", Organization: []string{"Acme"}}, regexp: `CN=release-bot|O=Acme`, wantErr: "does not match certificateSubjectRegexp"},
		{name: "longer common name", subject: pkix.Name{CommonName: "release-bot-evil", Organization: []string{"Acme"}}, regexp: `CN=release-bot`, wantErr: "does not match certificateSubjectRegexp"},
		{
			name:    "organization smuggled into the common name",
			subject: pkix.Name{CommonName: "x,O=Acme", Organization: []string{"Evil"}},
			regexp:  `.*O=Acme`,
			wantErr: `subject "CN=x\\,O=Acme,O=Evil" of the signing certificate does not match certificateSubjectRegexp ".*O=Acme"`,
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			r := require.New(t)
			sig, creds := signWithLeafSubject(t, tc.subject, nil)
			h, err := New(v1alpha1.Scheme, false)
			r.NoError(err)

			err = h.Verify(t.Context(), sig, &v1alpha1.Config{CertificateSubjectRegexp: tc.regexp}, creds)
			if tc.wantErr != "" {
				r.ErrorContains(err, tc.wantErr)
				return
			}
			r.NoError(err)
		})
	}
}

// The root of the signing chain stands in for a public CA in the system trust
// store, which issues certificates to anyone.
func Test_RSA_Verify_PEM_SystemRootsRequireSignerRestriction(t *testing.T) {
	subject := pkix.Name{CommonName: "release-bot", Organization: []string{"Acme"}}
	tests := []struct {
		name        string
		cfg         *v1alpha1.Config
		rootInCreds bool
		noSystem    bool
		wantErr     string
	}{
		{name: "system roots without a restriction", cfg: &v1alpha1.Config{}, wantErr: "no root CA in the credentials"},
		{name: "system roots with a nil config", wantErr: "no root CA in the credentials"},
		{name: "system roots with a matching restriction", cfg: &v1alpha1.Config{CertificateSubject: "O=Acme"}},
		{name: "system roots with another signer", cfg: &v1alpha1.Config{CertificateSubject: "O=Other"}, wantErr: "does not match certificateSubject"},
		{name: "root from credentials without a restriction", cfg: &v1alpha1.Config{}, rootInCreds: true},
		{name: "no system roots and no credentials", cfg: &v1alpha1.Config{}, noSystem: true, wantErr: "certificate signed by unknown authority"},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			r := require.New(t)
			sig, rootCreds := signWithLeafSubject(t, subject, nil)
			rootPEM, err := os.ReadFile(rootCreds.PublicKeyPEMFile)
			r.NoError(err)

			h, err := New(v1alpha1.Scheme, false)
			r.NoError(err)
			if !tc.noSystem {
				h.roots = x509.NewCertPool()
				r.True(h.roots.AppendCertsFromPEM(rootPEM))
			}
			var creds runtime.Typed
			if tc.rootInCreds {
				creds = rootCreds
			}
			var cfg runtime.Typed
			if tc.cfg != nil {
				cfg = tc.cfg
			}

			err = h.Verify(t.Context(), sig, cfg, creds)
			if tc.wantErr != "" {
				r.ErrorContains(err, tc.wantErr)
				return
			}
			r.NoError(err)
		})
	}
}

func Test_RSA_Verify_PEM_SignerFromSignatureName(t *testing.T) {
	subject := pkix.Name{CommonName: "release-bot", Organization: []string{"Acme"}}
	tests := []struct {
		name    string
		sigName string
		cfg     *v1alpha1.Config
		wantErr string
	}{
		{name: "name is the common name", sigName: "release-bot"},
		{name: "name is the full subject", sigName: "CN=release-bot,O=Acme"},
		{name: "name is part of the subject", sigName: "O=Acme"},
		{name: "name of another signer", sigName: "release-other", wantErr: `does not match the signature name "release-other"`},
		{name: "name with an attribute the subject lacks", sigName: "CN=release-bot,O=Other", wantErr: `does not match the signature name "CN=release-bot,O=Other"`},
		{name: "certificateSubject replaces the name", sigName: "release-other", cfg: &v1alpha1.Config{CertificateSubject: "CN=release-bot"}},
		{name: "certificateSubjectRegexp replaces the name", sigName: "release-other", cfg: &v1alpha1.Config{CertificateSubjectRegexp: "CN=release-bot,O=Acme"}},
		{name: "certificateSubject is checked instead of the name", sigName: "release-bot", cfg: &v1alpha1.Config{CertificateSubject: "CN=release-other"}, wantErr: `does not match certificateSubject "CN=release-other"`},
		{name: "no name", wantErr: "the signature has no name that identifies the expected signer"},
		{name: "name without a value", sigName: "CN=", wantErr: `signature name "CN=" names no attribute`},
		{name: "name with an unknown attribute", sigName: "commonName=release-bot", wantErr: `signature name "commonName=release-bot" does not identify the expected signer`},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			r := require.New(t)
			sig, creds := signWithLeafSubject(t, subject, nil)
			sig.Name = tc.sigName
			h, err := New(v1alpha1.Scheme, false)
			r.NoError(err)

			var cfg runtime.Typed
			if tc.cfg != nil {
				cfg = tc.cfg
			}
			err = h.Verify(t.Context(), sig, cfg, creds)
			if tc.wantErr != "" {
				r.ErrorContains(err, tc.wantErr)
				return
			}
			r.NoError(err)
		})
	}

	t.Run("system roots need certificateSubject even when the name matches", func(t *testing.T) {
		r := require.New(t)
		sig, rootCreds := signWithLeafSubject(t, subject, nil)
		sig.Name = "release-bot"
		rootPEM, err := os.ReadFile(rootCreds.PublicKeyPEMFile)
		r.NoError(err)
		h, err := New(v1alpha1.Scheme, false)
		r.NoError(err)
		h.roots = x509.NewCertPool()
		r.True(h.roots.AppendCertsFromPEM(rootPEM))

		r.ErrorContains(h.Verify(t.Context(), sig, nil, nil), "no root CA in the credentials")
	})
}

// A verifier that supplies the signing certificate for a plain signature has
// pinned the key itself, so the signature name is not checked against it.
func Test_RSA_Verify_Plain_CertificateFromCredentials(t *testing.T) {
	c := buildChain(t)
	dir := t.TempDir()
	privPath := filepath.Join(dir, "leaf.key")
	writePEMFile(t, privPath, "RSA PRIVATE KEY", x509.MarshalPKCS1PrivateKey(c.leafKey))
	leafPath := writeCertsPEM(t, dir, "leaf.pem", c.leaf)
	bareKeyPath := filepath.Join(dir, "leaf.pub")
	writePEMFile(t, bareKeyPath, "RSA PUBLIC KEY", x509.MarshalPKCS1PublicKey(&c.leafKey.PublicKey))

	h, err := New(v1alpha1.Scheme, false)
	require.NoError(t, err)
	d := digestHex(crypto.SHA256, []byte("hello world"))
	si, err := h.Sign(t.Context(), d, &v1alpha1.Config{SignatureEncodingPolicy: v1alpha1.SignatureEncodingPolicyPlain},
		&rsacredentialsv1.RSACredentials{Type: rsacredentialsv1.VersionedType, PrivateKeyPEMFile: privPath})
	require.NoError(t, err)

	tests := []struct {
		name    string
		pubPath string
		cfg     *v1alpha1.Config
		wantErr string
	}{
		{name: "certificate, name of another signer", pubPath: leafPath},
		{name: "certificate, matching certificateSubject", pubPath: leafPath, cfg: &v1alpha1.Config{CertificateSubject: "CN=" + c.leaf.Subject.CommonName}},
		{name: "certificate, other certificateSubject", pubPath: leafPath, cfg: &v1alpha1.Config{CertificateSubject: "CN=release-other"}, wantErr: `does not match certificateSubject "CN=release-other"`},
		{name: "certificate, other certificateSubjectRegexp", pubPath: leafPath, cfg: &v1alpha1.Config{CertificateSubjectRegexp: "CN=release-other"}, wantErr: `does not match certificateSubjectRegexp "CN=release-other"`},
		{name: "bare key", pubPath: bareKeyPath},
		{name: "bare key with certificateSubject", pubPath: bareKeyPath, cfg: &v1alpha1.Config{CertificateSubject: "CN=" + c.leaf.Subject.CommonName}, wantErr: "neither the plain signature nor the public key in the credentials carries a certificate"},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			r := require.New(t)
			var cfg runtime.Typed
			if tc.cfg != nil {
				cfg = tc.cfg
			}
			err := h.Verify(t.Context(), descruntime.Signature{Name: "release-other", Digest: d, Signature: si}, cfg,
				&rsacredentialsv1.RSACredentials{Type: rsacredentialsv1.VersionedType, PublicKeyPEMFile: tc.pubPath})
			if tc.wantErr != "" {
				r.ErrorContains(err, tc.wantErr)
				return
			}
			r.NoError(err)
		})
	}
}
