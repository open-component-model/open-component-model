---
title: "HTTP Checksum"
description: "Complete reference for OCM HTTP checksum verification: schema, checksum modes, precedence rules, and the access-side fast path."
icon: "🔒"
weight: 4
toc: true
aliases:
  - /docs/reference/checksum-http-configuration/
  - /docs/reference/http-checksum-configuration/
---

This page is the technical reference for OCM HTTP checksum verification — the
mechanism that ties a downloaded HTTP artifact to a source-side digest without
putting the checksum policy into the component descriptor. Both the
[`Wget/v1` input]({{< relref "input-and-access-types.md" >}}#wgetv1-input) and
the [`Wget/v1` access]({{< relref "input-and-access-types.md" >}}#wgetv1-access)
digest processor consult the same configuration, so a mirror trusted for the
input side is also trusted when the descriptor is refreshed.

For a task-oriented walkthrough, see
[Working with HTTP Resources]({{< relref "docs/guides/pack/add-http-resources.md" >}}#checksum-verification).

## Configuration Type

Checksum policy is controlled by the
`checksum.http.config.ocm.software/v1alpha1` configuration type, embedded in
the standard OCM configuration file alongside
[`http.config.ocm.software/v1alpha1`]({{< relref "http-client.md" >}}):

```yaml
type: generic.config.ocm.software/v1
configurations:
  # transport-level knobs — timeouts, TLS, retries
  - type: http.config.ocm.software/v1alpha1
    timeout: 30s

  # checksum-verification knobs — how downloaded HTTP bytes are verified
  - type: checksum.http.config.ocm.software/v1alpha1
    mode: Prefer   # default when omitted
    hosts:
      "repo.example.com":
        mode: Require
      "untrusted.example.com":
        checksumFile: false
```

By default the CLI looks for configuration in `$HOME/.ocmconfig`. Pass
`--config <file>` to use a different file.

## Schema

The schema below defines the full structure of the
`checksum.http.config.ocm.software/v1alpha1` type as specified by
[JSON Schema 2020-12](https://json-schema.org/draft/2020-12/schema).

---

{{< schema-renderer url="/schemas/bindings/go/configuration/checksum/http/v1alpha1/Config.schema.json" >}}

---

## Checksum Modes

The `mode` field selects how checksum verification behaves. It can be set at
the top level (applying to all hosts) and overridden per host in the `hosts`
map.

Checksum verification starts with headers: OCM understands the IETF-standard
[RFC 9530](https://www.rfc-editor.org/rfc/rfc9530) `Content-Digest` field and
the non-standard `x-checksum-sha256`/`x-checksum-sha1`/`x-checksum-md5` family
(plus `x-goog-meta-*` and `x-amz-meta-*` variants).

On the access side, when response headers advertise no SHA-256 or SHA-512
checksum (and `checksumFile` is not set to `false`), OCM also requests the
SHA-256 checksum file next to the artifact (`<artifact URL>.sha256`, the
Maven convention) with the same headers and credentials. If it contains a
usable SHA-256 hex value, it satisfies both `Require` and `Prefer` without
an artifact body download.

Input resources and by-value downloads also use the checksum file (unless
`checksumFile: false`) when response headers advertise no accepted checksum.
OCM verifies the streamed bytes against it. This check uses the actual
download response, without an additional HEAD, and reads the checksum file at
most once per blob.

During body verification, the artifact response stays open while the checksum
file is fetched. A custom HTTP/1 client must leave connection capacity for
that request while artifact responses are open.

Checksum-file requests are limited to GET requests with no body and a URL
path that does not end in `/`. On the access fast path, the request is only
issued when HEAD returns 2xx, 405, or 501. Set `checksumFile: false`
globally or per host to disable checksum-file lookup.

Limitations of checksum files:

- On the access fast path, the recorded digest is the value the server
  publishes — OCM does not compare it with the artifact bytes. If an artifact
  and its `.sha256` file are replaced together, verification (including
  `verificationPolicy: Always` in the Kubernetes controller) passes without
  downloading the artifact. Conversely, a stale `.sha256` file causes
  verification and download to fail. Set `checksumFile: false` for hosts
  where `.sha256` files should not be trusted.
- Single-entry files must start with a 64-character hex SHA-256 (bare hash or
  GNU `sha256sum` output). Multi-line files select the entry whose filename
  matches the artifact's URL basename and are rejected if none matches or if
  multiple entries disagree. BSD format (`SHA256 (app.tgz) = <hash>`) is not
  recognized and counts as no checksum file.
- A static `.sha256` file cannot describe content that varies by request
  header (for example, a custom `Accept` header).

### `Require`

- **Access side:** issues HEAD and pins the digest from a checksum header, or
  from the SHA-256 checksum file unless `checksumFile: false`. Aborts if
  neither supplies a usable checksum.
- **Input side:** downloads the body and verifies the bytes against a
  checksum header, or against the SHA-256 checksum file unless
  `checksumFile: false`. Fails if neither supplies an accepted checksum.

Use this mode when every mirror is expected to supply a checksum.

### `Prefer` (default) {#mode-default}

This is the default when `mode` is not set.

- **Access side:** checks response headers via HEAD, then the SHA-256
  checksum file unless `checksumFile: false`. If neither supplies a usable
  checksum, downloads the body and hashes it as SHA-256.
- **Input side:** downloads the body and verifies against a checksum header,
  or against the SHA-256 checksum file unless `checksumFile: false`. If
  neither supplies an accepted checksum, records SHA-256 unverified.

### `Skip`

- **Access side:** never consults source-advertised checksums; always
  downloads the body and hashes it as SHA-256.
- **Input side:** downloads and hashes as SHA-256 without verification.

Use this mode when the source is trusted transport-wise but exposes no
digest headers.

## Precedence

For a given wget URL, the effective `mode` and `checksumFile` settings are
each resolved independently as (tightest wins):

1. A matching `hosts.<host>` entry where the field is set.
   Entries keyed `host:port` win over bare-hostname entries (case-insensitive
   host matching).
2. The top-level `mode` or `checksumFile`.
3. Defaults: `mode: Prefer`, `checksumFile: true`.

A pinned `digest` on the resource itself is checked against the same authority
as the mode — the downloaded bytes on the input path, the source-advertised
checksum on the access fast path. Pinned and mode are each verified
independently, never against each other.

## Input Side — Always Downloads, Always SHA-256

The wget input embeds the download as a local blob, so the resource identity
*is* those bytes. The input method therefore:

- Always streams the body to disk.
- Always records `SHA-256` with `genericBlobDigest/v1`.
- (When the mode enables verification) also verifies the bytes against
  whatever algorithm the source advertises in response headers, or against
  the SHA-256 checksum file when no accepted header checksum is available.

{{< callout context="note" >}}
Verification and storage are decoupled: the mode may verify against any
advertised algorithm (Maven repos often ship SHA-1/MD5), but the recorded
digest is **always SHA-256** with `genericBlobDigest/v1`, so no weak algorithm
leaks into the descriptor, OCI storage, or signing. A mismatch fails
construction before anything is stored.
{{< /callout >}}

## Access Side — Pin From Source, No Body Download {#access-digest}

A `Wget/v1` **access** references bytes on a remote server that any consumer
will re-fetch on demand. Whenever the mode enables it, the access-side digest
processor pins the resource digest from HEAD response headers or the SHA-256
checksum file. **The artifact body is never fetched** unless the mode falls
back to a download-and-hash.

```yaml
type: generic.config.ocm.software/v1
configurations:
  - type: checksum.http.config.ocm.software/v1alpha1
    mode: Require
    hosts:
      "legacy-mirror.example.com":
        mode: Skip
```

Semantics:

- The digest processor issues **one HEAD** to the artifact URL, then requests
  the SHA-256 checksum file if needed and allowed. It **never fetches the
  artifact body** unless the mode falls through to the download-and-hash path.
- The processor pins only a source-advertised **SHA-256** or **SHA-512** digest
  (SHA-256 preferred) — the algorithms OCM/OCI storage and signing accept on a
  resource. Recording a weaker algorithm would make the component
  un-transferable by value, so SHA-1/MD5 offers are ignored on this fast path.
  The recorded digest carries `normalisationAlgorithm: genericBlobDigest/v1`;
  it is a legitimate pin because any downstream consumer re-fetches from the
  same source and re-verifies against the same authority.
- If neither the headers nor the checksum file supplies a usable
  SHA-256/SHA-512 digest, `Require` aborts without downloading. `Prefer` falls
  through to a download-and-hash path (SHA-256), so a source that ships only
  SHA-1/MD5 still yields a self-describing SHA-256 pin.
- When the resource already carries a pinned `digest`, its algorithm and value
  MUST agree with the source-advertised digest for the same algorithm; a
  mismatch is a hard error.

{{< callout context="caution" >}}
The fast path applies to the access side only. Transferring a `Wget/v1` access
**by value** (with a local blob uploader configuration) promotes it to a `LocalBlob/v1` and re-runs
the input-side rules, re-digesting the streamed bytes as SHA-256 regardless of
this configuration — every local blob stays self-describing.
{{< /callout >}}

## Credential Scoping

HEAD and `.sha256` checksum-file requests reuse the artifact's OCM credentials
against the artifact URL's exact origin (scheme + host + port). Redirects on
the credentialed client are hard-disabled: a 3xx cannot forward credentials
across an origin change.

## Related Documentation

- [Guides: Working with HTTP Resources]({{< relref "docs/guides/pack/add-http-resources.md" >}}) - task-oriented walkthrough of the wget input and access types
- [Reference: Input and Access Types]({{< relref "input-and-access-types.md" >}}#wgetv1-input) - field reference for the `Wget/v1` input and access types
- [Reference: HTTP Client Configuration]({{< relref "http-client.md" >}}) - the transport-level `http.config.ocm.software/v1alpha1` configuration
- [Reference: Credential Consumer Identities: HTTP]({{< relref "credential-consumer-identities.md" >}}#wget) - identity attributes and matching rules for `HTTP/v1` consumers
