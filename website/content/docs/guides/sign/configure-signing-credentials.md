---
title: "Configure Signing Credentials"
description: "Configure OCM signing and verification keys in .ocmconfig: set private keys for signing and public keys for verification by identity."
weight: 20
toc: true
aliases:
  - /docs/how-to/sign-and-verify/configure-signing-credentials/
  - /docs/how-to/sign-and-verify/configure-credentials-for-signing/
---

Set up credential configuration so OCM can find your signing keys when signing or verifying component versions.

## You'll end up with

- A configured `.ocmconfig` file that OCM uses to locate your signing keys
- Ability to sign and verify component versions without specifying key paths manually

**Estimated time:** ~3 minutes

## Prerequisites

- [OCM CLI installed]({{< relref "docs/getting-started/ocm-cli-installation.md" >}})
- [Key pair generated]({{< relref "docs/guides/sign/generate-signing-keys.md" >}})
- A component version to test your configuration in your current directory (we'll use
  `github.com/acme.org/helloworld:1.0.0` from the [getting started guide]({{< relref "docs/getting-started/create-component-version.md" >}}))
  in this guide, but you can use any component version you have.

## Steps

{{< steps >}}
{{< step >}}

## Create .ocmconfig file (optional)

Create `.ocmconfig` in your current directory. If you already have an `.ocmconfig` file, you can skip this step and add
the credential configuration to your existing file.

```bash
touch .ocmconfig
```

{{< callout context="caution" title="`--config` replaces the default lookup" >}}
Without `--config`, OCM reads the well-known locations (`$OCM_CONFIG`, `$XDG_CONFIG_HOME/ocm/config`, `$HOME/.ocmconfig`,
`$PWD/.ocmconfig`, ...) and merges them. Passing `--config` skips that lookup and uses only the files you name.
Therefore, each command needs every entry it depends on including credentials **and** signer config. The flag can be
repeated (`--config ./signer.yaml --config ~/.ocmconfig`), and later files win field by field.
{{< /callout >}}

{{< /step >}}

{{< step >}}

## Add the signing credential configuration to your .ocmconfig

Copy the following YAML into your `.ocmconfig` file.

We use the key pair you created in the [How-To: Generate Signing Keys]({{< relref "docs/guides/sign/generate-signing-keys.md" >}}).
If you already have a key pair that is located in a different location, simply update the file paths accordingly.

Identity attributes are required for credential matching. The `type` and `signature` attributes apply to every identity. The `algorithm` attribute only applies to RSA — GPG and Sigstore each have a single algorithm, so it is resolved implicitly and must not be set in the identity. See the [Consumer Identities Reference]({{< relref "docs/reference/configuration/credential-consumer-identities.md" >}}) for details.

There are two ways to configure signing credentials, either using file paths that point to your key files,
or by including the key material directly in the config file.
For more details on the supported attributes and configuration options, see
[Credential Consumer Identities Reference]({{< relref "docs/reference/configuration/credential-consumer-identities.md" >}}).

The most convenient way to configure signing credentials is to add a consumer block to your `.ocmconfig` with the key
file paths.

{{< tabs "signing-algorithm" >}}
{{< tab "RSA" >}}

Use the typed `RSACredentials/v1` credential type:

```yaml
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
            privateKeyPEMFile: /tmp/keys/private-key.pem
            publicKeyPEMFile: /tmp/keys/public-key.pem
```

`RSACredentials/v1` uses flat `camelCase` fields validated at parse time. For all supported fields, see
[Reference: Credential Types]({{< relref "docs/reference/configuration/credential-types.md" >}}).

**Key paths:**

- `privateKeyPEMFile` - Required for **signing** operations
- `publicKeyPEMFile` - Required for **verification** operations

<br>
It is also possible to configure the keys inline using `privateKeyPEM` / `publicKeyPEM`.

{{< details "Example .ocmconfig with inline keys (RSACredentials/v1)" >}}

```yaml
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
            privateKeyPEM: |
              -----BEGIN RSA PRIVATE KEY-----
              MIIEpAIBAAKCAQEA...
              -----END RSA PRIVATE KEY-----
            publicKeyPEM: |
              -----BEGIN PUBLIC KEY-----
              MIIBIjANBgkqhkiG9w0BAQEFAAOCAQ8A...
              -----END PUBLIC KEY-----
```

{{< /details >}}

{{< /tab >}}
{{< tab "GPG" >}}

GPG signing uses a different identity type (`GPG/v1alpha1`) and ASCII-armored OpenPGP key files (`.asc`). Generate the keys via [How-To: Generate Signing Keys → GPG]({{< relref "docs/guides/sign/generate-signing-keys.md" >}}) first.

Use the typed `GPGCredentials/v1alpha1` credential type:

```yaml
type: generic.config.ocm.software/v1
configurations:
  - type: credentials.config.ocm.software
    consumers:
      - identity:
          type: GPG
          signature: default
        credentials:
          - type: GPGCredentials/v1alpha1
            privateKeyPGPFile: /tmp/keys/signing-key.asc
            publicKeyPGPFile: /tmp/keys/verify-key.asc
```

`GPGCredentials/v1alpha1` uses flat `camelCase` fields validated at parse time. For all supported fields, see
[Reference: Credential Types]({{< relref "docs/reference/configuration/credential-types.md" >}}).

**Key paths:**

- `privateKeyPGPFile` - Required for **signing** operations (ASCII-armored OpenPGP private key)
- `publicKeyPGPFile` - Required for **verification** operations (ASCII-armored OpenPGP public key)

<br>
It is also possible to configure the keys inline using `privateKeyPGP` / `publicKeyPGP`.

{{< details "Example .ocmconfig with inline keys (GPGCredentials/v1alpha1)" >}}

```yaml
type: generic.config.ocm.software/v1
configurations:
  - type: credentials.config.ocm.software
    consumers:
      - identity:
          type: GPG
          signature: default
        credentials:
          - type: GPGCredentials/v1alpha1
            privateKeyPGP: |
              -----BEGIN PGP PRIVATE KEY BLOCK-----
              ...
              -----END PGP PRIVATE KEY BLOCK-----
            publicKeyPGP: |
              -----BEGIN PGP PUBLIC KEY BLOCK-----
              ...
              -----END PGP PUBLIC KEY BLOCK-----
```

{{< /details >}}

{{< callout context="note" >}}
For passphrase-protected private keys, add a top-level `passphrase: <secret>` field next to `privateKeyPGPFile`. OCM unlocks the key in memory; with `GODEBUG=fips140=only`, protected keys are rejected. For `keyringFingerprint`, OCM also sends the passphrase to `gpg` on standard input to export the key.
{{< /callout >}}

If your keyring contains multiple keys, pin the one to use by adding `keyFingerprint` to the GPG signer (set in the [GPG sign tutorial]({{< relref "docs/guides/sign/sign-with-gpg.md" >}})), next to the handler type rather than in the credentials.

To use a key from your GnuPG keyring instead of key files, set `keyringFingerprint` in the credentials to the **full** fingerprint (40 or 64 hex characters) of the key, and optionally `keyringHome` to a non-default GnuPG home directory. Remove the key file fields — they are mutually exclusive with `keyringFingerprint`. OCM runs only `gpg --export` / `gpg --export-secret-keys`; all cryptography runs in OCM. Hardware-token keys are not supported.

```yaml
credentials:
  - type: GPGCredentials/v1alpha1
    keyringFingerprint: B118BE3A32BE4AF28E37E881167C7102F8AC81E4
    keyringHome: /path/to/gnupg   # optional; defaults to gpg's default
    passphrase: my-secret         # optional; needed for passphrase-protected keyring keys
```

{{< /tab >}}
{{< tab "Notation" >}}

Notation signing uses a different identity type (`Notation/v1`) and X.509 certificate chains. The signer certificate needs a `digitalSignature` key usage and should carry the `codeSigning` extended key usage (EKU), and the chain must end in a self-signed root — so generate the key pair and self-signed certificate with the `openssl` command from [Sign with Notation (Notary Project)]({{< relref "docs/guides/sign/sign-with-notation.md" >}}) first.

Use the typed `NotationCredentials/v1` credential type:

```yaml
type: generic.config.ocm.software/v1
configurations:
  - type: credentials.config.ocm.software
    consumers:
      - identity:
          type: Notation/v1
          signature: default
        credentials:
          - type: NotationCredentials/v1
            privateKeyPEMFile: /tmp/keys/notation-private-key.pem
            certificateChainPEMFile: /tmp/keys/notation-chain.pem
            trustedCACertificatesPEMFile: /tmp/keys/notation-ca.pem
```

The `Notation/v1` identity has no `algorithm` attribute — Notation has a single algorithm, so it is resolved implicitly.

`NotationCredentials/v1` uses flat `camelCase` fields validated at parse time. For all supported fields, see
[Reference: Credential Types]({{< relref "docs/reference/configuration/credential-types.md" >}}).

**Key and certificate paths:**

- `privateKeyPEMFile` - Required for **signing** operations (PKCS#1 or PKCS#8 private key)
- `certificateChainPEMFile` - Required for **signing** operations (signer leaf certificate + intermediates, embedded in the signature envelope)
- `trustedCACertificatesPEMFile` - Required for **verification** operations (the CA the signer chain must terminate at)

<br>
It is also possible to configure the material inline using `privateKeyPEM` / `certificateChainPEM` / `trustedCACertificatesPEM`; inline values take precedence over the file forms.

{{< details "Example .ocmconfig with inline material (NotationCredentials/v1)" >}}

```yaml
type: generic.config.ocm.software/v1
configurations:
  - type: credentials.config.ocm.software
    consumers:
      - identity:
          type: Notation/v1
          signature: default
        credentials:
          - type: NotationCredentials/v1
            privateKeyPEM: |
              -----BEGIN PRIVATE KEY-----
              ...
              -----END PRIVATE KEY-----
            certificateChainPEM: |
              -----BEGIN CERTIFICATE-----
              ...
              -----END CERTIFICATE-----
            trustedCACertificatesPEM: |
              -----BEGIN CERTIFICATE-----
              ...
              -----END CERTIFICATE-----
```

{{< /details >}}

{{< /tab >}}
{{< /tabs >}}
{{< /step >}}

{{< step >}}

## Test the configuration

The dry run signs in memory without persisting the signature, so it's a quick way to confirm OCM can locate your keys. Match the command to the algorithm you configured above:

{{< tabs "signing-algorithm-test" >}}
{{< tab "RSA" >}}
**RSA** (uses the default RSA handler, no signing configuration needed):

```bash
ocm sign cv --dry-run /tmp/helloworld/transport-archive//github.com/acme.org/helloworld:1.0.0
```

If configured correctly, the dry run completes without "no private key found" errors.

{{< details "Expected output" >}}

```text
time=2026-03-12T17:05:46.428+01:00 level=INFO msg="no signer configured, using default" algorithm=RSASSA-PSS encodingPolicy=Plain
digest:
  hashAlgorithm: SHA-256
  normalisationAlgorithm: jsonNormalisation/v4alpha3
  value: 91dd197868907487e62872695db1fa7b397fde300bcbae23e24abc188fb147ad
name: default
signature:
  algorithm: RSASSA-PSS
  mediaType: application/vnd.ocm.signature.rsa.pss
  value: 0cb48e5867575151fca94e995fc03c6df734163aed8fbee46231c9b36e59956d51df60263d8cd58e3de7662b2fbc3c4f800107d96b4fc27e7a16807388f7e5a73d2269290c0f367d0eb92d930b485054911c10e22ed1fe6c5bfab441f1af28d8deec4df8d67ca5a54fa4495510e2fff809fe8162f875d6b91a6bc1d29e7466f113a9d9d23f16956588a5792e4c7553a8ceb6f8c630aa6090aceb83e763734c33902d4697beadc65a6bc4761e6221ec49a6882bd46c87a14c5a5c24c70bf95880d0a43b176a5bf6200837ce344abff360e13f07db35290b3e1e3639a0fdc87252542965ea95231444807564c718734ccf10a5dbbb58a8b11f7df418002e6bebfa

time=2026-03-12T17:05:46.437+01:00 level=INFO msg="dry run: signature not persisted"
```

{{< /details >}}
{{< /tab >}}

{{< tab "GPG" >}}
**GPG** (requires a `GPGSigningConfiguration/v1alpha1` signer in `.ocmconfig`, see [Sign with GPG]({{< relref "docs/guides/sign/sign-with-gpg.md" >}}) for the entry):

```bash
ocm sign cv --dry-run /tmp/helloworld/transport-archive//github.com/acme.org/helloworld:1.0.0
```

If configured correctly, the dry run completes without "no private key found" errors.

{{< details "Expected output" >}}

```text
digest:
  hashAlgorithm: SHA-256
  normalisationAlgorithm: jsonNormalisation/v4alpha3
  value: 4e376182b3d535143e8e009b1e467df3a5b0c1f912c71ae432200654c355606f
name: default
signature:
  algorithm: GPG
  mediaType: application/vnd.ocm.signature.gpg
  value: |-
    -----BEGIN PGP SIGNATURE-----

    wsGpBAABCABdBYJqMYiKCRB0vWiFKz87GDUUAAAAAAAcABBzYWx0QG5vdGF0aW9u
    cy5vcGVucGdwanMub3Jnna9mTDE6s2TgixavxY2HgBYhBNFEh4hYDHyZ/JZi4XS9
    aIUrPzsYAAAOWA/+Jck5Nvq1yWxoIht6TCv0HpQKjhRy3txVemq1oJvt1a9eukvX
    ...
    DNcbgT3EjqN6YOIA1MENuzdqdwNv9SoC+Ixex0DeHVHyKsOFsuD+3uEWoNc=
    =JoWY
    -----END PGP SIGNATURE-----

time=2026-06-16T19:31:54.138+02:00 level=INFO msg="dry run: signature not persisted"
```

{{< /details >}}
{{< /tab >}}
{{< tab "Notation" >}}
**Notation** (requires a `NotationSigningConfiguration/v1alpha1` signer in `.ocmconfig`, see [Sign with Notation (Notary Project)]({{< relref "docs/guides/sign/sign-with-notation.md" >}}) for the entry):

```bash
ocm sign cv --dry-run /tmp/helloworld/transport-archive//github.com/acme.org/helloworld:1.0.0
```

If configured correctly, the dry run completes without "no private key found" errors.

{{< details "Expected output" >}}

```text
digest:
  hashAlgorithm: SHA-256
  normalisationAlgorithm: jsonNormalisation/v4alpha1
  value: 91dd197868907487e62872695db1fa7b397fde300bcbae23e24abc188fb147ad
name: default
signature:
  algorithm: Notation/v1alpha1
  mediaType: application/jose+json
  value: eyJwYXlsb2FkIjoiZXlKMFlYSm5aWFJCY25ScFptRmpkQ0k2...

time=2026-06-16T19:31:54.138+02:00 level=INFO msg="dry run: signature not persisted"
```

{{< /details >}}
{{< /tab >}}
{{< /tabs >}}
{{< /step >}}

{{< /steps >}}

### Configure multiple signing identities

For different environments (e.g., dev and prod) you can create different key pairs and
give the credentials entry one consumer block per `signature` name. This replaces the single-consumer entry shown above rather than being added next to it:

```yaml
type: generic.config.ocm.software/v1
configurations:
  - type: credentials.config.ocm.software
    consumers:
      - identity:
          type: RSA/v1alpha1
          algorithm: RSASSA-PSS
          signature: dev
        credentials:
          - type: RSACredentials/v1
            privateKeyPEMFile: /tmp/keys/dev/private-key.pem
            publicKeyPEMFile: /tmp/keys/dev/public-key.pem
      - identity:
          type: RSA/v1alpha1
          algorithm: RSASSA-PSS
          signature: prod
        credentials:
          - type: RSACredentials/v1
            privateKeyPEMFile: /tmp/keys/prod/private-key.pem
            publicKeyPEMFile: /tmp/keys/prod/public-key.pem
```

The same name also selects the signer: a `signing.config.ocm.software/v1alpha1` entry with `signature: prod` applies to `prod` only, and an entry without a `signature` applies wherever no scoped entry matches. See [Sign Component Versions]({{< relref "docs/guides/sign/_index.md" >}}).

Specify the signature name when signing:

```bash
ocm sign cv --dry-run --signature dev /tmp/helloworld/transport-archive//github.com/acme.org/helloworld:1.0.0
ocm sign cv --dry-run --signature prod /tmp/helloworld/transport-archive//github.com/acme.org/helloworld:1.0.0
```

## Identity Attributes Reference

The consumer identity for RSA signing/verification supports these attributes:

| Attribute   | Required | Description                                                                                                              |
|-------------|----------|--------------------------------------------------------------------------------------------------------------------------|
| `type`      | Yes      | Must be `RSA/v1alpha1`                                                                                                   |
| `algorithm` | Yes      | `RSASSA-PSS` (default) or `RSASSA-PKCS1-V1_5`. Required for credential matching — the lookup always includes this field. |
| `signature` | Yes      | Logical name for this key configuration (default: `default`). Must match the `--signature` CLI flag.                     |

## Troubleshooting

### Symptom: "no private key found"

**Cause:** OCM cannot find a matching consumer entry in `.ocmconfig`.

**Fix:** Ensure:

- The key file path is correct and the file exists (`privateKeyPEMFile` for RSA, `privateKeyPGPFile` for GPG)
- The `algorithm` attribute is present in the identity (e.g. `algorithm: RSASSA-PSS`).
  See [Consumer Identities Reference]({{< relref "docs/reference/configuration/credential-consumer-identities.md" >}}).
- The `signature` name matches what you're using (or is `default` if not specified)
- The file is valid YAML with correct indentation

### Symptom: "permission denied" reading key file

**Cause:** Key file has restrictive permissions.

**Fix:** Ensure your user can read the key file:

```bash
chmod 600 /tmp/keys/private-key.pem
ls -la /tmp/keys/private-key.pem
```

## CLI Reference

| Command                                                                                                              | Description                     |
|----------------------------------------------------------------------------------------------------------------------|---------------------------------|
| [`ocm sign cv --dry-run --config .ocmconfig`]({{< relref "docs/reference/ocm-cli/ocm_sign_component-version.md" >}}) | Test signing configuration      |
| [`ocm verify cv`]({{< relref "docs/reference/ocm-cli/ocm_verify_component-version.md" >}})                           | Test verification configuration |

## Next Steps

- [Guides: Sign Component Versions]({{< relref "docs/guides/sign/_index.md" >}}) - Sign components with your configured
  credentials
- [Guides: All verification methods]({{< relref "docs/guides/sign/_index.md#verify-a-signature" >}}) - Verify signatures using public
  keys

## Related Documentation

- [Guides: Generate Signing Keys]({{< relref "docs/guides/sign/generate-signing-keys.md" >}}) - Create the key pair needed for this
  configuration
- [Concept: Signing and Verification]({{< relref "docs/concepts/signing-and-verification-concept.md" >}}) - Understand how OCM signing
  works
