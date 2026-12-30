# Package Registry Access and Input Types

* **Status**: proposed
* **Deciders**: Maintainers
* **Date**: 2026-12-23

Technical Story: Define a common design for package-registry access and input types across ecosystems (npm in [ocm-project#835](https://github.com/open-component-model/ocm-project/issues/835) / [#1385](https://github.com/open-component-model/ocm-project/issues/1385), Maven in [#836](https://github.com/open-component-model/ocm-project/issues/836) / [#1386](https://github.com/open-component-model/ocm-project/issues/1386), and PyPI in [#1302](https://github.com/open-component-model/ocm-project/issues/1302)) so each binding follows the same rules for downloads, digests, pinning, credentials, and uploads.

## Context and Problem Statement

OCM v2 supports generic HTTP downloads (`Wget/v1` / `HTTP/v1`) and vendor-specific uploaders for Nexus and Artifactory. Users can push and pull individual package tarballs with those today, but several gaps remain:

* Existing OCM v1 `npm` access and input specs (and their `SHA-256` `genericBlobDigest/v1` digests) are not supported in OCM v2.
* Registry layouts differ across providers. Scoped npm packages drop the scope in the tarball filename, Nexus does not serve the npm version metadata endpoint, and tarballs can be served from different paths or hosts than the registry base URL.
* Generic HTTP downloads do not check ecosystem metadata integrity fields such as npm `dist.integrity` or `dist.shasum`.
* Existing vendor uploaders rewrite transferred npm packages to vendor-specific `Wget/v1` URLs instead of keeping native package coordinates. There is no generic `npm publish` uploader.

At the same time, single-package access types do not solve full build-time dependency resolution. In-cluster Node.js builds need lockfiles, transitive graphs, optional platform binaries, and peer dependencies, which do not map well to hundreds of individual OCM resources. Built frontend bundles are usually better represented as local blobs, plain HTTP resources, or OCI artifacts. Native package-registry bindings therefore need a narrow, shared scope before more ecosystem PRs diverge (see closed draft PR [#3634](https://github.com/open-component-model/open-component-model/pull/3634) for npm).

## Decision Drivers

* Backwards compatibility with OCM v1 access specs, input specs, and recorded digests where a v1 type existed (`npm`, `npm/v1`).
* Consistent rules across npm, Maven, and PyPI for digests (per [ADR 0033](0033_resource_digest_rules.md)), pinning, credentials, and `file://` handling.
* Native registry-to-registry transfer without degrading package coordinates to raw HTTP URLs.
* Minimal coupling and no duplication of unrelated HTTP/TLS/retry plumbing.
* Safe defaults: no credential leaks to third-party download hosts, no executing external package-manager CLIs.

## Considered Options

* Option 1: Keep `HTTP/v1` (`Wget/v1`) and vendor uploaders only
* Option 2: Static alias or URL rewrite from package access types to `HTTP/v1`
* Option 3: Thin proxy adapter resolving metadata and delegating downloads to `wget`
* Option 4: Native per-ecosystem bindings built directly on `bindings/go/http`

## Decision Outcome

Chosen [Option 4](#option-4): "Native per-ecosystem bindings built directly on `bindings/go/http`".

Justification:

* Keeps ecosystem logic (metadata fallback, integrity checks, pinning, and publish/upload) in one place per binding without extra credential or access mapping layers.
* Satisfies OCM v1 compatibility for `npm` access, input, credentials, and `SHA-256` digests without working around `wget`'s header-digest peeking or reversed credential precedence.
* Avoids coupling new bindings to `bindings/go/wget`, which is slated for deprecation in favor of `HTTP` ([ocm-project#1347](https://github.com/open-component-model/ocm-project/issues/1347)).
* Lets npm, Maven, and PyPI share one contract while keeping each binding's wire format and registry protocol isolated.

### Option 4

#### Description

Each supported package ecosystem lives in its own package under `bindings/go/<ecosystem>/` and talks directly to the registry over `bindings/go/http` (inheriting retries, TLS, CA config, timeouts, and per-host overrides). No binding shells out to external CLIs (`npm`, `mvn`, `pip`).

For `npm`, the binding is scoped to single packages plus registry upload:

* Access type `NPM/v1` (legacy aliases `npm`, `npm/v1`, `NPM`), media type `application/x-tgz`.
* Input type `npm/v1` (alias `npm`), packing the fetched tarball as a local blob.
* Credentials `NPMCredentials/v1` (basic auth or bearer token) with `NpmRegistry` consumer identity derived from registry URL plus package name.

A small file-backed streaming blob helper can be extracted and shared later if `wget`, `npm`, and future bindings duplicate the same temp-file cleanup code.

#### High-level Architecture

```mermaid
flowchart LR
    A["Package access spec (e.g. NPM/v1)"] --> B["Resolve metadata via bindings/go/http"]
    B --> C["Verify download URL and credential host"]
    C --> D["Stream artifact into temp file blob"]
    D --> E["Verify registry checksum + resource digest"]
    E --> F["Download / localBlob transfer"]
    E --> G["Native publish uploader -> target access spec"]
```

#### Contract

Every package-registry binding follows these rules:

1. **Single-package scope.** Access types reference one published package release (or, where an ecosystem explicitly defines a multi-file release list such as Maven, one GAV release). Lockfile resolution and transitive dependency trees are out of scope.
2. **No `file://` in access specs.** Local paths and `file://` URIs are accepted only by input types (matching `Git/v1`). Access specs require `http` or `https` URLs.
3. **Pure Go HTTP.** All registry calls use `bindings/go/http`. Bindings do not invoke external package-manager CLIs.
4. **Credential scoping and redirect guards.** Consumer identities include both registry and package path so credentials can be scoped per registry, namespace/scope, or package. Credentials are never forwarded to a download host that differs from the registry host. HTTPS to HTTP redirects carrying credentials are refused, and HTTP(S) registries cannot point at `file://` download URLs.
5. **Digests (aligned with [ADR 0033](0033_resource_digest_rules.md)).**
   * Recorded digests are verified without rewriting. Exclusion markers (`NO-DIGEST`, `EXCLUDE-FROM-SIGNATURE`) are preserved, and partial recorded digests are rejected.
   * Weak registry hashes (`SHA-1`, `MD5`) are never written into `resource.Digest`. They may only be used as transport checks when no stronger hash is published.
   * New digests use `genericBlobDigest/v1` with `SHA-256` or `SHA-512`. Where OCM v1 `SHA-256` parity is required (npm, whose `dist.integrity` is `sha512-...`), digest processing downloads and hashes `SHA-256` while checking `dist.integrity` on the same stream.
   * Net-new ecosystems without a v1 `SHA-256` parity requirement (for example PyPI) may record a metadata-advertised `SHA-256` or `SHA-512` digest and still verify the downloaded bytes against it.
6. **Pinning.** Mutable selectors (such as npm dist-tags like `latest`) are allowed only before digesting. `ProcessResourceDigest` resolves the selector and pins `version` to the exact version returned by registry metadata. Reading or transferring an already-recorded descriptor never mutates `resource.Access`.
7. **Metadata compatibility.** For npm, look up `<registry>/<package>/<version>` first and fall back to the full packument `<registry>/<package>` (required for Nexus). Malformed or unknown-algorithm `dist.integrity` values fail the request instead of skipping verification.
8. **Transfer and upload.**
   * By-value transfers download the artifact into a local blob.
   * Registry-to-registry transfers use a native publish/upload implementation (`ResourceRepository.UploadResource` plus a transfer uploader config emitting the native access type, not `Wget/v1`).
   * For npm, upload uses `npm publish` (`PUT`), checks `package.json` inside the tarball against target coordinates, streams the JSON and base64 attachment without buffering the whole archive in memory, and treats identical already-published versions as a reuse (failing on conflicting content).

## Pros and Cons of the Options

### [Option 1] Keep `HTTP/v1` (`Wget/v1`) and vendor uploaders only

Pros:

* No new binding code to build or maintain.
* Existing Nexus and Artifactory uploaders already cover basic tarball pushes.

Cons:

* Breaks OCM v1 `npm` access and input compatibility.
* Rewrites transferred packages to vendor-specific `Wget/v1` URLs.
* No generic `npm publish` uploader, no Nexus packument fallback, and no `dist.integrity` verification.

### [Option 2] Static alias or URL rewrite to `HTTP/v1`

Pros:

* Minimal implementation if URLs were strictly uniform.

Cons:

* Fails across registries: scoped packages drop the scope in tarball filenames, and providers/CDNs use different paths and hosts.
* Nexus only exposes the full packument endpoint.
* Cannot check `dist.integrity` or `dist.shasum`.
* Cannot rewrite access specs that are already signed or referenced by a parent descriptor.

### [Option 3] Thin proxy adapter over `wget`

Pros:

* Reuses `wget`'s existing file-backed streaming blob wrapper.

Cons:

* Still requires native `NPM/v1`, `npm/v1`, `NPMCredentials/v1`, `NpmRegistry` identity, metadata fallback, `dist.integrity` verification, and a separate HTTP client for metadata and `npm publish`.
* Requires mapping `NPMCredentials/v1` to `HTTPCredentials/v1` despite opposite precedence between basic auth and bearer tokens.
* Requires building ephemeral `Wget` access specs with header-digest peeking disabled (to keep v1 `SHA-256` digests) and wrapping the stream again for `dist.integrity`.
* Couples new bindings to `wget`, which is planned for deprecation (#1347).

### [Option 4] Native per-ecosystem bindings on `bindings/go/http`

Pros:

* Clean separation per ecosystem with no adapter translation or reversed-precedence credential mapping.
* Full v1 compatibility for `npm` access, input, credentials, and `SHA-256` digests.
* Reuses the shared `bindings/go/http` client, retries, TLS, and CA config.
* Supports native registry-to-registry upload emitting the native access type.

Cons:

* More code per ecosystem than a generic HTTP download.
* Needs integration tests against multiple registry implementations (for npm: Verdaccio, Nexus, Artifactory, and GitHub Packages).
* Small download helpers (like the temp-file streaming blob) may be duplicated until extracted.

## Discovery and Distribution

For npm (tracked in [ocm-project#835](https://github.com/open-component-model/ocm-project/issues/835), [#1295](https://github.com/open-component-model/ocm-project/issues/1295), [#1296](https://github.com/open-component-model/ocm-project/issues/1296), [#1297](https://github.com/open-component-model/ocm-project/issues/1297), [#1298](https://github.com/open-component-model/ocm-project/issues/1298), and [#1300](https://github.com/open-component-model/ocm-project/issues/1300)):

* Closed PR [#3634](https://github.com/open-component-model/open-component-model/pull/3634) provides a starting draft for the spec, credentials, identity, metadata fallback, download security guards, and Verdaccio plus v1-compat integration tests.
* Remaining work to meet this ADR:
  * Remove `file://` support from `NPM/v1` access (keep it on `npm/v1` input only).
  * Pin mutable version selectors in `ProcessResourceDigest`.
  * Adopt the shared ADR 0033 digest rules.
  * Implement `npm/v1` input, `npm publish` upload with idempotency, transfer uploader config, and CLI/transfer wiring.
  * Verify `npm publish` behavior against Verdaccio, Nexus (versus its components API), Artifactory, and GitHub Packages.
  * Update `ocm-spec` (`application/x-tar` to `application/x-tgz`).
* Open question to resolve before shipping npm upload: should uploads omit the `latest` dist-tag by default (Artifactory moves `latest` to whichever version was uploaded last), or make the dist-tag configurable on the uploader?
* Follow-on ecosystems: apply the same contract to PyPI (#1302) and Maven (#836 / #1386) when they are prioritized. Built-in registration is required for v1 compatibility (`npm`); whether net-new ecosystems ship built-in or as external plugins can be decided per epic.

## Conclusion

Package-registry access types are implemented natively per ecosystem directly on `bindings/go/http`, scoped to single packages plus native upload, with `file://` restricted to inputs, mutable selectors pinned during digest processing, and digests handled according to ADR 0033. This replaces ad-hoc decisions per binding with one shared contract for npm, Maven, and PyPI.
