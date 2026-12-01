# Normalized OCI Layout for Cosign-Signable Component Versions

* **Status**: rejected
* **Deciders**: OCM Technical Steering Committee
* **Date**: 2026-12-01

**Technical Story**: Sign a component version with plain `cosign`, like a container image, and keep the signature
valid across `ocm transfer`, so that OCM no longer needs its own signing. Explored in the experiment
[#3888](https://github.com/open-component-model/open-component-model/pull/3888) and written up in the blog post
[#4453](https://github.com/open-component-model/open-component-model/pull/4453). This ADR records the concept and why
it is not pursued.

## Context and Problem Statement

A component version in OCI is one manifest whose layer is the full component descriptor, including the `access` of
every resource. The version tag resolves to that manifest. Cosign signs the manifest digest.

`ocm transfer` rewrites accesses (for example image references to the target registry), so the descriptor, the
manifest digest and with it any cosign signature change on every transfer. Only self-contained component versions
(local blobs only) keep their digest when copied with `oras cp -r`.

OCM signatures ([ADR 0008](./0008_signing_verification.md)) survive transfer because they sign the normalized
descriptor, which has no accesses. But they live inside the descriptor, invisible to cosign, policy engines and
admission controllers, and they need OCM's own signing handlers (RSA, [GPG](./0023_gpg_signing.md),
[Sigstore](./0017_sigstore_integration.md)).

## Concept

Split the stored component version in two:

* **Normalized manifest** (tagged, signed): its only layer is the normalized descriptor
  (`jsonNormalisation/v4alpha1`), the exact bytes OCM signatures sign. It has no accesses, so it is identical in every
  registry, and a cosign signature on it survives transfer.
* **Access manifest** (untagged, unsigned): an OCI referrer of the normalized manifest that holds the full descriptor
  and the local blobs. It is rewritten on every transfer.

On read, OCM strips the accesses from the access descriptor and requires the result to be byte-identical to the signed
normalized descriptor (bind check). Downloaded content is verified against the signed digests. Transfer copies the
cosign signature referrers along.

```mermaid
flowchart LR
    T(["tag 1.0.0"]) --> M["Normalized manifest<br/>digests, no access"]
    S["Cosign signature"] -.->|referrer| M
    A["Access manifest<br/>full descriptor + local blobs"] -.->|referrer, bind check| M
```

## Advantages

* **OCM drops signing.** Signing and verification move to cosign, so the RSA, GPG and Sigstore handlers
  (`bindings/go/{rsa,gpg,sigstore}/signing/handler`) and everything they pull in can go: `ProtonMail/go-crypto`, the
  `gpg` binary, the OCM cosign fork with its version and checksum pins, FIPS handling
  ([ADR 0030](./0030_fips_gpg_cosign.md)), signing credentials, and the CVE triage for all of it.
* **Ecosystem tooling works as is.** `cosign sign/verify/attest`, keyless signing, policy controllers and admission
  webhooks treat a component version like an image.
* **Signatures survive transfer and air gaps** without keys in the target environment.
* **Attestations travel with the component.** SBOMs, provenance or scan results attached with `cosign attest` (or as
  any OCI referrer) bind to the stable digest, so transfer copies them along and they stay valid in the target. Today
  they would be lost with the changed manifest digest.
* **One identity.** The cosign-signed bytes are the OCM signature input, so one digest identifies a component version
  for both.

## Disadvantages

* **Complexity.** A second storage representation in read, write, transfer, CTF, component index and version listing,
  plus an ocm-spec amendment. The bind check and the digest rules become security-critical, because they are all that
  binds the unsigned accesses to signed content. The experiment touched 105 files with about 15k added lines.
* **Access manifests pile up.** Every re-add, transfer, `ocm sign` or label change with unchanged signed content adds
  a new referrer. Nothing removes the old ones, and many registries cannot delete them.
* **Selecting the access manifest is fragile.** Several valid referrers exist; the experiment picks the newest by a
  client-side `created` timestamp, which depends on clock skew between writers and must skip invalid candidates so a
  future timestamp cannot make a version unreadable.
* **More round trips.** Resolving a version needs the referrers listing and the access manifest on top of the tagged
  manifest and its layer.
* **Incompatible with existing readers.** Released OCM CLIs, controllers and the legacy library cannot read the new
  layout; older writers overwrite the tag with a v2 manifest on re-add.
* **Narrow portability.** The signed digest depends on the referrer tracking policy and on the normalization
  algorithm; changing either invalidates every cosign signature. The signature only travels through OCI and CTF
  repositories; in-descriptor signatures travel through any transport.
* **Authenticity still needs verification inside OCM.** Anyone who can push can retag the version, so a consumer has
  to `cosign verify` the digest and pin OCM to it. For the CLI and controllers to verify, OCM has to call cosign
  anyway ([ADR 0017](./0017_sigstore_integration.md)), which brings back part of the dependency it set out to drop.
* **Removal is partial.** In-descriptor signatures that already exist must stay verifiable, so the handlers (at least
  their verification) cannot be removed.
* **Conflicts with OCM-owned signing.** Planned features require OCM to own the signing of component versions, which
  means OCM ships signing and verification tooling regardless.

## Decision Outcome

The normalized layout is **not adopted**. The current (v2) layout stays the only layout, and OCM keeps its own signing
handlers ([ADR 0008](./0008_signing_verification.md)). The experiment
[#3888](https://github.com/open-component-model/open-component-model/pull/3888) is closed without merge.

### Justification

Dropping the signing handlers is the main benefit, but it does not materialize: existing signatures, verification in
the CLI and controllers, and planned OCM-owned signing features keep the signing code and most of its dependencies.
What remains, cosign signatures and attestations that survive transfers, does not outweigh a second storage representation with unbounded
referrer growth, timestamp-based selection and broken compatibility with existing readers.

### Consequences

* Cosign signatures on component versions remain valid across copies only for self-contained component versions
  copied byte for byte (for example `oras cp -r`).
* Revisit if OCM stops owning signing, or if registries offer a reliable way to select and delete superseded referrers.
