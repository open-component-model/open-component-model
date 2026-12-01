# Normalized OCI Layout for Signing Component Versions with OCI Tooling

* **Status**: rejected
* **Deciders**: OCM Technical Steering Committee
* **Date**: 2026-12-01

**Technical Story**: Sign a component version with OCI signing tools such as cosign or Notation, like a container
image, and keep the signature valid across `ocm transfer`, so that OCM no longer needs its own signing.

## Context and Problem Statement

A component version in OCI is an image manifest whose first layer is the full component descriptor, including the
`access` of every resource, followed by the local blobs. If local blobs are OCI artifacts themselves, it is an image
index over that descriptor manifest and the local blobs' manifests ([ADR 0013](./0013_oci_format_compatibility.md)).
The version tag resolves to the manifest or index, and an OCI signature (cosign, Notation) covers its digest.

`ocm transfer` rewrites accesses, for example an image reference to point to the image's copy in the target registry.
This changes the descriptor and therefore the digest the tag resolves to, so an OCI signature made in the source
registry does not verify in the target. Self-contained component versions (local blobs only) have no such accesses and
keep their digest, as long as source and target are written with the same settings (descriptor encoding, referrer
tracking policy, global access policy). But `ocm transfer` copies OCI referrers only for OCI resources, not for the
component version itself, so it leaves the signature behind; only a plain OCI copy such as `oras cp -r`
carries it along.

OCM's own signatures ([ADR 0008](./0008_signing_verification.md)) do survive transfer. On signing, OCM normalizes the
descriptor in memory, which drops the accesses among other volatile fields, and signs the digest of the result. Only
the signature, with that digest, is stored, in the descriptor's `signatures` field and not as an OCI referrer. So
OCI signing tools, policy engines and admission controllers cannot find or verify it. Creating and verifying it
requires OCM's signing handlers (RSA, [GPG](./0023_gpg_signing.md), [Sigstore](./0017_sigstore_integration.md)).

## Concept

Split the stored component version in two:

* **Normalized manifest** (tagged, signed): its only layer is the normalized descriptor. It has no accesses, so it is
  identical in every registry, and an OCI signature on it survives transfer.
* **Access manifest** (untagged, unsigned): an OCI referrer of the normalized manifest that holds the full descriptor
  and the local blobs. It is rewritten on every transfer.

On read, OCM normalizes the full descriptor and requires the result to be byte-identical to the signed normalized
descriptor (bind check). Downloaded content is verified against the signed digests. Transfer copies the signature
referrers along.

```mermaid
flowchart LR
    T(["tag 1.0.0"]) --> M["Normalized manifest<br/>digests, no access"]
    S["OCI signature<br/>cosign, Notation"] -.->|referrer| M
    A["Access manifest<br/>full descriptor + local blobs"] -.->|referrer, bind check| M
```

## Advantages

* **OCM drops signing.** Signing and verification move to ecosystem tooling, so the RSA, GPG and Sigstore handlers
  (`bindings/go/{rsa,gpg,sigstore}/signing/handler`) and everything they pull in can go: `ProtonMail/go-crypto`, the
  `gpg` binary, the OCM cosign fork with its version and checksum pins, FIPS handling
  ([ADR 0030](./0030_fips_gpg_cosign.md)), signing credentials, and the CVE triage for all of it.
* **Ecosystem tooling works as is.** cosign, Notation, keyless signing, policy controllers and admission
  webhooks treat a component version like an image.
* **Signatures survive transfer and air gaps** without keys in the target environment.
* **Attestations travel with the component.** SBOMs, provenance or scan results attached with `cosign attest` (or as
  any OCI referrer) bind to the stable digest, so transfer copies them along and they stay valid in the target. Today
  `ocm transfer` does not copy the component version's referrers, and they no longer match once an access is
  rewritten.
* **Stable digest.** A component version has the same digest in every registry, so it can be pinned by digest across
  transfers.

## Disadvantages

* **Complexity.** A second storage representation in read, write, transfer, CTF, component index and version listing,
  plus an ocm-spec amendment. The bind check becomes security-critical, because it is all that binds the unsigned
  accesses to signed content.
* **Access manifests pile up.** Every re-add, transfer, `ocm sign` or label change with unchanged signed content adds
  a new referrer. Nothing removes the old ones.
* **Selecting the access manifest is ambiguous.** Several valid access manifests can exist, and the registry returns
  referrers in no defined order. OCM has to pick one, for example by a client-side timestamp, which is subject to clock
  skew between writers.
* **More round trips.** Resolving a version needs the referrers listing and the access manifest on top of the tagged
  manifest and its layer.
* **Incompatible with existing readers.** Released OCM CLIs, controllers and other OCM implementations cannot read the
  new layout, so producers and consumers have to upgrade together.
* **Normalization becomes storage format.** The bind check needs the stored normalized descriptor reproduced byte for
  byte on every read and transfer, so every OCM release has to keep implementing each normalization that was ever
  used to store a component version.
* **Signatures bound to OCI.** The OCI signature only travels through OCI registries and CTF archives, while
  in-descriptor signatures travel with the descriptor through any transport.
* **Verification remains in OCM.** The CLI and the controllers have to verify a component version before they use it,
  so OCM still has to call an OCI signing tool such as cosign ([ADR 0017](./0017_sigstore_integration.md)), unless
  verification is left entirely to external policy engines.
* **Removal is partial.** In-descriptor signatures that already exist must stay verifiable, so the handlers (at least
  their verification) cannot be removed.
* **Conflicts with OCM-owned signing.** Planned features require OCM to own the signing of component versions, which
  means OCM ships signing and verification tooling regardless.

## Decision Outcome

The normalized layout is **not adopted**. The current layout stays the only layout, and OCM keeps its own signing
handlers ([ADR 0008](./0008_signing_verification.md)).

### Justification

Dropping the signing handlers is the main benefit, but it does not materialize: existing signatures, verification in
the CLI and controllers, and planned OCM-owned signing features keep the signing code and most of its dependencies.
What remains, OCI signatures and attestations that survive transfers, does not outweigh a second storage
representation with unbounded referrer growth, ambiguous access manifest selection and broken compatibility with
existing readers.

### Consequences

* OCI signatures on component versions only survive copies of self-contained component versions, and only with
  tools that copy referrers (for example `oras cp -r`); `ocm transfer` copies referrers of OCI resources only.
* Revisit if OCM stops owning signing, or if registries offer a reliable way to select and delete superseded referrers.
