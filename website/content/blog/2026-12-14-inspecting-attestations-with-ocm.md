---
title: "Inspecting Every Attestation Attached to a Component"
description: "A new 'ocm get attestations' command merges OCI referrers, BuildKit in-toto and OCM-local attestations into one inspector. Table and tree fetch no documents."
date: 2026-12-14T10:00:00+01:00
contributors: []
tags: ["supply-chain", "security", "cli", "attestation"]
draft: false
---

The new experimental command `ocm get attestations` lists the security evidence attached to an OCM component in one query: SBOMs, VEX documents, signatures, provenance and anything else. It queries every attachment channel, merges the results, and can print the documents themselves once you know what is there.

The command is a prototype and is not part of a released `ocm` CLI yet. To try it, build the CLI from the [`feat/get-attestation-content` branch](https://github.com/morri-son/open-component-model/tree/feat/get-attestation-content) of the prototype fork with `task bindings/go/cli:build`. The binary lands in `bindings/go/cli/tmp/bin/ocm`. It came out of the Apeiro hackathon.

## The Gap

An [earlier post]({{< relref "2026-07-28-shipping-sboms-with-your-components" >}}) described how SBOMs can travel *inside* an OCM component, linked to the resources they describe, signed alongside them. That covered the packaging side. What was still missing was the inspection side: a single command to answer the question *"what security evidence is actually attached to this component right now?"*

The difficulty is that attestation tooling has converged on three separate attachment channels, all in common use:

1. **OCI Referrers.** cosign, syft, vexctl, notary, oras and others push attestations, signatures and SBOMs as referrers of the artifact's digest, discoverable through the OCI Referrers API.
2. **BuildKit in-toto.** `docker buildx` embeds SBOM and provenance attestations directly inside the image index as `attests` manifest entries, tied to individual platforms.
3. **OCM-local resources.** The SBOM post introduced a resource-level label (`ocm.software/artifact-references`) that lets any resource inside the component declare itself as describing another resource: an SBOM, a VEX document, a SARIF file, or anything else.

A cosign signature, a syft SBOM, a docker buildx provenance and an OCM-linked VEX document can all be attached to the same image. Before this work, no single query could surface all four at once.

---

## `ocm get attestations`

`ocm get attestations` is a supply-chain inspector. Point it at a component version and it queries every attachment channel, merges the results, and lists what it finds.

```shell
ocm get attestations ghcr.io/acme//acme.org/app:1.0.0
```

By default it lists every attestation of the component version: the component's own referrers plus one group per resource. Narrow or widen from there:

```shell
# The same listing as a provenance tree
ocm get attestations ghcr.io/acme//acme.org/app:1.0.0 -o tree

# Only the resource named "image"
ocm get attestations ghcr.io/acme//acme.org/app:1.0.0 --identity name=image

# Follow componentReferences recursively: list a whole product, not just one component
ocm get attestations ghcr.io/acme//acme.org/app:1.0.0 --recursive -o tree

# Only SBOMs and VEX documents, as a YAML stream of the documents themselves
ocm get attestations ghcr.io/acme//acme.org/app:1.0.0 --type sbom --type vex -o yaml
```

### Three attachment channels merged per resource

Per resource the command merges attestations from all three channels and deduplicates them:

- OCM-local resources whose `ocm.software/artifact-references` label points at this resource. These travel in the component descriptor and work in air-gapped or transferred environments.
- OCI referrers on the resource's artifact, discovered by walking the OCI Referrers API, covering anything pushed by cosign, syft, vexctl, notary or oras.
- BuildKit in-toto attestations embedded in the artifact's image index, per platform.

For multi-component products, `--recursive` follows `componentReferences` to any depth so one invocation covers the whole delivery graph.

### Metadata-only listing, no fixed type vocabulary

The table and tree views are **metadata-only**: they read manifests and annotations, never fetch document blobs, and never verify a signature. Everything they need to identify an attestation is in the metadata layer. The `json` and `yaml` views are the exception, see [Reading the documents](#reading-the-documents).

The command is also **deliberately non-classifying**. The `MEDIA-TYPE` and `PREDICATE-TYPE` columns show the raw type signals exactly as the tool that attached the attestation wrote them: the document media type (e.g. `application/vnd.cyclonedx+json`) and the in-toto predicate type (e.g. `https://spdx.dev/Document`). The short `TYPE` tag (`sbom`, `vex`, `signature`, `provenance`, `sarif`) is a display convenience derived from those signals. An attestation with a type the command does not recognise is listed with an empty tag, never hidden.

The `--type` flag handles the cases where you *do* want to narrow down: it matches a substring of any raw type signal, plus a set of friendly aliases so you can write `sbom` and have it match both CycloneDX and SPDX documents, or `signature` and catch both cosign bundles and Notation signatures.

### Output formats

Four output formats serve different consumers:

| Format | Use case |
| ------ | -------- |
| `table` | Default: each attestation is a flat row with `RESOURCE`, `SOURCE`, `TYPE`, `MEDIA-TYPE`, `PREDICATE-TYPE`, `PLATFORM` and `CONTENT-DIGEST` columns. A `COMPONENT` column joins them when several components carry attestations. |
| `tree` | Provenance tree that nests the raw structure: component or resource, then discovery source, then each document. |
| `json` | The decoded documents themselves, as an array (a bare object when exactly one document matches). |
| `yaml` | The decoded documents themselves, as a stream separated by `---`. |

The tree surfaces containment explicitly: *component or resource → source (`oci-referrer`, `oci-index`, `ocm-local`) → document*. A document wrapped in an envelope (an in-toto statement or a Sigstore bundle) is a node named by its envelope media type, with its predicate types beneath it. A bare document is a leaf named by its media type. Each leaf carries the short `TYPE` tag and the digest of the document bytes. Documents with identical bytes that are attached in more than one place share the same digest and the same letter (`[a]`, `[b]`), so duplicates are easy to spot.

![ocm get attestations --recursive -o tree: the full supply-chain tree for a two-component demo product (example.com/attestation-parent and example.com/attestation-demo), showing OCI referrers, BuildKit in-toto index attestations and OCM-local resources across three platform variants](/images/get-attestations-tree.png)

Resources that have no attestations in the registry (a local blob that is not an OCI manifest, for example) are skipped before resolving, so the command does not make a slow empty referrer probe for every resource.

### Reading the documents

Once you know what is attached, the `json` and `yaml` views fetch each matching document and print its decoded payload: the real SBOM, VEX or provenance predicate, unwrapped from any in-toto statement or Sigstore bundle. Byte-identical documents are printed once, and a document whose bytes are not JSON (a binary signature, for example) is skipped.

```shell
# Print one document by the content digest shown in the listing
ocm get attestations ghcr.io/acme//acme.org/app:1.0.0 --content-digest sha256:e04fc9686024202512dadc2fdd01a05c7148fd601283de9d1bd58add8ecb5fc7 -o json > sbom.json
trivy sbom sbom.json
```

The output is the decoded payload, not the bytes as published. Unwrapping and re-encoding change the bytes, so digests and signatures over the original document do not apply to what is printed. The `CONTENT-DIGEST` column and `--content-digest` refer to the original document bytes.

---

## What's Next

The command is EXPERIMENTAL. The discovery model is in place and covers all three attachment channels, but a few things are still ahead:

- **Signature verification.** Listing and printing never verify a signature. The next step is checking the signature covering an attestation, following the same trust chain as `ocm verify`.
- **The label convention.** `ocm.software/artifact-references` follows a spec convention being finalized in [ocm-spec#146](https://github.com/open-component-model/ocm-spec/pull/146). The exact value shape may still change, and the command will track it.
- **Integration with OpenDeliveryGear.** The earlier SBOM post explored feeding the output to ODG for VEX-aware scanning. That path opens up once the `json` and `yaml` output of `get attestations` is stable.

The design went through several prototype pull requests, all closed without merging: [#4391](https://github.com/open-component-model/open-component-model/pull/4391) (the first `get attestations`), [#4397](https://github.com/open-component-model/open-component-model/pull/4397) (a separate `download attestation` command), [#4413](https://github.com/open-component-model/open-component-model/pull/4413) (the raw provenance tree) and [#4414](https://github.com/open-component-model/open-component-model/pull/4414) (document output folded into `get attestations`, the state described here).
