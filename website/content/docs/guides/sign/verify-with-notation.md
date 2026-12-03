---
title: "Verify Notation (Notary Project)"
description: "Verify a Notation-signed component version by trusting the CA certificate the signer's X.509 chain terminates at."
weight: 125
toc: true
---

The tutorial in [Sign with Notation (Notary Project)]({{< relref "docs/guides/sign/sign-with-notation.md" >}}) verifies right after signing, on the same machine. This guide is for the **consumer side**: you received a Notation-signed component version and the signer's CA certificate, and you want to confirm authenticity before trusting it. The signer's leaf certificate and any intermediates travel embedded in the signature envelope, so you only install the CA certificate the chain must terminate at.

## Prerequisites

- The [`ocm` CLI]({{< relref "docs/getting-started/ocm-cli-installation.md" >}}) installed.
- The signed component version, reachable in a repository you can read (a local CTF archive or a remote OCI registry).
- The signer's **CA** certificate on disk, pointed at by `trustedCACertificatesPEMFile` in a verifier `.ocmconfig`. There is no system-root fallback: without this credential, verification fails.
- Optional: `yq` for inspecting the signature envelope.

If you ran [Sign with Notation (Notary Project)]({{< relref "docs/guides/sign/sign-with-notation.md#prerequisites" >}}) yourself, the setup from that guide already satisfies these.

## Point `.ocmconfig` at the signer's CA

If you signed locally by following that guide, its `/tmp/ocm-notation-tutorial/.ocmconfig` already carries the trusted CA and the verifier, so pass it as `--config` below and keep its `transport-archive` as the reference.

To verify a signature **someone else** produced, you need two entries: the trusted CA as a `NotationCredentials/v1` credential, and the Notation verifier. Notation is not the default algorithm, so the `verifier` entry is what tells `ocm verify` to use it:

```bash
cat > ~/.ocmconfig-notation-verify << 'EOF'
type: generic.config.ocm.software/v1
configurations:
  - type: credentials.config.ocm.software
    consumers:
      - identity:
          type: Notation/v1
          signature: default
        credentials:
          - type: NotationCredentials/v1
            trustedCACertificatesPEMFile: /path/to/trusted-ca.pem
  - type: signing.config.ocm.software/v1alpha1
    verifier:
      type: NotationVerificationConfiguration/v1alpha1
EOF
```

The signing fields (`privateKeyPEMFile`, `certificateChainPEMFile`) are not needed for verification.

## Verify the signature

The commands below use that consumer configuration and the component version from the signing guide; substitute your own repository reference.

```bash
ocm verify cv \
  --config ~/.ocmconfig-notation-verify \
  /tmp/ocm-notation-tutorial/transport-archive//github.com/acme.org/helloworld:1.0.0
```

<details>
<summary>Expected output</summary>

```text
time=2026-05-20T15:35:18.412+02:00 level=INFO msg="verifying signature" name=default
time=2026-05-20T15:35:18.951+02:00 level=INFO msg="signature verification completed" name=default duration=1.517131ms
time=2026-05-20T15:35:18.951+02:00 level=INFO msg="SIGNATURE VERIFICATION SUCCESSFUL" reference=CommonTransportFormat/v1::./transport-archive//github.com/acme.org/helloworld:1.0.0@sha256:24fc9a2e02a4e0e249f7b5704d3c8ab2d34eed7f826427162dee744449349b4d
```

</details>

The command exits with status code `0` on success. Verification confirms that the envelope binds the component descriptor's digest and that the embedded certificate chain terminates at the CA you configured.

## Verify a specific signature

If the component carries multiple signatures (e.g. a Notation signature alongside an RSA one), select the one to verify by name:

```bash
ocm verify cv \
  --config ~/.ocmconfig-notation-verify \
  --signature prod \
  /tmp/ocm-notation-tutorial/transport-archive//github.com/acme.org/helloworld:1.0.0
```

Without `--signature`, **every** signature on the descriptor is verified, each under its own name, so each needs a matching verifier entry and credentials.

## Pin the accepted signer identity

Chain-to-trusted-CA is always enforced. To additionally require a specific signer, add a `trustedIdentities` filter using the Notary Project trusted-identity syntax (`x509.subject: <RFC 4514 DN>`). The DN must carry `O`, `C` and `ST` (`S` is accepted for `ST`); a DN missing any of them is rejected before verification starts:

```yaml
  - type: signing.config.ocm.software/v1alpha1
    verifier:
      type: NotationVerificationConfiguration/v1alpha1
      trustedIdentities:
        - "x509.subject: CN=acme.org,O=Acme,ST=Bavaria,C=DE"
```

Verification then succeeds only for signers whose certificate subject matches. The default (`["*"]`) trusts any identity that chains to a trusted CA.

Get the DN to pin **from the signer**, not from the component you received. Trust in the CA alone does not say *which*
signer a component may name: if the CA issues certificates to more than one party, an attacker holding another
certificate from it can sign a component, and pinning the subject you read out of that component pins the attacker.
The commands below are for confirming a DN you already obtained out of band, or for inspecting your own signature.

The certificate is embedded in a **JWS** envelope; the selector filters on the media type because a COSE envelope is
CBOR, which `jq` cannot read:

```bash
ocm get cv /tmp/ocm-notation-tutorial/transport-archive//github.com/acme.org/helloworld:1.0.0 -o yaml \
  | yq '.[].signatures[]? | select(.signature.algorithm == "Notation/v1alpha1" and .signature.mediaType == "application/jose+json") | .signature.value' \
  | head -1 | base64 -d | jq -r '.header.x5c[0]' | base64 -d | openssl x509 -inform der -noout -subject -issuer
```

For a COSE envelope (`application/cose`), read the signature's `issuer` field instead — the handler records the signing
certificate's subject there — or decode the envelope with a CBOR tool. Both are signer-supplied labels and carry the
same caveat.

## Relax expiry checks

`verificationLevel` selects the Notary Project verification level: `strict` (the default), `permissive`, or `audit`.

```yaml
  - type: signing.config.ocm.software/v1alpha1
    verifier:
      type: NotationVerificationConfiguration/v1alpha1
      verificationLevel: permissive
```

The lower levels only relax expiry and timestamp checks. Signature integrity, the chain to the trusted CA, and `trustedIdentities` matching stay enforced at every level — a signature from an untrusted CA is rejected under `audit` as well. Revocation (OCSP/CRL) is never checked: verification is offline and must not depend on network reachability.

## Timestamps

Notation signatures are not covered by OCM's RFC 3161 timestamping. `ocm sign cv --tsa-url …` has no effect on a
Notation signature, and on verify the certificate chain is always validated at the current time, so a signature whose
certificate has expired fails under `strict` even with TSA roots configured. Use `permissive` or `audit` to accept an
expired certificate, or re-sign with a valid one. When a trusted signing time is present, the handler logs a warning
that it is ignored.

## Troubleshooting

| Error | Cause | Fix |
| --- | --- | --- |
| `trusted CA certificates not found` | No `NotationCredentials/v1` entry matched the `Notation/v1` consumer identity, or the entry has no trusted CA field. | Add `trustedCACertificatesPEMFile` (or `trustedCACertificatesPEM`) to the consumer entry for the signature name you verify. |
| `the signature's certificate chain does not contain any trusted certificate` | The embedded chain does not terminate at the configured CA. | Obtain the correct CA certificate from the signer; the leaf certificate alone is not a trust anchor unless it is self-signed. |
| `signing certificate from the digital signature does not match the X.509 trusted identities` | A `trustedIdentities` filter is set and the signer's subject does not match it. | Compare it against the subject printed by the `openssl` command above, or drop the filter. |
| `distinguished name (DN) ... has no mandatory RDN attribute` | A `trustedIdentities` DN is missing `O`, or `C`/`ST`/`S`. | Add the missing attributes, or pin a certificate whose subject carries them. |
| `unsupported media type` / `unknown algorithm` | The selected signature was not produced by the Notation handler. | Verify it with the handler matching its `signature.algorithm`, see [Sign]({{< relref "docs/guides/sign/_index.md" >}}). |

## Related Documentation

- [Concept: Signing and Verification]({{< relref "docs/concepts/signing-and-verification-concept.md" >}}) — trust models and digest normalization
- [Reference: Consumer Identities → `Notation/v1`]({{< relref "docs/reference/configuration/credential-consumer-identities.md#notationv1" >}})
- [Reference: Credential Types → `NotationCredentials/v1`]({{< relref "docs/reference/configuration/credential-types.md#notationcredentialsv1" >}})
