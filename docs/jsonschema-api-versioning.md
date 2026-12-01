# JSON Schema API Versioning Status

Inventory of every generated JSON schema API in `bindings/go` (`+ocm:jsonschema-gen=true` -> `schemas/*.schema.json`),
with the date of its last *contract* change and the resulting version-track decision.

Test fixtures (`generator/*/test`, `transform/graph/internal/testutils`, `plugin/internal/dummytype`, `runtime`)
are left out: they are not APIs.

## How the dates are determined

"Last change" is the newest commit that changed schema content other than a `description`. Generator-wide churn is
not an API change and is excluded: the jsonschemagen rewrite, `$id` backfill, lint-rule `oneOf`/`anyOf` switch,
`json.RawMessage` handling, null-item wrapping, godoc description rendering and the `encoding/json/v2` migration
(which touched Go tags in nearly every spec package but changed no schema except the HTTP client config).

`brk/add` counts schema commits that removed a property or tightened `required` against commits that only added
properties.

## Graduation criteria

A type graduates from `vNalpha1` to `vN` when all of the following hold:

- no property was ever removed and no `required` ever tightened,
- at least ~90 days passed since the last contract change,
- the type string leaves the process: it is persisted in a descriptor, written into `.ocmconfig`, or documented
  on the website,
- no redesign of the surrounding subsystem is in flight.

Descriptor-persisted access and input types weigh heaviest: descriptors are immutable and signed, so an alpha type
string in a published artifact is permanent.

A graduation keeps the alpha type string registered as a deprecated alias (`runtime.Scheme.RegisterWithAlias` plus
`+ocm:jsonschema-gen:enum:deprecated=` and `:deprecated:hint=`), so existing documents keep decoding.

## Graduated to v1

| Type | Was | Evidence |
|---|---|---|
| `File/v1` (access) | `File/v1alpha1` | 312d unchanged, 0 breaking, published; persisted in component descriptors |
| `RSASigningConfiguration/v1` | `/v1alpha1` | unchanged since introduction (2025-09-17), used in conformance scenarios |
| `filesystem.config.ocm.software/v1` | `/v1alpha1` | unchanged since 2025-07-25, 14 code references, documented |
| `extract.oci.artifact.ocm.software/v1` | `/v1alpha1` | unchanged since 2025-07-31 |
| `resolvers.config.ocm.software/v1` | `/v1alpha1` | one additive change in the last 92d, documented, controller consumer |

## Staying in alpha

| Type(s) | Last change | Reason |
|---|---|---|
| `transfer.config…` + 7 `*.uploader.transfer.config…` | 2026-11-03 | only track with a real breaking change (#4046 dropped `CopyMode`, `UploadType`, `UploaderMatch`); 10 contract changes in 172d |
| `http.config.ocm.software` | 2026-11-10 | 6 additive changes in 176d, newest adds per-host `plainHTTP` |
| `oci.cache.config.ocm.software` | 2026-11-05 | introduced 2026-11-05 |
| `versioning.config.ocm.software`, `checksum.http.config.ocm.software` | 2026-09-24/25 | younger than two releases |
| `signing.config.ocm.software` | 2026-08-11 | stable, but graduates only together with the signer configs it references |
| `GPGSigningConfiguration`, `GPG*`, `Sigstore*`, `TSA*` | 2026-07-24 .. 2026-10-15 | signing subsystem still moving (GPG FIPS rewrite removed fields, sigstore identities lost `algorithm`) |
| all `*/transformation/spec/v1alpha1` and `FileCleanup` | 2026-10-27 | plugin contract; the transformation model itself still changes (#4047 deprecated component sources across all seven packages) |
| `versioncheck.cli.config.ocm.software`, plugin CLI config `v2alpha1` | 2026-09-03 | `internal/`, not public API |

## Full inventory

Sorted by last contract change, newest first. "Pub" marks schemas mounted into the website
(`website/config/_default/module.yaml`).

| Last change | PR | Type(s) | Pub | brk/add | Package |
|---|---|---|---|---|---|
| 2026-11-10 | #4155 | `http.config.ocm.software/v1alpha1` | yes | 0/6 | `http/spec/config/v1alpha1` |
| 2026-11-10 | #4155 | `OCIRegistry/v1` | no | 0/1 | `oci/spec/identity/v1` |
| 2026-11-05 | #4151 | `Git/v1` (access) | yes | 0/1 | `git/spec/access/v1` |
| 2026-11-05 | #4151 | `Git/v1` (input) | yes | 0/1 | `git/spec/input/v1` |
| 2026-11-05 | #4147 | `oci.cache.config.ocm.software/v1alpha1` | yes | 0/1 | `oci/spec/config/cache/v1alpha1` |
| 2026-11-03 | #4106 | `transfer.config…/v1alpha1` + 7 uploader configs | yes | 1/5 | `transfer/v1alpha1/spec` |
| 2026-10-27 | #4047 | `AddGitResource`, `GetGitResource` | no | 0/2 | `git/transformation/spec/v1alpha1` |
| 2026-10-27 | #4047 | `GetGitHubCommit` | no | 0/1 | `github/transformation/spec/v1alpha1` |
| 2026-10-27 | #4047 | `ConvertHelmToOCI`, `GetHelmChart` | no | 0/1 | `helm/transformation/spec/v1alpha1` |
| 2026-10-27 | #4047 | 19 OCI/CTF get/add/transfer types | no | 0/9 | `oci/spec/transformation/v1alpha1` |
| 2026-10-27 | #4047 | `DownloadS3Resource` | no | 0/1 | `s3/transformation/spec/v1alpha1` |
| 2026-10-27 | #4047 | `ArtifactoryUpload`, `NexusUpload` | no | 0/2 | `transfer/transformation/spec/v1alpha1` |
| 2026-10-27 | #4047 | `DownloadWgetResource`, `HTTPStreaming` | yes | 0/2 | `wget/transformation/spec/v1alpha1` |
| 2026-10-15 | #3890 | `GitHub/v1` (all consts deprecated) | yes | 0/1 | `github/spec/access/v1` |
| 2026-10-15 | #3636 | `TSACredentials/v1alpha1` | yes | 0/1 | `signing/tsa/spec/credentials/v1alpha1` |
| 2026-10-15 | #3636 | `TSA/v1alpha1` | no | 0/1 | `signing/tsa/spec/identity/v1alpha1` |
| 2026-10-13 | #3776 | `GitBearer/GitHTTPS/GitSSHCredentials/v1` | yes | 0/2 | `git/spec/credentials/v1` |
| 2026-10-13 | #3858 | `GPGCredentials/v1alpha1` | yes | 0/2 | `gpg/spec/credentials/v1alpha1` |
| 2026-10-13 | #3858 | `GPGSigningConfiguration/v1alpha1` | no | 1/2 | `gpg/spec/signing/v1alpha1` |
| 2026-10-09 | #3804 | `OCIImage/v1`, `OCIImageLayer/v1`, `relativeOciReference/v1` | yes | 0/1 | `oci/spec/access/v1` |
| 2026-09-29 | #3706 | `wget/v1` (+`HTTP/v1`) | yes | 0/1 | `wget/spec/input/v1` |
| 2026-09-28 | #3672 | `Wget/v1` (+`HTTP/v1`) | yes | 0/1 | `wget/spec/access/v1` |
| 2026-09-28 | #3672 | `Wget/v1` (identity) | no | 0/1 | `wget/spec/identity/v1` |
| 2026-09-25 | #3635 | `versioning.config.ocm.software/v1alpha1` | yes | 0/1 | `configuration/versioning/v1alpha1/spec` |
| 2026-09-25 | #3577 | `Git/v1` (identity) | no | 0/1 | `git/spec/identity/v1` |
| 2026-09-24 | #3644 | `checksum.http.config.ocm.software/v1alpha1` | yes | 0/1 | `configuration/checksum/http/v1alpha1/spec` |
| 2026-09-24 | #3682 | `S3/v1` (access) | no | 0/2 | `s3/spec/access/v1` |
| 2026-09-24 | #3682 | `S3Credentials/v1` | yes | 0/2 | `s3/spec/credentials/v1` |
| 2026-09-10 | #3597 | `S3/v2` (access) | yes | 0/1 | `s3/spec/access/v2` |
| 2026-09-10 | #3597 | `S3/v1` (identity) | no | 0/2 | `s3/spec/identity/v1` |
| 2026-09-10 | #3597 | `S3/v2` (input) | yes | 0/1 | `s3/spec/input/v2` |
| 2026-09-03 | #3522 | plugin CLI config | no | 0/1 | `cli/internal/plugin/spec/config/v2alpha1` |
| 2026-09-03 | #3522 | `versioncheck.cli.config.ocm.software/v1alpha1` | no | 0/1 | `cli/internal/versioncheck` |
| 2026-08-31 | #3479 | `resolvers.config.ocm.software/v1` (graduated) | yes | 0/1 | `configuration/resolvers/v1/spec` |
| 2026-08-11 | #3352 | `signing.config.ocm.software/v1alpha1` | no | 0/2 | `signing/v1alpha1/spec` |
| 2026-08-07 | #3205 | `WgetCredentials/v1` | yes | 0/1 | `wget/spec/credentials/v1` |
| 2026-07-31 | #3236 | `SigstoreSigner/v1alpha1` | no | 1/1 | `sigstore/spec/identity/signer/v1alpha1` |
| 2026-07-31 | #3236 | `SigstoreVerifier/v1alpha1` | no | 1/1 | `sigstore/spec/identity/verifier/v1alpha1` |
| 2026-07-28 | #3085 | `GitHubCredentials/v1` | yes | 0/1 | `github/spec/credentials/v1` |
| 2026-07-24 | #3173 | `SigstoreSigning/VerificationConfiguration/v1alpha1` | no | 0/3 | `sigstore/signing/v1alpha1` |
| 2026-05-28 | #2560 | `GPG/v1alpha1` (identity) | no | 0/1 | `gpg/spec/identity/v1alpha1` |
| 2026-05-21 | #2594 | `OCICredentials/v1`, `DockerConfig/v1` | yes | 0/1 | `oci/spec/credentials/v1` |
| 2026-05-21 | #2586 | `OIDCIdentityToken/v1alpha1` | yes | 0/1 | `sigstore/spec/credentials/oidcidentitytoken/v1alpha1` |
| 2026-05-21 | #2586 | `TrustedRoot/v1alpha1` | yes | 0/1 | `sigstore/spec/credentials/trustedroot/v1alpha1` |
| 2026-05-20 | #2580 | `RSACredentials/v1` | yes | 0/1 | `rsa/spec/credentials/v1` |
| 2026-05-15 | #2408 | `HelmHTTPCredentials/v1` | yes | 0/1 | `helm/spec/credentials/v1` |
| 2026-05-15 | #2408 | `HelmChartRepository/v1` | no | 0/1 | `helm/spec/identity/v1` |
| 2026-05-07 | #2418 | `RSA/v1` (identity) | no | 0/1 | `rsa/spec/identity/v1` |
| 2026-04-24 | #2324 | `LocalBlob/v1` | no | 0/0 | `descriptor/runtime` |
| 2026-04-24 | #2324 | `LocalBlob/v1` | yes | 0/0 | `descriptor/v2` |
| 2026-04-16 | #2128 | `Helm/v1` (access) | yes | 0/1 | `helm/spec/access/v1` |
| 2026-04-16 | #2128 | `helm/v1` (input) | yes | 0/1 | `helm/spec/input/v1` |
| 2026-04-15 | #2248 | `FileCleanup/v1alpha1` | no | 0/1 | `transfer/internal` |
| 2026-03-20 | #2031 | `dir/v1` | yes | 0/0 | `input/dir/spec/v1` |
| 2026-01-23 | #1648 | `File/v1` (access, graduated) | yes | 0/1 | `blob/filesystem/spec/access/v1` |
| 2025-09-17 | introduced | `RSASigningConfiguration/v1` (graduated) | no | 0/0 | `rsa/signing/v1` |
| 2025-07-31 | introduced | `extract.oci.artifact.ocm.software/v1` (graduated) | no | 0/0 | `configuration/extract/v1/spec` |
| 2025-07-25 | introduced | `filesystem.config.ocm.software/v1` (graduated) | no | 0/0 | `configuration/filesystem/v1/spec` |
| 2025-07-25 | introduced | `generic.config.ocm.software/v1` | no | 0/0 | `configuration/generic/v1/spec` |
| 2025-07-25 | introduced | `ocm.config.ocm.software/v1` | no | 0/0 | `configuration/ocm/v1/spec` |
| 2025-07-03 | introduced | `utf8/v1` | yes | 0/0 | `input/utf8/spec/v1` |
| 2025-07-01 | introduced | `file/v1` (input) | yes | 0/0 | `input/file/spec/v1` |
| 2025-04-29 | introduced | `CommonTransportFormat/v1` | no | 0/0 | `oci/spec/repository/v1/ctf` |
| 2025-04-29 | introduced | `OCIRepository/v1` | no | 0/0 | `oci/spec/repository/v1/oci` |
| 2025-04-24 | introduced | `credentials.config.ocm.software/v1`, `DirectCredentials/v1` | yes | 0/0 | `credentials/spec/config/v1` |

## Known inconsistencies

- `github/spec/access/v1` has no non-deprecated type const left; every alias carries
  `deprecated: true` with the hint to use `Git/v1`.
- `s3/spec/access/v1` was added after `v2` as OCM v1 compatibility and is not published, while `v2` is.
- `LocalBlob/v1` is generated twice, in `descriptor/v2` and `descriptor/runtime`; only the `v2` copy is published.
