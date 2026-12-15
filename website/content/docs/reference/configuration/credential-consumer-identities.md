---
title: "Credential Consumer Identities"
description: "Complete reference for OCM credential consumer identity types, their required and optional attributes, and the credentials they accept."
icon: "🔑"
weight: 2
toc: true
aliases:
  - /docs/reference/credential-consumer-identities/
---

This page is the technical reference for credential consumer identities — the key-value maps OCM uses to look up credentials for a given operation. For a high-level introduction, see [Credential System]({{< relref "docs/concepts/credential-system.md" >}}).

For the credential types that go in the `credentials:` field of each consumer entry,
see [Reference: Credential Types]({{< relref "credential-types.md" >}}).

## Overview

Every time OCM needs credentials (accessing a registry, signing a component version), it constructs a **lookup identity
** — a map of string attributes describing what it needs credentials for. The credential system then searches configured
consumers for a matching entry.

A consumer entry in `.ocmconfig` looks like this:

```yaml
type: generic.config.ocm.software/v1
configurations:
  - type: credentials.config.ocm.software
    consumers:
      - identity:
          type: <identity-type>
          # ... type-specific attributes
        credentials:
          - type: Credentials/v1
            properties:
            # ... key-value credential properties
```

The consumer identity type is extensible — any string in `Name` or `Name/Version` format can be used.
Plugins and integrations can introduce additional types (e.g. `AWSSecretsManager`, `HashiCorpVault`, `MavenRepository`).
The following types are defined by the core OCM modules:

| Identity Type                                 | Used For                                            |
|-----------------------------------------------|-----------------------------------------------------|
| [`OCIRegistry`](#ociregistry)                 | Authenticating against OCI registries               |
| [`HelmChartRepository`](#helmchartrepository) | Authenticating against HTTP(S) Helm repositories    |
| [`HTTP`](#wget)                               | Authenticating against plain HTTP/HTTPS servers     |
| [`S3`](#s3)                                   | Authenticating against S3 and S3-compatible buckets |
| [`GitHubRepository`](#githubrepository)       | Authenticating against the GitHub REST API          |
| [`Git`](#git)                                 | Authenticating against Git servers (HTTPS and SSH)  |
| [`RSA/v1alpha1`](#rsav1alpha1)                | Providing signing and verification keys             |
| [`Notation/v1`](#notationv1)                  | Providing signing and verification keys             |
| [`TSA/v1alpha1`](#tsav1alpha1)                | Providing RFC 3161 timestamp verification roots     |

### Path Patterns {#path-patterns}

For every identity type, the `path` attribute of a consumer entry is a glob pattern matched against the whole path of
the lookup identity, with `/` as separator. An entry without `path` matches every path.

| Pattern  | Matches                                                          | Example                                                       |
|----------|------------------------------------------------------------------|---------------------------------------------------------------|
| `*`      | Any characters within one path segment (does not cross `/`)      | `my-org/*` matches `my-org/repo`, not `my-org/team/repo`      |
| `**`     | Any characters across segments (crosses `/`)                     | `my-org/**` matches `my-org/repo` and `my-org/team/repo`      |
| `?`      | Exactly one character other than `/`                             | `repo-?` matches `repo-a`                                     |
| `[abc]`  | One character of the set; `[a-z]` for a range                    | `v[12]` matches `v1` and `v2`                                 |
| `[!abc]` | One character not in the set; `[^abc]` works as well             | `v[!1]` matches `v2`, not `v1`                                |
| `{a,b}`  | Any of the comma-separated alternatives, which may contain globs | `{my-org,my-org/**}` matches `my-org` and everything below it |
| `\`      | Escapes the next character, so it matches literally              | `my-org/\*` matches only `my-org/*`                           |

Quote patterns that start with `*`, `[`, or `{` in YAML, for example `path: "{my-org,my-org/**}"`. Unquoted, YAML reads
them as an alias, a sequence, or a mapping.

OCM v1 scoped entries with a `pathprefix` attribute instead. OCM still accepts `pathprefix: <prefix>`, converts it into
`path: "{<prefix>,<prefix>/**}"`, and logs a warning. If an entry sets both, `path` wins. See
[Migrate Legacy Credentials]({{< relref "docs/changelog/migrate-legacy-credentials.md" >}}).

### Scheme and Port Matching {#scheme-and-port}

For every identity type, the `scheme` and `port` attributes are compared by the shared URL matcher that the per-type matching sections below refer to:

- `oci` is equivalent to `https`.
- An omitted `scheme` matches any scheme; two explicit schemes must be equal.
- When a `scheme` is set, its default port is applied (`https` and `oci` use `443`, `http` uses `80`), so `https://host` and `https://host:443` are equivalent.
- When neither side sets a `scheme`, a well-known port on the request supplies it (`443` implies `https`, `80` implies `http`), so a scheme-less `host:443` request matches an entry with no port just like `https://host` does. This inference is request-side only, so an entry that sets `port: "443"` without a scheme does not match a request that omits the port; use a hostname-only entry to cover the default ports (443/80) on a host.
- A non-standard port has no implied scheme and must be configured explicitly.

Most identities are derived from a URL that already carries a scheme, so the well-known-port inference mainly affects scheme-less references such as OCM OCI references like `host:443//component`. A hostname-only entry and the same host scoped to `port: "443"` both match a scheme-less `host:443` request, and the entry that comes first in the config wins.

---

## OCIRegistry

Used when OCM accesses an OCI registry — pushing, pulling, or resolving component versions and resources. Helm charts
in an `oci://` repository use this identity too, see [OCI-based Helm repositories](#helm-oci).

### Identity Attributes

| Attribute  | Required | Description                                                                                                                         |
|------------|----------|-------------------------------------------------------------------------------------------------------------------------------------|
| `type`     | Yes      | Must be `OCIRegistry/v1`                                                                                                            |
| `hostname` | Yes      | Registry hostname (e.g. `ghcr.io`, `registry.example.com`)                                                                          |
| `path`     | No       | Repository path. Supports glob patterns (`*` matches one path segment). If omitted, matches any path on the hostname.               |
| `scheme`   | No       | URL scheme (`https`, `http`, `oci`). `oci` and `https` are equivalent. If omitted or empty, matches any scheme.                     |
| `port`     | No       | Port as string. With `scheme`: `https`/`oci`=`443`, `http`=`80`; else a request's `443`/`80` imply the scheme.                      |

### Credential Properties

| Property       | Description                                                            |
|----------------|------------------------------------------------------------------------|
| `username`     | Username for basic authentication                                      |
| `password`     | Password for basic authentication                                      |
| `accessToken`  | Bearer token sent directly to the registry (Docker token flow)         |
| `refreshToken` | OAuth2 refresh token exchanged for an access token before each request |

Token fields take precedence over `username`/`password` when both are present. Use [`OCICredentials/v1`]({{< relref "credential-types.md#ocicredentialsv1" >}}) for the full typed field reference.

### Matching Behavior

Matching runs three chained checks — all must pass:

1. **Path matcher** — compares `path` as a glob ([Path Patterns](#path-patterns)). `*` matches within one segment,
   `**` matches across `/`. If the configured entry has no `path`, any request path is accepted.
2. **URL matcher** — compares `scheme`, `hostname`, and `port` as described in [Scheme and Port Matching](#scheme-and-port).
3. **Equality matcher** — all remaining attributes (like `type`) must be exactly equal.

**First match wins**: OCM checks the consumer entries in config order and uses the first entry that matches, so put specific entries before general entries. If more than one configuration file defines credentials, the entries of a file that loads later come before the entries of earlier files, so a later file overrides an earlier one. If the same identity occurs in more than one entry, OCM uses it from the first entry and ignores it in the later entries; that is how a later file overrides an earlier one. The other identities of those later entries still apply. OCM logs a warning if an earlier entry matches the identity of a later entry, because the later entry is then never selected for its own identity. This usually means that a general entry comes before a specific one.

For detailed matching examples and edge cases, see [Tutorial: Understand Credential Resolution]({{< relref "docs/concepts/credential-resolution.md" >}}).

### Examples

**Hostname only** — matches all paths on `ghcr.io`:

```yaml
- identity:
    type: OCIRegistry/v1
    hostname: ghcr.io
  credentials:
    - type: OCICredentials/v1
      username: my-user
      password: ghp_token
```

**Hostname + path glob** — matches any single-segment path under `my-org/`:

```yaml
- identity:
    type: OCIRegistry/v1
    hostname: ghcr.io
    path: my-org/*
  credentials:
    - type: OCICredentials/v1
      username: org-user
      password: ghp_org_token
```

**Hostname + scheme + port** — matches only HTTPS on a custom port:

```yaml
- identity:
    type: OCIRegistry/v1
    hostname: registry.internal
    scheme: https
    port: "8443"
  credentials:
    - type: OCICredentials/v1
      username: internal-user
      password: internal_pass
```

---

## HelmChartRepository

Used when OCM accesses a remote HTTP(S) Helm chart repository — pulling or resolving Helm charts referenced as
resources. The identity is derived from the Helm repository URL using the same URL-based attributes as `OCIRegistry`.

{{< callout context="note" >}}
For a Helm repository with the `oci` scheme (`oci://...`), configure an `OCIRegistry/v1` entry with
`OCICredentials/v1`, not `HelmChartRepository/v1`. A `HelmChartRepository/v1` entry never matches an `oci://` chart.
See [OCI-based Helm repositories](#helm-oci).
{{< /callout >}}

### Identity Attributes

| Attribute  | Required | Description                                                                    |
|------------|----------|--------------------------------------------------------------------------------|
| `type`     | Yes      | Must be `HelmChartRepository/v1`                                               |
| `hostname` | Yes      | Repository hostname (e.g. `charts.example.com`, `registry.example.com`)        |
| `path`     | No       | Repository path (e.g. `stable`). If omitted, matches any path on the hostname. |
| `scheme`   | No       | URL scheme (`https`, `http`). If omitted, matches any scheme.                  |
| `port`     | No       | Port number as string. See [Scheme and Port Matching](#scheme-and-port).       |

### Credential Properties

| Property   | Description                  |
|------------|------------------------------|
| `username` | Repository username          |
| `password` | Repository password or token |

### Examples

**HTTPS Helm repository:**

```yaml
- identity:
    type: HelmChartRepository/v1
    hostname: charts.example.com
    path: stable
  credentials:
    - type: HelmHTTPCredentials/v1
      username: helm-user
      password: helm-token
```

### OCI-based Helm repositories {#helm-oci}

A chart in an `oci://` repository is an OCI repository. OCM looks it up as `OCIRegistry/v1` with `path` set to the
repository path joined with the chart name, without version, tag or digest. This is the identity an `OCIImage` access
to the same chart reference looks up, and the Helm access and the Helm input share it. For example, the access
`helmRepository: oci://registry.example.com/charts` with `helmChart: mychart:0.1.0` and the input
`helmRepository: oci://registry.example.com/charts/mychart:0.1.0` both look up:

| Attribute  | Value                  |
|------------|------------------------|
| `type`     | `OCIRegistry`          |
| `scheme`   | `oci`                  |
| `hostname` | `registry.example.com` |
| `path`     | `charts/mychart`       |

An entry with `path: charts/mychart`, `path: charts/*` or `path: charts/**` matches. `path: charts` alone does not:

```yaml
- identity:
    type: OCIRegistry/v1
    hostname: registry.example.com
    path: charts/*
  credentials:
    - type: OCICredentials/v1
      username: registry-user
      password: registry-token
```

---

## HTTP {#wget}

<a id="wget--http"></a>

Used when OCM fetches a resource over plain HTTP or HTTPS through the
[`Wget/v1` access type]({{< relref "input-and-access-types.md#wgetv1-access" >}}) and the
[`Wget/v1` input type]({{< relref "input-and-access-types.md#wgetv1-input" >}}). The identity is derived from the resource
`url`; the access type and the input type derive it identically, so a single consumer entry covers both.

### Identity Attributes

| Attribute  | Required | Description                                                                                                                            |
|------------|----------|----------------------------------------------------------------------------------------------------------------------------------------|
| `type`     | Yes      | Must be `HTTP/v1`                                                                                                                      |
| `hostname` | Yes      | Server hostname (e.g. `downloads.example.com`)                                                                                         |
| `path`     | No       | URL path without the leading `/`. Supports glob patterns (`*` matches one path segment). If omitted, matches any path on the hostname. |
| `scheme`   | No       | URL scheme (`https`, `http`). If omitted, matches any scheme. If set, must match exactly.                                              |
| `port`     | No       | Port number as string. During matching, default ports are applied when `scheme` is set: `https` defaults to `443`, `http` to `80`.     |

**Example derivation:** for `url: https://downloads.example.com/myapp/1.0.0/myapp.tar.gz`, the lookup identity is:

| Attribute  | Value                      |
|------------|----------------------------|
| `type`     | `Wget`                     |
| `hostname` | `downloads.example.com`    |
| `scheme`   | `https`                    |
| `path`     | `myapp/1.0.0/myapp.tar.gz` |

The derived `type` is the canonical `Wget`. A consumer entry written as `HTTP/v1` (or any other accepted alias) still matches it.

The URL carries no explicit port, so no `port` attribute is derived. Default ports stay implicit in the identity and
are applied by the URL matcher instead, so this identity matches a consumer entry with `port: "443"` as well as one
with no `port` at all. A URL that names its port (`https://downloads.example.com:8443/...`) does derive
`port: "8443"`.

### Credential Properties

| Property               | Description                                                                                                 |
|------------------------|-------------------------------------------------------------------------------------------------------------|
| `username`             | Username for HTTP basic authentication                                                                      |
| `password`             | Password for HTTP basic authentication                                                                      |
| `identityToken`        | Bearer token sent as `Authorization: Bearer <token>`. Takes precedence over Basic Auth.                     |
| `certificate`          | PEM-encoded client certificate for mutual TLS                                                               |
| `privateKey`           | PEM-encoded private key paired with `certificate`                                                           |
| `certificateAuthority` | PEM-encoded CA certificate used to verify the server certificate. Only applied together with `certificate`. |

Use [`HTTPCredentials/v1`]({{< relref "credential-types.md#wgetcredentialsv1" >}}) (the deprecated `WgetCredentials/v1` still resolves) for the typed field reference. The `HTTP` aliases resolve only because the wget consumer-identity type is registered in the credential graph's identity scheme; a custom graph without it would not match them.

Basic Auth and a bearer token both set the `Authorization` header and are therefore mutually exclusive. When both are
configured, the bearer token wins and a warning is logged. The mutual TLS certificate is a transport-layer credential
and combines with either of them, but it only takes effect during a TLS handshake: supplying one for an `http://` URL
logs a warning and has no effect.

### Matching Behavior

The same three chained checks as [`OCIRegistry`](#ociregistry) apply: path glob, URL ([Scheme and Port Matching](#scheme-and-port)), then exact equality on the remaining attributes.

{{< callout context="caution" >}}
Prefer `type: HTTP/v1`. The aliases `HTTP` (unversioned, deprecated), `http`, `http/v1`, `Wget`, and `Wget/v1` (the latter two are the legacy name of the
[access type]({{< relref "input-and-access-types.md#wgetv1-access" >}})) also resolve. The lowercase `wget`
spelling used by OCM v1 never matches. A non-matching entry fails silently: no credentials are resolved and the
request goes out unauthenticated, so the symptom is a `401` from the server rather than a configuration error.
{{< /callout >}}

### Examples

**Hostname only.** Matches every download from that host:

```yaml
- identity:
    type: HTTP/v1
    hostname: downloads.example.com
  credentials:
    - type: HTTPCredentials/v1
      username: download-user
      password: download-token
```

**Bearer token for a single path segment** (matches `artifacts/build.zip`, not `artifacts/ci/build.zip`):

```yaml
- identity:
    type: HTTP/v1
    hostname: api.example.com
    scheme: https
    path: artifacts/*
  credentials:
    - type: HTTPCredentials/v1
      identityToken: eyJhbGciOi...
```

**Mutual TLS against an internal server:**

```yaml
- identity:
    type: HTTP/v1
    hostname: artifacts.internal
    scheme: https
    port: "8443"
  credentials:
    - type: HTTPCredentials/v1
      certificate: |
        -----BEGIN CERTIFICATE-----
        MIIDdzCCAl+gAwIBAgIEbGVnYWw...
        -----END CERTIFICATE-----
      privateKey: |
        -----BEGIN PRIVATE KEY-----
        MIIEvQIBADANBgkqhkiG9w0BAQ...
        -----END PRIVATE KEY-----
      certificateAuthority: |
        -----BEGIN CERTIFICATE-----
        MIIDQTCCAimgAwIBAgITBmyf...
        -----END CERTIFICATE-----
```

For migrating a Wget consumer entry from OCM v1, covering the renamed identity type, the `pathprefix` to `path`
conversion, and the inverted authentication precedence, see
[Tutorial: Work with HTTP Resources]({{< relref "docs/guides/pack/add-http-resources.md#credential-changes" >}}).

---

## S3

Used when OCM reads an object from an S3 or S3-compatible bucket. This applies to the
[S3 access types (v1, v2 and unversioned)]({{< relref "input-and-access-types.md#s3v2-access" >}}) and to the
[`S3/v2` input type]({{< relref "input-and-access-types.md#s3v2-input" >}}). OCM derives the identity from
the bucket, object key and optional `endpoint`, normalizing v1 `bucket`/`key` to v2 `bucketName`/`objectKey`.
All access variants and the input type derive the same identity, so one consumer entry covers them all.

Credentials are optional. If no consumer entry matches, OCM gives no credentials to the AWS SDK. The SDK then uses its
default credential chain:

- the environment variables `AWS_ACCESS_KEY_ID`, `AWS_SECRET_ACCESS_KEY` and `AWS_SESSION_TOKEN`
- the shared AWS config files
- IAM instance roles and task roles

Use this path for in-cluster and CI setups. Short-lived role credentials are safer than static keys in `.ocmconfig`.

Public objects require explicit `anonymous: true` in an `S3Credentials/v1` entry to disable signing, even when AWS
credentials are available. The optional boolean defaults to `false`. Missing credentials, provider errors and S3
authentication errors never trigger anonymous access. Authentication settings belong only in credentials, not in
access or input specifications.

### Identity Attributes

| Attribute  | Required | Description                                                                                                                                           |
|------------|----------|-------------------------------------------------------------------------------------------------------------------------------------------------------|
| `type`     | Yes      | Must be `S3/v1`                                                                                                                                       |
| `path`     | No       | Object location as `<bucketName>/<objectKey>`. Glob patterns are allowed. `*` matches one path segment. If you omit it, the entry matches any object. |
| `hostname` | No       | Host of the `endpoint`, for example `minio.internal`. OCM derives it only for an S3-compatible store. **Do not set it for AWS S3.**                   |
| `scheme`   | No       | Scheme of the `endpoint`: `https` or `http`. If you omit it, the entry matches any scheme. If you set it, it must match exactly.                      |
| `port`     | No       | Port of the `endpoint`, as a string. If `scheme` is set, matching applies the default port: `443` for `https`, `80` for `http`.                       |

**Example derivation (AWS S3).** An access or input specification sets `bucketName: acme-artifacts` and
`objectKey: datasets/reference/1.0.0/reference.parquet`, and sets no `endpoint`. OCM derives this lookup identity:

| Attribute | Value                                                       |
|-----------|-------------------------------------------------------------|
| `type`    | `S3`                                                        |
| `path`    | `acme-artifacts/datasets/reference/1.0.0/reference.parquet` |

**Example derivation (S3-compatible store).** Add `endpoint: https://minio.internal:9000`. The endpoint supplies the
URL attributes. The path still names the object:

| Attribute  | Value                                                       |
|------------|-------------------------------------------------------------|
| `type`     | `S3`                                                        |
| `scheme`   | `https`                                                     |
| `hostname` | `minio.internal`                                            |
| `port`     | `9000`                                                      |
| `path`     | `acme-artifacts/datasets/reference/1.0.0/reference.parquet` |

`region`, `mediaType`, `version` and `usePathStyle` take no part in credential resolution.

### Credential Properties

| Property          | Description                                              |
|-------------------|----------------------------------------------------------|
| `accessKeyId`     | AWS access key ID                                        |
| `secretAccessKey` | Secret access key paired with `accessKeyId`              |
| `sessionToken`    | Session token for temporary (STS) credentials. Optional. |
| `anonymous`       | Optional boolean; default `false`. Disables signing.     |

Use [`S3Credentials/v1`]({{< relref "credential-types.md#s3credentialsv1" >}}) for the typed field reference.

When `anonymous` is false or omitted and no key or token is set, the AWS default credential chain applies. If any
key or token is set, OCM passes the static credentials to the AWS SDK. An incomplete pair therefore fails in the
SDK rather than falling back to the default chain. `anonymous: true` cannot be combined with keys or a token,
including their legacy aliases.

### Matching Behavior

The same three chained checks as [`OCIRegistry`](#ociregistry) apply:

1. Glob match on the path.
2. URL match on scheme, hostname and port ([Scheme and Port Matching](#scheme-and-port)).
3. Exact match on the remaining attributes.

Two results of this are specific to S3:

- **Do not set `hostname` in an AWS entry.** The matcher compares hostnames for equality, and an AWS lookup identity
  has no hostname. An entry with `hostname: s3.amazonaws.com` therefore never matches. Scope AWS entries by `path`,
  or do not scope them at all.
- **`*` does not cross `/`.** Most object keys contain slashes. `path: acme-artifacts/*` matches
  `acme-artifacts/build.zip`, but it does not match `acme-artifacts/datasets/reference.parquet`. To cover a whole
  bucket, use `**` (`acme-artifacts/**`), or omit `path` and scope the entry another way.

{{< callout context="caution" >}}
Write the identity type as `type: S3/v1`. The versioned form is preferred; `S3` (unversioned) still works but is deprecated.
`S3/v2` (the name of the
[access and input type]({{< relref "input-and-access-types.md#s3v2-access" >}})) does not match.

A wrong type gives no error message. OCM resolves no credentials, the AWS default credential chain takes over, and the
request uses what that chain finds. Missing credentials or access-denied errors may then occur rather than an
identity configuration error.
{{< /callout >}}

### Examples

**Anonymous access to one public object:**

```yaml
- identity:
    type: S3/v1
    path: public-bucket/path/to/object
  credentials:
    - type: S3Credentials/v1
      anonymous: true
```

**All objects in every bucket.** Use this form when one account owns everything that OCM reads:

```yaml
- identity:
    type: S3/v1
  credentials:
    - type: S3Credentials/v1
      accessKeyId: <access-key-id>
      secretAccessKey: <secret-access-key>
```

**Temporary credentials for one object:**

```yaml
- identity:
    type: S3/v1
    path: acme-artifacts/datasets/reference/1.0.0/reference.parquet
  credentials:
    - type: S3Credentials/v1
      accessKeyId: <temporary-access-key-id>
      secretAccessKey: <temporary-secret-access-key>
      sessionToken: <session-token>
```

**A self-hosted MinIO on a custom port.** The endpoint attributes separate it from AWS:

```yaml
- identity:
    type: S3/v1
    scheme: https
    hostname: minio.internal
    port: "9000"
  credentials:
    - type: S3Credentials/v1
      accessKeyId: minio-user
      secretAccessKey: minio-password
```

### Migrating from OCM v1 {#s3-identity-migration-from-ocm-v1}

The identity type is `S3` in OCM v1 and in OCM v2, but three other things changed:

| Aspect                | OCM v1                                          | OCM v2                                                 |
|-----------------------|-------------------------------------------------|--------------------------------------------------------|
| Object location       | `pathprefix`, set to `<bucket>/<key>/<version>` | `path`, set to `<bucketName>/<objectKey>` (no version) |
| Location matching     | Prefix match                                    | Glob match (`*` within a segment, `**` across `/`)     |
| Credential properties | `awsAccessKeyID`, `awsSecretAccessKey`, `token` | `accessKeyId`, `secretAccessKey`, `sessionToken`       |

```yaml
# OCM v1
- identity:
    type: S3/v1
    pathprefix: acme-artifacts/datasets
  credentials:
    - type: Credentials
      properties:
        awsAccessKeyID: <access-key-id>
        awsSecretAccessKey: <secret-access-key>
```

```yaml
# OCM v2
- identity:
    type: S3/v1
    path: acme-artifacts/datasets/**
  credentials:
    - type: S3Credentials/v1
      accessKeyId: <access-key-id>
      secretAccessKey: <secret-access-key>
```

The old **property** names are still accepted, but only in an untyped
[`Credentials/v1`]({{< relref "credential-types.md#directcredentialsv1" >}}) entry. There, OCM reads `awsAccessKeyID`,
`awsSecretAccessKey` and `token`, and maps them to `accessKeyId`, `secretAccessKey` and `sessionToken`. A typed
`S3Credentials/v1` entry accepts the new names only.

An OCM v1 entry without `pathprefix` still matches every S3 object. An entry with `pathprefix` is converted to `path`
patterns that match the prefix and every key below it. Because the OCM v2 lookup path has no version, a prefix that
ends with a version no longer matches. Replace `pathprefix` with `path`.

For the matching access specification changes, see
[Input and Access Types: Migrating from OCM v1]({{< relref "input-and-access-types.md" >}}#s3-migration-from-ocm-v1).

---

## GitHubRepository

Used when OCM resolves or downloads a resource with a `GitHub/v1` access — resolving a ref to a commit or fetching a
commit's source archive via the GitHub REST API. The identity is derived from the access's `repoUrl`. Credentials are
optional; see the note on anonymous access under
[`GitHubCredentials/v1`]({{< relref "credential-types.md#githubcredentialsv1" >}}).

### Identity Attributes

| Attribute  | Required | Description                                                                                       |
|------------|----------|---------------------------------------------------------------------------------------------------|
| `type`     | Yes      | Must be `GitHubRepository`                                                                        |
| `hostname` | Yes      | Repository hostname (e.g. `github.com`, a GitHub Enterprise host)                                 |
| `path`     | No       | Repository path (e.g. `open-component-model/open-component-model`). If omitted, matches any path. |
| `scheme`   | No       | URL scheme (`https`, `http`). If omitted, matches any scheme.                                     |
| `port`     | No       | Port number as string. If omitted, the scheme's default applies (`https` → `443`, `http` → `80`). |

### Credential Properties

| Property | Description                                |
|----------|--------------------------------------------|
| `token`  | GitHub or GitHub Enterprise access token   |

### Examples

**github.com:**

```yaml
- identity:
    type: GitHubRepository
    hostname: github.com
    path: open-component-model/open-component-model
  credentials:
    - type: GitHubCredentials/v1
      token: ghp_example_token
```

**GitHub Enterprise host:**

```yaml
- identity:
    type: GitHubRepository
    hostname: git.example.corp
  credentials:
    - type: GitHubCredentials/v1
      token: ghe_example_token
```

Omitting `path` matches every repository on that host.

---

## Git

Used when OCM fetches a repository with the
[`Git/v1` access type]({{< relref "input-and-access-types.md#gitv1-access" >}}) or the
[`Git/v1` input type]({{< relref "input-and-access-types.md#gitv1-input" >}}). The identity is derived from the
`repository` URL. The access type and the input type derive it in the same way, so one consumer entry covers both.
Credentials are optional. See [Git credential selection]({{< relref "credential-types.md#git-credential-selection" >}})
for supported types and their schemas.

### Identity Attributes

| Attribute  | Required | Description                                                                                                                        |
|------------|----------|------------------------------------------------------------------------------------------------------------------------------------|
| `type`     | Yes      | Must be `Git/v1`                                                                                                                   |
| `hostname` | Yes      | Server hostname (e.g. `gitlab.com`)                                                                                                |
| `path`     | No       | Repository path without the leading `/`. Supports glob patterns (`*` matches one path segment). If omitted, matches any path.      |
| `scheme`   | No       | Transport: `https`, `http`, `ssh` or `git`. If omitted, matches any transport. If set, must match exactly.                         |
| `port`     | No       | Port number as string. If omitted, `https` URLs match `443` and `http` URLs match `80`. For `ssh` and `git` URLs, you must set it. |

### Derivation from the repository URL

OCM derives every attribute from the URL. The port is the explicit port, or the default port of the transport. The
user part of the URL (`git@`) is never part of the identity.

| `repository`                                  | `scheme` | `hostname`        | `port` | `path`                |
|-----------------------------------------------|----------|-------------------|--------|-----------------------|
| `https://gitlab.com/group/project.git`        | `https`  | `gitlab.com`      | `443`  | `group/project.git`   |
| `http://git.example.com:8080/org/repo.git`    | `http`   | `git.example.com` | `8080` | `org/repo.git`        |
| `ssh://git@git.example.com/org/repo.git`      | `ssh`    | `git.example.com` | `22`   | `org/repo.git`        |
| `git@github.com:org/repo.git` (scp-style)     | `ssh`    | `github.com`      | `22`   | `org/repo.git`        |
| `ssh://git@git.example.com:2222/org/repo.git` | `ssh`    | `git.example.com` | `2222` | `org/repo.git`        |
| `git://git.example.com/org/repo.git`          | `git`    | `git.example.com` | `9418` | `org/repo.git`        |

OCM lowercases the scheme and hostname of the URL before matching. It does not change the identity in your
configuration, so write `scheme` and `hostname` in lowercase there. The `path` keeps a `.git` suffix if the URL has one,
so `path: org/repo` does not match `https://example.com/org/repo.git`. Use `org/*` or the exact path with `.git`.

### Matching Behavior

The same three chained checks as [`OCIRegistry`](#ociregistry) apply: path glob, URL ([Scheme and Port Matching](#scheme-and-port)), then
exact equality on the remaining attributes.

{{< callout context="caution" >}}
For an `ssh` or `git` URL, set `port` (`"22"` or `"9418"`, or the port in the URL). OCM fills in a missing default port
only for `https` and `http`, so an SSH entry without `port` never matches.

Set `scheme` when HTTPS and SSH need different credentials: an SSH key does not work for an HTTPS URL, and a token does
not work for an SSH URL. If no entry matches, OCM reports no error. It sends the request without credentials, and the
server answers with an authentication error.
{{< /callout >}}

### Examples

**All repositories of a group, over HTTPS:**

```yaml
- identity:
    type: Git/v1
    hostname: gitlab.com
    scheme: https
    path: example-group/*
  credentials:
    - type: GitHTTPSCredentials/v1
      username: oauth2
      password: glpat-example-token
```

**Every repository on a host, over SSH:**

```yaml
- identity:
    type: Git/v1
    hostname: git.example.com
    scheme: ssh
    port: "22"
  credentials:
    - type: GitSSHCredentials/v1
      privateKey: /home/user/.ssh/id_ed25519
```

### Migrating from OCM v1 {#git-identity-migration-from-ocm-v1}

The identity type is `Git` in OCM v1 and OCM v2, and the credential property names are the same. OCM v1 only matched
`pathprefix` for `file://` repositories; for remote repositories an entry with `pathprefix` never matched. OCM v2
converts `pathprefix: org` into `path: "{org,org/**}"`, so such an entry now matches the repositories below `org`.
Prefer writing `path` directly. The path includes a `.git` suffix if the repository URL has one.

---

## RSA/v1alpha1

Used when OCM signs or verifies component versions with RSA keys.

### Identity Attributes

| Attribute   | Required | Description                                                                                                                                            |
|-------------|----------|--------------------------------------------------------------------------------------------------------------------------------------------------------|
| `type`      | Yes      | Must be `RSA/v1alpha1`                                                                                                                                 |
| `algorithm` | Yes      | Signing algorithm. Must be `RSASSA-PSS` (recommended) or `RSASSA-PKCS1-V1_5`.                                                                          |
| `signature` | Yes      | Logical signature name (e.g. `default`). Must match the `--signature` flag used with `ocm sign cv`. Defaults to `default` if not specified on the CLI. |

{{< callout context="caution" >}}
**All three attributes are required.** When OCM looks up signing credentials, it always constructs a lookup identity
with `type`, `algorithm`, and `signature`. If your consumer entry omits `algorithm`, the credential system will not find
a match — even though the signing algorithm defaults to `RSASSA-PSS` internally.

If you are unsure which algorithm to use, specify `algorithm: RSASSA-PSS`.
{{< /callout >}}

### Credential Properties

| Property            | Used For     | Description                          |
|---------------------|--------------|--------------------------------------|
| `privateKeyPEM`     | Signing      | Inline PEM-encoded private key       |
| `privateKeyPEMFile` | Signing      | Path to PEM-encoded private key file |
| `publicKeyPEM`      | Verification | Inline PEM-encoded public key        |
| `publicKeyPEMFile`  | Verification | Path to PEM-encoded public key file  |

You can specify both `privateKeyPEMFile` and `publicKeyPEMFile` in the same entry to use it for both signing and
verification.

When using the legacy `Credentials/v1` `properties:` map instead of `RSACredentials/v1`, the old snake_case keys
(`private_key_pem`, `private_key_pem_file`, `public_key_pem`, `public_key_pem_file`) are still accepted as a deprecated
backward-compatibility fallback.

### Matching Behavior

Unlike OCI identities, RSA signing identities use **strict equality matching** — every attribute in the lookup identity
must be present in the configured consumer identity with the exact same value. There is no glob or subset matching.

### Examples

**Signing and verification with default settings:**

```yaml
- identity:
    type: RSA/v1alpha1
    algorithm: RSASSA-PSS
    signature: default
  credentials:
    - type: RSACredentials/v1
      privateKeyPEMFile: /path/to/private-key.pem
      publicKeyPEMFile: /path/to/public-key.pem
```

**Multiple signature identities** (e.g. dev and prod):

```yaml
- identity:
    type: RSA/v1alpha1
    algorithm: RSASSA-PSS
    signature: dev
  credentials:
    - type: RSACredentials/v1
      privateKeyPEMFile: /path/to/dev/private-key.pem
      publicKeyPEMFile: /path/to/dev/public-key.pem
- identity:
    type: RSA/v1alpha1
    algorithm: RSASSA-PSS
    signature: prod
  credentials:
    - type: RSACredentials/v1
      privateKeyPEMFile: /path/to/prod/private-key.pem
      publicKeyPEMFile: /path/to/prod/public-key.pem
```

Sign with a specific identity:

```bash
ocm sign cv --signature dev <component-version>
ocm sign cv --signature prod <component-version>
```

**Using PKCS#1 v1.5 algorithm:**

```yaml
- identity:
    type: RSA/v1alpha1
    algorithm: RSASSA-PKCS1-V1_5
    signature: legacy
  credentials:
    - type: RSACredentials/v1
      privateKeyPEMFile: /path/to/private-key.pem
```

---

## Notation/v1

Used when OCM signs or verifies component versions with a Notary Project (Notation) signature envelope.

The identity is **symmetric**: OCM uses the same `Notation/v1` identity type for both signing and verification.
This differs from Sigstore, which uses separate `SigstoreSigner/v1alpha1` and `SigstoreVerifier/v1alpha1` identities.

### Identity Attributes

| Attribute       | Required     | Description                                                                                                                                                                                                                               |
|-----------------|--------------|-------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------|
| `type`          | Yes          | Must be `Notation/v1`                                                                                                                                                                                                                     |
| `signature`     | No           | Logical signature name, matching the `--signature` flag of `ocm sign cv`. The handler always asks for it, so an entry that omits it never matches: set `signature: default` for the default signature.                                    |

### Credential Properties

| Property                       | Used For     | Description                                                                                            |
|--------------------------------|--------------|--------------------------------------------------------------------------------------------------------|
| `privateKeyPEM`                | Signing      | Inline PEM-encoded private key (PKCS#1 or PKCS#8)                                                      |
| `privateKeyPEMFile`            | Signing      | Path to PEM-encoded private key file (PKCS#1 or PKCS#8)                                                |
| `certificateChainPEM`          | Signing      | Inline PEM-encoded signer certificate chain (leaf + intermediates), embedded in the signature envelope |
| `certificateChainPEMFile`      | Signing      | Path to PEM file containing the signer's certificate chain                                             |
| `trustedCACertificatesPEM`     | Verification | Inline PEM bundle of the trusted CA certificate(s) the signer chain must terminate at                  |
| `trustedCACertificatesPEMFile` | Verification | Path to PEM bundle of trusted CA certificates                                                          |

Signing requires a private key and a certificate chain in the same entry. Verification requires the trusted CA
certificates. You can specify all of them in a single entry to use it for both signing and verification. Inline PEM
content takes precedence over the file form of the same field.

Use [`NotationCredentials/v1`]({{< relref "credential-types.md#notationcredentialsv1" >}}) for the full typed field
reference.

### Matching Behavior

Like other signing identities, Notation signing identities use **equality matching**: the attributes of the configured
consumer entry must all be present in the lookup identity with the same value. The handler always sets `signature`, so
the attribute is optional in the schema but required in practice — a consumer entry without it never matches, and an
entry whose `signature` differs from the name being signed or verified is skipped.

### Examples

**Signing and verification with default settings:**

```yaml
- identity:
    type: Notation/v1
    signature: default
  credentials:
    - type: NotationCredentials/v1
      privateKeyPEMFile: /path/to/private-key.pem
      certificateChainPEMFile: /path/to/certificate-chain.pem
      trustedCACertificatesPEMFile: /path/to/trusted-ca.pem
```

**Scope to a single signature name** (matches only `ocm sign cv --signature dev ...`):

```yaml
- identity:
    type: Notation/v1
    signature: dev
  credentials:
    - type: NotationCredentials/v1
      privateKeyPEMFile: /path/to/dev/private-key.pem
      certificateChainPEMFile: /path/to/dev/certificate-chain.pem
```

For a full walkthrough, including generating the signer key pair and certificate, see
[Sign with Notation (Notary Project)]({{< relref "docs/guides/sign/sign-with-notation.md" >}}).

---

## TSA/v1alpha1

Used **only during verification** when a signature carries an RFC 3161 timestamp. OCM resolves the root
certificates that anchor the timestamp token's PKCS#7 chain from the credential graph using a `TSA/v1alpha1`
consumer identity. The signing path does **not** consult this identity — the TSA server is selected there via the
`--tsa` / `--tsa-url` flags. See [Concept: Signing and Verification → RFC 3161 Timestamping]({{< relref "docs/concepts/signing-and-verification-concept.md#rfc-3161-timestamping" >}}).

### Identity Attributes

| Attribute  | Required | Description                                                                                                                        |
|------------|----------|------------------------------------------------------------------------------------------------------------------------------------|
| `type`     | Yes      | Must be `TSA/v1alpha1`                                                                                                             |
| `hostname` | No       | TSA server hostname (e.g. `timestamp.digicert.com`). Derived from the TSA URL label during verification.                           |
| `scheme`   | No       | URL scheme (`https`, `http`). If omitted, matches any scheme.                                                                      |
| `port`     | No       | Port number as string. Default ports are applied when `scheme` is set: `https` → `443`, `http` → `80`.                             |
| `path`     | No       | URL path of the TSA endpoint. Supports glob patterns (`*` matches one path segment). If omitted, matches any path on the hostname. |

The verifier reads the TSA URL from the unsigned `url.tsa.ocm.software/{signature}` label on the descriptor and
decomposes it into these URL attributes for URL-specific matching. A consumer entry with only `type: TSA/v1alpha1` (no URL attributes) acts as a generic
fallback that matches any TSA, including timestamps created by the OCM v1 CLI, which carry no URL.

### Credential Properties

| Property           | Description                                                                      |
|--------------------|----------------------------------------------------------------------------------|
| `rootCertsPEM`     | Inline PEM bundle of root CA certificates for the TSA's PKCS#7 timestamp chain   |
| `rootCertsPEMFile` | Path to a PEM file containing root CA certificates for the TSA's timestamp chain |

`rootCertsPEM` takes precedence over `rootCertsPEMFile` when both are set. Without a matching entry, timestamp
verification degrades to structural-only mode (PKCS#7 parsing and imprint match, no chain verification) and a warning
is logged. Credential resolution errors other than "not found" fail the verification. Use [`TSACredentials/v1alpha1`]({{< relref "credential-types.md#tsacredentialsv1alpha1" >}}) for the typed
field reference.

When using the legacy `Credentials/v1` `properties:` map instead of `TSACredentials/v1alpha1`, the snake_case keys
(`root_certs_pem`, `root_certs_pem_file`) are accepted as a deprecated backward-compatibility fallback.

### Matching Behavior

The same three chained checks as [`OCIRegistry`](#ociregistry) apply: path glob, URL ([Scheme and Port Matching](#scheme-and-port)), then exact equality on the remaining attributes. A generic entry with no URL attributes matches
any TSA URL; a URL-specific entry is preferred when its attributes match.

### Examples

**URL-specific TSA roots** (matches only DigiCert's timestamp endpoint):

```yaml
- identity:
    type: TSA/v1alpha1
    hostname: timestamp.digicert.com
    scheme: http
  credentials:
    - type: TSACredentials/v1alpha1
      rootCertsPEMFile: /path/to/digicert-tsa-root.pem
```

**Generic fallback** (matches any TSA — useful when a single trust bundle covers all TSAs you use):

```yaml
- identity:
    type: TSA/v1alpha1
  credentials:
    - type: TSACredentials/v1alpha1
      rootCertsPEMFile: /path/to/tsa-roots.pem
```

---

## Complete Configuration Example

A single `.ocmconfig` combining registry credentials (with Docker fallback) and signing credentials:

```yaml
type: generic.config.ocm.software/v1
configurations:
  - type: credentials.config.ocm.software
    consumers:
      # OCI registry — hostname catch-all
      - identity:
          type: OCIRegistry/v1
          hostname: ghcr.io
        credentials:
          - type: OCICredentials/v1
            username: my-user
            password: ghp_token
      # RSA signing — default signature
      - identity:
          type: RSA/v1alpha1
          algorithm: RSASSA-PSS
          signature: default
        credentials:
          - type: RSACredentials/v1
            privateKeyPEMFile: /path/to/private-key.pem
            publicKeyPEMFile: /path/to/public-key.pem
    # Docker config fallback for registries not matched above
    repositories:
      - repository:
          type: DockerConfig/v1
          dockerConfigFile: "~/.docker/config.json"
```

## Discovering Credential Types at Runtime

Use `ocm describe types credentials` to list all credential types registered in your OCM installation — including any
added by installed plugins — and `ocm describe types credentials <type>` to inspect the fields of a specific type.

---

## Related Documentation

- [Concept: Credential System]({{< relref "docs/concepts/credential-system.md" >}}) - How the credential system works
- [Reference: Credential Types]({{< relref "credential-types.md" >}}) - All built-in typed credential types and their
  fields
- [Concept: Understand Credential Resolution]({{< relref "docs/concepts/credential-resolution.md" >}}) - Step-by-step
  matching examples for OCI registries
- [Guides: Configure Credentials for Multiple Registries]({{< relref "docs/guides/transfer/configure-registry-credentials.md" >}}) - Task-oriented registry credential setup
- [Guides: Configure Credentials for Signing]({{< relref "configure-signing-credentials.md" >}}) - Task-oriented signing
  credential setup
