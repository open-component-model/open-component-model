---
title: "Sign with a PEM Certificate Chain"
description: "Sign and verify component versions using PEM-encoded signatures with an X.509 certificate chain and a dedicated trust anchor."
weight: 60
toc: true
aliases:
  - /docs/tutorials/signing/pem/
  - /docs/tutorials/signing/certificate-chains-pem/
---

PEM signing embeds an X.509 certificate chain directly in the signature value, letting verifiers pin a root CA
rather than a bare public key. Use it when your organization has existing PKI infrastructure.

For the conceptual background on key pinning vs. certificate chain trust, see [Trust Models]({{< relref "docs/concepts/signing-and-verification-concept.md#trust-models" >}}).

## What You'll Learn

By the end of this tutorial, you will:

- Understand how PEM signing differs from Plain signing
- Generate (or supply) a certificate chain for signing
- Configure `.ocmconfig` for both signer and verifier roles
- Sign a component version with a PEM-encoded signature
- Verify the signature using only the root CA as a trust anchor

## How It Works

```mermaid
flowchart LR
    subgraph sign ["Sign (You)"]
        direction TB
        A[Component Version] --> C[Sign with Leaf Key]
        C --> D[Signature + Embedded Chain]
    end

    D --> T["Share Component"]

    T --> verify

    subgraph verify ["Verify (Consumer)"]
        direction TB
        E[Signature + Embedded Chain] --> H[Verify Chain against Root CA]
        H --> I{Valid?}
        I -->|Yes| VALID["✓ Trusted"]
        I -->|No| INVALID["✗ Rejected"]
    end

    style VALID fill:#dcfce7,color:#166534
    style INVALID fill:#fee2e2,color:#991b1b
```

At signing time OCM embeds the leaf certificate (and any intermediates) into the signature value.
The root CA is **never** embedded -- the verifier holds it as a trust anchor.

**How it differs from Plain signing:**

| Aspect | Plain (default) | PEM |
| ------ | --------------- | --- |
| Signature value | Hex-encoded bytes | PEM `SIGNATURE` block |
| Public key distribution | Verifier needs it in `.ocmconfig` | Embedded in signature |
| Trust anchor | Public key pinning | Root CA certificate pinning |
| Certificate chain | Not supported | Leaf required; intermediates optional |
| Use case | Simple setups, self-signed keys | PKI integration, enterprise environments |

**Estimated time:** ~20 minutes

## Prerequisites

- [OCM CLI]({{< relref "docs/getting-started/ocm-cli-installation.md" >}}) installed
- A component version at `/tmp/helloworld/transport-archive` -- follow [Create Component Versions]({{< relref "docs/getting-started/create-component-version.md" >}}) to create one
- `openssl` available in your shell

## Scenario

- **Component:** `github.com/acme.org/helloworld:1.0.0` in a local CTF archive at `/tmp/helloworld/transport-archive`
  (created by the [Create Component Versions]({{< relref "docs/getting-started/create-component-version.md" >}}) tutorial)
- **Working directory:** `~/.ocm/keys/pem-demo`
- **Signer files:** `leaf.key`, `chain.pem`
- **Verifier file:** `root.crt`

{{< callout context="caution" title="Root CA must not be embedded" >}}
Never include the root CA in the certificate chain you supply to the signer.
OCM rejects any self-signed certificate found in the embedded chain to prevent
signers from asserting their own trust anchor.
{{< /callout >}}

## Steps

The following steps cover the required setup for two scenarios,
one with a simple Root CA directly signing the leaf certificate, and another with an intermediate CA between the Root and Leaf.

{{< tabs "cert-chain-options" >}}
{{< tab "Option A: Root CA → Leaf (simple)" >}}

{{< steps >}}
{{< step >}}

### Generate a certificate chain and prepare the chain file

If your organization already has a PKI, obtain a leaf certificate (and intermediate chain if applicable)
from your CA. Place the leaf certificate (and any intermediates, root excluded) into `chain.pem` and skip to the next step.

Otherwise, generate a chain locally with `openssl`. Choose the option that fits your setup and follow all commands within that tab -- each tab is self-contained.

The root CA signs the leaf directly. No intermediate is needed.

```bash
mkdir -p ~/.ocm/keys/pem-demo && cd ~/.ocm/keys/pem-demo

# Root CA
openssl genrsa -out root.key 4096
openssl req -x509 -new -nodes \
  -key root.key -sha256 -days 3650 \
  -subj "/CN=OCM Demo Root CA" \
  -out root.crt

# Leaf certificate (signed directly by root)
openssl genrsa -out leaf.key 4096
openssl req -new -key leaf.key \
  -subj "/CN=OCM Demo Signer" \
  -out leaf.csr
openssl x509 -req \
  -in leaf.csr -CA root.crt -CAkey root.key -CAcreateserial \
  -sha256 -days 365 -out leaf.crt

chmod 600 root.key leaf.key
chmod 644 root.crt leaf.crt
```

**Files created:**

| File | Purpose |
| ---- | ------- |
| `root.key` / `root.crt` | Root CA -- the verifier's trust anchor |
| `leaf.key` / `leaf.crt` | Leaf -- the private key used for signing |

**Prepare the chain file** -- chain contains only the leaf:

```bash
cd ~/.ocm/keys/pem-demo
cp leaf.crt chain.pem
chmod 644 chain.pem
```

{{< callout context="note" title="Order matters" >}}
The chain file must start with the **leaf** certificate. The root CA is always omitted.
{{< /callout >}}

**Summary of files per role:**

| Role | Files needed |
| ---- | ------------ |
| Signer | `leaf.key` (private key), `chain.pem` (leaf + any intermediates) |
| Verifier | `root.crt` (trust anchor only) |

{{< /step >}}

{{< step >}}

### Configure `.ocmconfig`

Create separate credential entries for the signer and verifier roles.
The signer configuration also carries the signer itself, whose `signatureEncodingPolicy: PEM`
is what turns on PEM encoding; it controls **how** the signature is encoded and never holds credentials.
The file paths must be **absolute** -- `~` and `$HOME` are not expanded in YAML values.
Use the shell commands below to generate the files with the correct paths automatically:

```bash
# Signer configuration
cat > ~/.ocmconfig-pem-sign <<EOF
type: generic.config.ocm.software/v1
configurations:
  - type: credentials.config.ocm.software
    consumers:
      - identity:
          type: RSA/v1alpha1
          algorithm: RSASSA-PSS
          signature: default
        credentials:
          - type: RSACredentials/v1
            privateKeyPEMFile: $(realpath ~/.ocm/keys/pem-demo/leaf.key)
            publicKeyPEMFile: $(realpath ~/.ocm/keys/pem-demo/chain.pem)
  - type: signing.config.ocm.software/v1alpha1
    signer:
      type: RSASigningConfiguration/v1alpha1
      signatureAlgorithm: RSASSA-PSS
      signatureEncodingPolicy: PEM
EOF

# Verifier configuration
cat > ~/.ocmconfig-pem-verify <<EOF
type: generic.config.ocm.software/v1
configurations:
  - type: credentials.config.ocm.software
    consumers:
      - identity:
          type: RSA/v1alpha1
          algorithm: RSASSA-PSS
          signature: default
        credentials:
          - type: RSACredentials/v1
            publicKeyPEMFile: $(realpath ~/.ocm/keys/pem-demo/root.crt)
  - type: signing.config.ocm.software/v1alpha1
    verifier:
      type: RSASigningConfiguration/v1alpha1
      certificateSubject: CN=OCM Demo Signer
EOF
```

The verifier names the signer it expects. Without `certificateSubject`, OCM expects the subject of the signing
certificate to match the signature name, as OCM v1 does, and `default` doesn't name `CN=OCM Demo Signer`.

{{< callout context="caution" title="Trust anchor isolation" >}}
When a self-signed certificate is supplied as `publicKeyPEMFile` for verification,
OCM uses it as an **isolated trust anchor** and bypasses the system root store entirely.
Only signatures rooted in that specific CA will verify successfully.
{{< /callout >}}

For the full credential property and consumer identity reference, see [Credential Consumer Identities -- RSA/v1alpha1]({{< relref "docs/reference/configuration/credential-consumer-identities.md" >}}).

{{< /step >}}

{{< step >}}

### Sign the component version

Use `--dry-run` first to compute and print the signature without writing it to the repository:

```bash
ocm sign cv \
  --config ~/.ocmconfig-pem-sign \
  --dry-run \
  /tmp/helloworld/transport-archive//github.com/acme.org/helloworld:1.0.0
```

Once satisfied, sign for real:

```bash
ocm sign cv \
  --config ~/.ocmconfig-pem-sign \
  /tmp/helloworld/transport-archive//github.com/acme.org/helloworld:1.0.0
```

{{< callout context="note" title="Early access" >}}
PEM signing is an early access feature. The OCM CLI prints an `experimental` notice during signing and verification -- this is expected and does not indicate a failure. We are awaiting feedback and the interface may evolve.
{{< /callout >}}

{{< details "Expected signature value in the component descriptor" >}}
```text
-----BEGIN SIGNATURE-----
Signature Algorithm: RSASSA-PSS
<base64-encoded signature bytes>
-----END SIGNATURE-----
-----BEGIN CERTIFICATE-----
<leaf certificate DER>
-----END CERTIFICATE-----
-----BEGIN CERTIFICATE-----
<intermediate CA DER>  ← only present if intermediates were included in chain.pem
-----END CERTIFICATE-----
```
{{< /details >}}

{{< /step >}}

{{< step >}}

### Verify right after signing (simple chain)

```bash
ocm verify cv \
  --config ~/.ocmconfig-pem-verify \
  /tmp/helloworld/transport-archive//github.com/acme.org/helloworld:1.0.0
```

OCM infers the PEM encoding from the `application/x-pem-file` media type stored alongside the signature and selects
the correct handler automatically; the `verifier` entry supplies `certificateSubject` for the expected signer.

<details>
<summary>Expected output</summary>

```text
time=2026-04-01T10:00:00.000+02:00 level=INFO msg="verifying signature" name=default
time=2026-04-01T10:00:00.001+02:00 level=INFO msg="signature verification completed" name=default duration=1.2ms
time=2026-04-01T10:00:00.001+02:00 level=INFO msg="SIGNATURE VERIFICATION SUCCESSFUL"
```

</details>

> ✅ **Success!** ✅  
> The component version is verified as authentic and unmodified.

If verification fails, see the troubleshooting section below.

{{< /step >}}
{{< /steps >}}

{{< /tab >}}

{{< tab "Option B: Root CA → Intermediate → Leaf" >}}
{{< steps >}}

{{< step >}}

### Generate certificate chain and prepare the chain file

If your organization already has a PKI, obtain a leaf certificate (and intermediate chain if applicable)
from your CA. Place the leaf certificate (and any intermediates, root excluded) into `chain.pem` and skip to the next step.

Otherwise, generate a chain locally with `openssl`. Choose the option that fits your setup and follow all commands within that tab -- each tab is self-contained.

Add an intermediate CA to keep the root CA key offline or to delegate signing authority.

```bash
mkdir -p ~/.ocm/keys/pem-demo && cd ~/.ocm/keys/pem-demo

# Root CA
openssl genrsa -out root.key 4096
openssl req -x509 -new -nodes \
  -key root.key -sha256 -days 3650 \
  -subj "/CN=OCM Demo Root CA" \
  -out root.crt

# Intermediate CA
openssl genrsa -out intermediate.key 4096
openssl req -new -key intermediate.key \
  -subj "/CN=OCM Demo Intermediate CA" \
  -out intermediate.csr
cat > intermediate-ext.cnf <<'EOF'
basicConstraints = CA:TRUE
keyUsage = digitalSignature, keyCertSign, cRLSign
EOF
openssl x509 -req \
  -in intermediate.csr -CA root.crt -CAkey root.key -CAcreateserial \
  -sha256 -days 1825 -extfile intermediate-ext.cnf \
  -out intermediate.crt

# Leaf certificate
openssl genrsa -out leaf.key 4096
openssl req -new -key leaf.key \
  -subj "/CN=OCM Demo Signer" \
  -out leaf.csr
openssl x509 -req \
  -in leaf.csr -CA intermediate.crt -CAkey intermediate.key -CAcreateserial \
  -sha256 -days 365 -out leaf.crt

chmod 600 root.key intermediate.key leaf.key
chmod 644 root.crt intermediate.crt leaf.crt
```

**Files created:**

| File | Purpose |
| ---- | ------- |
| `root.key` / `root.crt` | Root CA -- keep the key offline in production |
| `intermediate.key` / `intermediate.crt` | Intermediate CA |
| `leaf.key` / `leaf.crt` | Leaf -- the private key used for signing |

**Prepare the chain file** -- leaf first, then intermediate (root excluded):

```bash
cd ~/.ocm/keys/pem-demo
cat leaf.crt intermediate.crt > chain.pem
chmod 644 chain.pem
```

{{< callout context="note" title="Order matters" >}}
The chain file must start with the **leaf** certificate, followed by any intermediates in order toward the root.
The root CA is always omitted.
{{< /callout >}}

**Summary of files per role:**

| Role | Files needed |
| ---- | ------------ |
| Signer | `leaf.key` (private key), `chain.pem` (leaf + any intermediates) |
| Verifier | `root.crt` (trust anchor only) |

{{< /step >}}

{{< step >}}

### Configure `.ocmconfig` file

Create separate credential entries for the signer and verifier roles.
The signer configuration also carries the signer itself, whose `signatureEncodingPolicy: PEM`
is what turns on PEM encoding; it controls **how** the signature is encoded and never holds credentials.
The file paths must be **absolute** -- `~` and `$HOME` are not expanded in YAML values.
Use the shell commands below to generate the files with the correct paths automatically:

```bash
# Signer configuration
cat > ~/.ocmconfig-pem-sign <<EOF
type: generic.config.ocm.software/v1
configurations:
  - type: credentials.config.ocm.software
    consumers:
      - identity:
          type: RSA/v1alpha1
          algorithm: RSASSA-PSS
          signature: default
        credentials:
          - type: RSACredentials/v1
            privateKeyPEMFile: $(realpath ~/.ocm/keys/pem-demo/leaf.key)
            publicKeyPEMFile: $(realpath ~/.ocm/keys/pem-demo/chain.pem)
  - type: signing.config.ocm.software/v1alpha1
    signer:
      type: RSASigningConfiguration/v1alpha1
      signatureAlgorithm: RSASSA-PSS
      signatureEncodingPolicy: PEM
EOF

# Verifier configuration
cat > ~/.ocmconfig-pem-verify <<EOF
type: generic.config.ocm.software/v1
configurations:
  - type: credentials.config.ocm.software
    consumers:
      - identity:
          type: RSA/v1alpha1
          algorithm: RSASSA-PSS
          signature: default
        credentials:
          - type: RSACredentials/v1
            publicKeyPEMFile: $(realpath ~/.ocm/keys/pem-demo/root.crt)
  - type: signing.config.ocm.software/v1alpha1
    verifier:
      type: RSASigningConfiguration/v1alpha1
      certificateSubject: CN=OCM Demo Signer
EOF
```

The verifier names the signer it expects. Without `certificateSubject`, OCM expects the subject of the signing
certificate to match the signature name, as OCM v1 does, and `default` doesn't name `CN=OCM Demo Signer`.

{{< callout context="caution" title="Trust anchor isolation" >}}
When a self-signed certificate is supplied as `publicKeyPEMFile` for verification,
OCM uses it as an **isolated trust anchor** and bypasses the system root store entirely.
Only signatures rooted in that specific CA will verify successfully.
{{< /callout >}}

For the full credential property and consumer identity reference, see [Credential Consumer Identities -- RSA/v1alpha1]({{< relref "docs/reference/configuration/credential-consumer-identities.md" >}}).

{{< /step >}}

{{< step >}}

### Sign component version

Use `--dry-run` first to compute and print the signature without writing it to the repository:

```bash
ocm sign cv \
  --config ~/.ocmconfig-pem-sign \
  --dry-run \
  /tmp/helloworld/transport-archive//github.com/acme.org/helloworld:1.0.0
```

Once satisfied, sign for real:

```bash
ocm sign cv \
  --config ~/.ocmconfig-pem-sign \
  /tmp/helloworld/transport-archive//github.com/acme.org/helloworld:1.0.0
```

{{< callout context="note" title="Early access" >}}
PEM signing is an early access feature. The OCM CLI prints an `experimental` notice during signing and verification -- this is expected and does not indicate a failure. We are awaiting feedback and the interface may evolve.
{{< /callout >}}

{{< details "Expected signature value in the component descriptor" >}}
```text
-----BEGIN SIGNATURE-----
Signature Algorithm: RSASSA-PSS
<base64-encoded signature bytes>
-----END SIGNATURE-----
-----BEGIN CERTIFICATE-----
<leaf certificate DER>
-----END CERTIFICATE-----
-----BEGIN CERTIFICATE-----
<intermediate CA DER>  ← only present if intermediates were included in chain.pem
-----END CERTIFICATE-----
```
{{< /details >}}

{{< /step >}}

{{< step >}}

### Verify right after signing (intermediate chain)

```bash
ocm verify cv \
  --config ~/.ocmconfig-pem-verify \
  /tmp/helloworld/transport-archive//github.com/acme.org/helloworld:1.0.0
```

OCM infers the PEM encoding from the `application/x-pem-file` media type stored alongside the signature and selects
the correct handler automatically; the `verifier` entry supplies `certificateSubject` for the expected signer.

<details>
<summary>Expected output</summary>

```text
time=2026-04-01T10:00:00.000+02:00 level=INFO msg="verifying signature" name=default
time=2026-04-01T10:00:00.001+02:00 level=INFO msg="signature verification completed" name=default duration=1.2ms
time=2026-04-01T10:00:00.001+02:00 level=INFO msg="SIGNATURE VERIFICATION SUCCESSFUL"
```

</details>

> ✅ **Success!** ✅  
> The component version is verified as authentic and unmodified.

If verification fails, see the troubleshooting section below.

{{< /step >}}
{{< /steps >}}

{{< /tab >}}
{{< /tabs >}}

## Verify the signature

Once a component version is signed, consumers confirm its authenticity on their own machines. See [Verify a PEM Certificate Chain]({{< relref "docs/guides/sign/verify-with-pem-certificate-chain.md" >}}) for the consumer-side walkthrough.

## Optional: Add an RFC 3161 timestamp

{{< callout context="note" title="Early access" >}}
RFC 3161 timestamping is currently being rolled out and we are awaiting feedback. The interface may evolve.
{{< /callout >}}

A timestamp from a trusted Timestamping Authority (TSA) proves *when* a signature was created, so an RSA/PEM
certificate-chain signature keeps verifying after its signing certificate expires. It is entirely optional. Plain
signatures have no certificate, so they do not gain post-expiry verification. Sigstore signers are not supported:
Sigstore timestamps its bundles with the TSAs from its own signing config.

Add `--tsa` (uses the default public TSA, `http://timestamp.digicert.com`) or `--tsa-url <url>` (a specific TSA) to
the sign command:

```bash
ocm sign cv --tsa-url http://timestamp.digicert.com \
  ./transport-archive//github.com/acme.org/helloworld:1.0.0
```

OCM requests a timestamp token over the signature value, stores it in the signature's `timestamp` field, and records
the TSA URL in the label `url.tsa.ocm.software/{signatureName}`. The label is not signing-relevant, so the component
digest, references to it and other signatures stay valid. `--dry-run` skips the TSA request.

For full certificate-chain verification of the token, verifiers need the TSA's root certificates in their credential
graph; without them the token structure and imprint are still checked but the chain is not verified and the attested
time is not used. See
[Verify a PEM Certificate Chain]({{< relref "docs/guides/sign/verify-with-pem-certificate-chain.md" >}}) and, for the
trust model and the transport-vs-token certificate distinction,
[Concept: RFC 3161 Timestamping]({{< relref "docs/concepts/signing-and-verification-concept.md#rfc-3161-timestamping" >}}).

{{< callout context="note" title="Reaching a private TSA over HTTPS" >}}
If your TSA presents a certificate issued by an internal CA, add that CA to the
[HTTP client configuration]({{< relref "docs/reference/configuration/http-client.md#tls-trust-custom-root-cas" >}})
(`rootCAsPEM` / `rootCAsPEMFile`) so the signing-time request can establish TLS. This is separate from the TSA
*token* roots that verifiers configure.
{{< /callout >}}

## Troubleshooting

### "must not be embedded in the signature"

The chain file contains a self-signed (root CA) certificate. Remove the root CA from `chain.pem`.

```bash
# Check which certificates are in chain.pem
openssl crl2pkcs7 -nocrl -certfile chain.pem | openssl pkcs7 -print_certs -noout

# Verify the leaf is correctly signed
openssl verify -CAfile root.crt leaf.crt
openssl verify -CAfile root.crt -untrusted intermediate.crt leaf.crt
```

### "certificate signed by unknown authority"

The root CA in the verification config doesn't match the root that signed the embedded chain.
Check that `publicKeyPEMFile` points to the correct root CA.

```bash
openssl verify -CAfile root.crt leaf.crt
openssl verify -CAfile root.crt -untrusted intermediate.crt leaf.crt
```

### "could not resolve credentials for identity"

The consumer identity in `.ocmconfig` doesn't match what OCM looks up. Confirm:

- `type: RSA/v1alpha1` is spelled correctly
- `algorithm` matches the value on the configured signer (`RSASSA-PSS`)
- `signature` matches the `--signature` flag value (default: `default`)

### "does not match the signature name"

Without `certificateSubject`, the signature name names the expected signer, and the subject of the signing certificate
doesn't match it. Set `certificateSubject` on the verifier, as in [Configure `.ocmconfig`](#configure-ocmconfig), or sign
with a `--signature` that names the certificate, for example `--signature "CN=OCM Demo Signer"`. Then set the same
name as `signature` in the consumer identities of the signer and the verifier, or OCM finds no key for it.

### "signature already exists"

Use `--force` to overwrite or choose a different name with `--signature`.

## Related Documentation

- [Guides: Plain Signatures]({{< relref "docs/guides/sign/sign-with-plain-rsa.md" >}}) - Basic key-pair signing without certificate chains
- [Guides: Sigstore (Keyless)]({{< relref "docs/guides/sign/sign-with-sigstore.md" >}}) - Identity-based signing, no keys to manage
- [Guides: Configure Credentials for Signing]({{< relref "docs/guides/sign/configure-signing-credentials.md" >}}) - Full credential configuration reference
