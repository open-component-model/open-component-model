# Packaging and Shipping Virtual Machine Images and Configuration

* **Status**: proposed
* **Deciders**: OCM Technical Steering Committee
* **Date**: 2026-09-09

**Technical Story**:
Define how the Open Component Model packages, transports, and delivers Virtual Machine (VM) disk images — `raw`, `qcow2`, `vmdk`, `vhd`, `vhdx`, `iso`, and OVA — together with their deployment configuration (cloud-init, ignition, OVF envelopes, sizing/placement metadata) as signed, self-describing, air-gap-capable component versions. This ADR settles the resource-type, media-type, access, and image↔config binding conventions for VM images. Images that exceed a registry's blob or layer-size limit are handled by the general local-blob chunking decided in [ADR-0031](0031_oci_local_blob_chunking.md); its implementation is tracked in EPIC [`open-component-model/ocm-project#1290`](https://github.com/open-component-model/ocm-project/issues/1290).

---

## Context and Problem Statement

OCM models every artifact as a component-version `resource` that carries a free-form `type` string, either an `input` (content added at construction time) or an `access` (a reference to externally stored content), and a media type describing the byte stream. The construction and resource model is documented in `bindings/go/constructor/doc.go`; resources are assembled by the constructor and stored either as OCI layers (embedded local blobs) or as external references.

VM images differ materially from container images:

* They are **single, large, opaque disk blobs** — not layered filesystems. A `qcow2` or `raw` disk is one file, routinely 2–40 GiB.
* They come in **multiple mutually incompatible formats** (`raw`, `qcow2`, `vmdk`, `vhd`, `iso`, OVA), and the consuming platform must know the format to import the image correctly.
* They ship with **out-of-band configuration** — cloud-init user-data, ignition configs, OVF envelopes, sizing/placement metadata — that is meaningless as bytes inside the disk but must travel with it.

Today there is no documented convention for:

* **(a)** which resource `type` and media types to use for VM images and their configuration,
* **(b)** whether to embed the image in the component version or reference it externally,
* **(c)** how to bind configuration to its image so the pairing survives transport and signing,
* **(d)** how to move multi-GiB blobs between repositories without exhausting memory or `/tmp`.

Absent a convention, a VM image would naively be modeled as a resource of `type: blob` with `mediaType: application/octet-stream` — losing both the disk-format information a consumer needs to import it and any structured link to its configuration.

Separately, images that exceed a registry's per-push / per-layer size limit (e.g. Google Artifact Registry's ~10 GiB layer cap) cannot be pushed at all as a single blob. OCM v1 solved this by transparently splitting large blobs into chunk layers and reassembling them on download; OCM v2 does not yet have this capability. [ADR-0031](0031_oci_local_blob_chunking.md) settles the representation for this — generally, for any oversized local blob, not just VM disks — and EPIC [#1290](https://github.com/open-component-model/ocm-project/issues/1290) with its predecessor [#12](https://github.com/open-component-model/ocm-project/issues/12) tracks the implementation. The VM convention here therefore only has to stay compatible with that representation (decision 9).

---

## Decision Drivers

* **Multi-GiB blob transport without OOM** — VM images must stream, never fully materialize in memory or on disk (see [ADR-0022](0022_streaming_resource_content.md)).
* **Registry per-push / per-layer size limits** that block 40 GiB+ single-blob images (EPIC [#1290](https://github.com/open-component-model/ocm-project/issues/1290), [#12](https://github.com/open-component-model/ocm-project/issues/12)).
* **Air-gap portability** — a component version should be a single self-contained transport unit when required.
* **Self-describing format metadata** — consuming platforms must discover the disk format from the artifact, not out of band.
* **Cryptographic binding of image ↔ configuration** — the pairing must be tamper-evident.
* **Reuse of existing OCM machinery** — no new binding module or descriptor schema change for the baseline path.
* **OCI-native transport efficiency** — leverage content-addressable storage (CAS) layer deduplication where the image is already OCI-packaged.
* **Media-type dispatch** — consumer/download tooling should route on the media type (see [ADR-0007](0007_resource_download.md)).

---

## Considered Options

* **Option 1 — Resource-typed convention with a media-type registry and label binding.** VM images are ordinary resources with dedicated `type` strings and namespaced media types; embedded via the `File` input or referenced via `Wget` / `OCIImageLayer` access; configuration is a sibling resource bound to the image via the spec's predefined `ocm.software/artifact-references` linking label. *Chosen.*
* **Option 2 — New first-class descriptor kind `virtualMachine`** with dedicated schema fields for disk and configuration. *Rejected* — introduces component-descriptor schema churn, breaks all existing OCM tooling that only understands resources, and contradicts the model's core principle that resources are the universal artifact abstraction.
* **Option 3 — Single OVA-only tarball resource** bundling disk + OVF + configuration as one opaque blob of `type: blob`. *Rejected* — the bundle is opaque, so it defeats per-artifact digests, per-artifact signing granularity, and media-type dispatch, and forces a full download before any part can be inspected.

---

## Decision Outcome

Chosen **Option 1**: a resource-typed convention with a media-type registry and label binding. The following is the normative specification (decisions 1–9). Decision 9 does not re-decide large-blob chunking; it delegates to [ADR-0031](0031_oci_local_blob_chunking.md) and records what VM publishers can rely on as a result.

### 1. VM images are ordinary resources

A VM image is a component-version `resource`, not a new first-class descriptor kind. There is **no change to the component descriptor structure**. This keeps every existing OCM tool — transfer, signing, download, transport — working unchanged.

### 2. Resource type strings

`blob` remains the generic fallback. This ADR defines two domain-specific artifact `type` strings, in PascalCase:

| Resource `type`        | Meaning                                                                           |
|------------------------|-----------------------------------------------------------------------------------|
| `VirtualMachineImage`  | A bootable VM disk image.                                                         |
| `VirtualMachineConfig` | Machine-readable VM deployment configuration (cloud-init, ignition, OVF, sizing). |

Resource `type` values are free-form strings in the component descriptor; they are **not** Go constants, and none is required here. The legacy resource types inherited from v1 are lowerCamelCase (`ociImage`, `helmChart`, `blob`, `git`), but typed identifiers in v2 were standardized to PascalCase — access types are already `OCIImage`, `Wget`, `LocalBlob` — so new resource types use PascalCase too rather than extending the legacy style.

### 3. Disk-image media types

The media type identifies the disk format. For an embedded image it is carried in `localBlob.mediaType`; for an external image it is carried in the access spec (`wget.mediaType`) or implied by the referenced OCI artifact. The normative mapping:

| Disk format              | OCM mediaType                                   | Known de-facto / recognized type                                                    |
|--------------------------|-------------------------------------------------|-------------------------------------------------------------------------------------|
| `raw`                    | `application/vnd.ocm.software.vm.disk.raw.v1`   | `application/x-raw-disk-image` (`freedesktop` shared MIME database)                 |
| `qcow2`                  | `application/vnd.ocm.software.vm.disk.qcow2.v1` | `application/x-qemu-disk` (`freedesktop`)                                            |
| `vmdk`                   | `application/vnd.ocm.software.vm.disk.vmdk.v1`  | `application/x-vmdk` (`freedesktop`)                                                 |
| `vhd`                    | `application/vnd.ocm.software.vm.disk.vhd.v1`   | `application/x-vhd` (`freedesktop`); Microsoft `vhd` (fixed/dynamic)                |
| `vhdx`                   | `application/vnd.ocm.software.vm.disk.vhdx.v1`  | Microsoft `vhdx` — no widely-registered media type                                 |
| `iso` (installer / live) | `application/vnd.ocm.software.vm.disk.iso.v1`   | `application/x-iso9660-image` (`freedesktop`)                                        |
| `ova` (tar of OVF+disks) | `application/vnd.ocm.software.vm.ova.v1+tar`    | `DMTF` OVF envelope (an `ova` is a tar of the OVF plus disks); no IANA subtype      |

Every entry has a compressed variant formed by appending `+gzip` (e.g. `application/vnd.ocm.software.vm.disk.raw.v1+gzip`, `application/vnd.ocm.software.vm.ova.v1+tar+gzip`). A publisher that compresses the blob MUST declare the `+gzip` variant; see the compression rules below.

`vhd` (fixed/dynamic VHD) and `vhdx` are distinct on-disk container formats that importers handle differently, so each gets its own media type and its own `vm.ocm.software/format` enum value (decision 5) rather than sharing one. The media-type suffix, the disk-format enum value, and the file extension therefore agree one-to-one.

No **IANA-registered** (standards-tree) media type exists for any VM disk format — the IANA `application` registry has no entry for `raw`, `qcow2`, `vmdk`, `vhd`, `vhdx`, ISO disk images, or OVA. Several formats do have **recognized de-facto or vendor types** (right-hand column above, mostly from the `freedesktop` shared MIME database plus `DMTF`'s OVF for OVA), but they are neither standardized, uniformly implemented, nor namespaced for OCM dispatch. This ADR therefore defines the reverse-DNS `application/vnd.ocm.software.vm.*` namespace as the **canonical dispatch key**, which keeps VM media types self-describing and consistent with the existing OCM layout media type `application/vnd.ocm.software.oci.layout.v1+tar` (`bindings/go/oci/spec/layout/media_type.go`), so `BlobTransformer` and download tooling ([ADR-0007](0007_resource_download.md)) can dispatch on them. Where interoperability with non-OCM consumers matters, tooling MAY additionally record the recognized de-facto type from the table above as an extra label — the OCM namespaced type stays authoritative for dispatch.

**Compression.** Only `raw` is worth compressing (it is sparse and highly compressible); leave `compress: false` for already-compressed formats such as `qcow2`. Compressed disks are declared with an explicit `+gzip` media type — `application/vnd.ocm.software.vm.disk.raw.v1+gzip` — and never with the bare `…raw.v1` type, because the media type is the only signal downstream tooling has:

* The `File` input only derives `<detected>+gzip` when no `mediaType` is given. When the publisher sets `mediaType` explicitly, `compress: true` keeps that declared string verbatim (`bindings/go/input/file/blob.go:82-90`, `compressed.SetMediaType(file.MediaType)`), so declaring the bare `…raw.v1` on a compressed file produces a resource whose descriptor claims uncompressed `raw` while the bytes are gzip. Declaring `…raw.v1+gzip` is therefore mandatory, not cosmetic.
* `ocm download resource` decides by media type, not by sniffing bytes: `compression.Decompress` (`bindings/go/blob/compression/blob.go:138-162`) unwraps only `application/gzip` and `…+gzip` types, and only on the default `--extraction-policy auto` path (`bindings/go/cli/cmd/download/resource/cmd.go:240-242`); `--extraction-policy disable` writes the stream as-is (`cmd.go:256-259`).

Consumers therefore MUST decompress only if the bytes they hold are still compressed: with the default `auto` policy a correctly declared `+gzip` disk arrives already decompressed and the `vm.ocm.software/format` value (`raw`) describes it accurately; with `--extraction-policy disable` the file is still gzip and the importer must decompress first. The format label always names the *disk* format, never the transfer encoding — the `+gzip` suffix on the media type is the only place compression is expressed.

### 4. Packaging (build-time)

Three supported flows. The embedded flow is the recommended default for portability and air-gap.

#### Packaging Flow A — embedded local blob via `File` input (recommended)

The disk is added into the component version at construction time. The constructor produces an `InputFileBlob` (`bindings/go/input/file/blob.go`); the media type flows into `v2.LocalBlob.MediaType` (`bindings/go/constructor/construct.go`, `addColocatedResourceLocalBlob`); the blob is stored as an OCI layer in the descriptor manifest. This colocates the image with the component version as one signed, self-contained transport unit.

```yaml
components:
  - name: acme.org/vm/ubuntu-noble
    version: 24.04.1
    provider:
      name: acme.org
    resources:
      - name: disk
        type: VirtualMachineImage
        version: 24.04.1
        labels:
          - name: vm.ocm.software/format
            value: qcow2
            signing: true
        input:
          type: File
          path: ./noble-server-cloudimg-amd64.qcow2
          mediaType: application/vnd.ocm.software.vm.disk.qcow2.v1
```

The resulting descriptor resource (embedded local blob) looks like:

```yaml
resources:
  - name: disk
    version: 24.04.1
    relation: local
    type: VirtualMachineImage
    labels:
      - name: vm.ocm.software/format
        value: qcow2
        signing: true
    access:
      type: LocalBlob/v1
      localReference: sha256:842dc2c806b9f40402584518da8731913c1e92e48d92a9f9e95a96e32443be56
      mediaType: application/vnd.ocm.software.vm.disk.qcow2.v1
    digest:
      hashAlgorithm: SHA-256
      normalisationAlgorithm: genericBlobDigest/v1
      value: 842dc2c806b9f40402584518da8731913c1e92e48d92a9f9e95a96e32443be56
```

#### Packaging Flow B — external reference via `Wget` access

For images already published to an HTTP endpoint or object store; avoids duplicating the bytes into the component version.

```yaml
resources:
  - name: disk
    type: VirtualMachineImage
    version: 24.04.1
    labels:
      - name: vm.ocm.software/format
        value: qcow2
        signing: true
    access:
      type: Wget/v1
      url: https://cloud-images.acme.org/noble/noble-server-cloudimg-amd64.qcow2
      mediaType: application/vnd.ocm.software.vm.disk.qcow2.v1
```

Tradeoff: not air-gap-portable; the URL must remain reachable at consume time. A `Wget` URL is **mutable** — the bytes it serves can change after packaging. The resource records a `digest` at construction (`ProcessResourceDigest` validates the response then), but that digest MUST also be re-verified on every lazy download: `ResourceRepository.DownloadResource` wraps the response in `integrity.Verify(ctx, resource.Digest, …)` (`bindings/go/wget/repository/resource_repository.go:138-143`). That check is **verify-on-read**, not a gate before the blob is handed over: `Verify` returns a `digestBlob{verifyOnRead: true}` (`bindings/go/repository/integrity/integrity.go:127`, see `VerifiedOnRead` at `:144-150`) whose hash is compared only on the final `Read` and on `Close`. For a multi-GiB disk that is the only workable shape — buffering it to decide up front is exactly the OOM that decision 6 forbids — but it shifts an obligation onto the consumer: **the stream MUST be read to completion and closed, and that error checked, before the written image is imported, registered or otherwise committed**. Writing to a temporary path and renaming only after a clean close is the expected pattern. Consumption-time digest verification is what makes an otherwise-mutable reference safe (decision 8).

#### Packaging Flow C — external reference to an OCI-published disk

When the disk is already published as an OCI artifact (e.g. with ORAS), reference it natively for CAS layer deduplication and native OCI transport. Two access types apply, and they deliver **different bytes**:

* `OCIImageLayer/v1` (`bindings/go/oci/spec/access/v1/oci_image_layer.go`) addresses **one layer by digest**. `Repository.download` fetches it as raw content (`bindings/go/oci/repository.go:1033-1096`, `downloadLayer`), so the consumer receives the disk itself. **Use this for a `VirtualMachineImage` resource.**
* `OCIImage` addresses the **whole artifact**. Every access type other than `OCIImageLayer` goes through `downloadStream(…).Materialize(ctx)` (`repository.go:1055-1080`), which yields an OCI image layout tar of media type `application/vnd.ocm.software.oci.layout.v1+tar+gzip` (`bindings/go/oci/stream/oci.go:46-48`, `bindings/go/oci/spec/layout/media_type.go`) — on the default `--extraction-policy auto` the download unpacks that into an `oci-layout` / `index.json` / `blobs/` tree, not into a `qcow2`. Reference the whole artifact only when the consumer wants the layout (e.g. to re-push it), and then type the resource accordingly instead of as a `VirtualMachineImage`.

```yaml
resources:
  - name: disk
    type: VirtualMachineImage
    version: 24.04.1
    labels:
      - name: vm.ocm.software/format
        value: qcow2
        signing: true
    access:
      type: OCIImageLayer/v1
      ref: ghcr.io/acme/vm-images/ubuntu
      digest: sha256:842dc2c806b9f40402584518da8731913c1e92e48d92a9f9e95a96e32443be56
      mediaType: application/vnd.ocm.software.vm.disk.qcow2.v1
      size: 2147483648
```

The layer access is digest-addressed by construction — `Validate` rejects a tagged `ref` and a `digest` that disagrees with one embedded in the reference (`oci_image_layer.go:47-69`) — so it is immutable, but the layer is only guaranteed to be resolvable while a manifest in that repository still references it. For `OCIImage` references (field `imageReference`) a tag is pinned automatically: OCI digest processing at construction resolves the tag and rewrites the access to the resolved descriptor digest, so publishers need not pre-resolve a digest by hand.

Flow C is also the one flow that is **not** covered by the chunking of decision 9: ADR-0031 chunks opaque local blobs only and leaves native OCI artifacts untouched, so an oversized disk must take Flow A to be chunked.

### 5. Shipping configuration alongside the image

Configuration is a **separate resource** of `type: VirtualMachineConfig` — never embedded inside the disk blob. Two patterns:

**Small inline config** (cloud-init / ignition / sizing). The `UTF8` input (`bindings/go/input/utf8`) produces `application/x-yaml` or `application/json` media types — it does **not** allow setting an arbitrary media type. If the VM-specific config media type `application/vnd.ocm.software.vm.config.v1+yaml` is required, use the `File` input pointing at a YAML/JSON file with an explicit `mediaType`. Use `UTF8` when the generic `application/x-yaml` suffices.

**Bundle of config files** (kickstart + templates + scripts): the `Dir` input (`bindings/go/input/dir`) tar-packs the directory.

```yaml
resources:
  - name: config
    type: VirtualMachineConfig
    version: 24.04.1
    labels:
      - name: ocm.software/artifact-references
        version: v1alpha1
        signing: true
        value:
          - identity:
              name: disk
              version: 24.04.1
    input:
      type: Dir
      path: ./config
      mediaType: application/vnd.ocm.software.vm.config.v1+tar
```

**Association (image ↔ config binding).** The config resource is a *derived artifact* of the image resource, so it uses the spec's predefined [artifact-references label](https://github.com/open-component-model/ocm-spec/blob/main/doc/04-extensions/05-label-types/artifact-references.md) — `ocm.software/artifact-references` (label `version: v1alpha1`) — rather than a VM-specific link key. This ADR does **not** invent a resource→resource link; it reuses the one the spec already defines, along with its documented lookup algorithm and identity-selector matching. The label is placed on the derived (config) resource and its `value` is a list of `{ identity: { name, version, … } }` entries pointing back to the subject image resource; the image resource itself is unchanged.

**Blocker: the label `version` pattern rejects `v1alpha1`.** The spec mandates `version: v1alpha1` for this label, and `artifactref.FromLabels` (`bindings/go/descriptor/runtime/labels/artifactref/v1alpha1/artifactref.go`) accordingly skips any label whose version is neither empty nor `v1alpha1`. Both JSON schemas, however, constrain a label version to `^v[0-9]+$` — `bindings/go/constructor/spec/v1/resources/schema-2020-12.json:50-53` and `bindings/go/descriptor/v2/resources/schema-2020-12.json:50-58` — so a constructor file written as the spec requires fails `constructor/spec/v1.Validate*`. Relaxing that pattern to admit pre-release label versions is therefore a **prerequisite** of this convention and the one code change it needs (see *Discovery and Distribution*). Omitting the `version` field is not an acceptable workaround: the spec's lookup algorithm matches on `v1alpha1`, and an unversioned label implicitly means `v1`.

The image resource additionally carries one **signing-relevant** VM-specific label declaring its disk format (`Label` struct in `bindings/go/constructor/spec/v1/constructor.go` — fields `name`, `value`, `signing`, `version`):

* `vm.ocm.software/format` on the image resource — value is the disk-format enum: `raw | qcow2 | vmdk | vhd | vhdx | iso | ova`. This is a self-describing format declaration, not a cross-artifact link, so it stays VM-specific.

The label name is a subdomain of the reserved `ocm.software` prefix, as the spec's label-type naming scheme requires: label names are hierarchical DNS names, with `ocm.software` reserved for labels with a predefined meaning in the model and every other prefix owned by the defining organization. A VM label defined by this ADR is model-predefined, so it lives under `ocm.software` — `vm.ocm.software/format`, not an invented `software.ocm.vm/…` string.

Set `signing: true` on both the format label and the `ocm.software/artifact-references` binding label, so the declared format and the image↔config pairing are covered by the component signature and cannot be tampered with independently of the signed component version.

### 6. Transport of large images

VM images are routinely 2–40 GiB. Transport MUST use the streaming path from [ADR-0022](0022_streaming_resource_content.md) (`bindings/go/oci/stream`, `ResourceStream`, `oras.CopyGraph`), which moves content blob-by-blob with existence checks (layer deduplication) and never fully materializes the image in memory or `/tmp`. The OCI-registry backend benefits today. The CTF backend stores blobs as individual files, but true streaming for CTF is **not yet implemented** — tracked separately from this ADR; until it lands, large-image transport to/from a CTF may still buffer. This ADR mandates the streaming contract; closing the CTF gap is follow-up work.

Anti-pattern: do **not** rely on `Materialize()` for VM images. `Materialize()` is the sole path that builds a tar of the whole artifact and is the exact behavior that caused OOM on large images (ADR-0022); it exists only as a legacy fallback for consumers that still require a `blob.ReadOnlyBlob`.

For `Wget` and `OCIImageLayer` / `OCIImage` external access, transport moves only the reference; the bytes are fetched lazily at download time (subject to the consumption-time digest verification in decisions 4 and 8). Note that the `Materialize()` anti-pattern is exactly what a whole-artifact `OCIImage` reference hits on download, while `OCIImageLayer/v1` fetches the layer as raw content — another reason decision 4's Flow C types a disk resource as a layer reference.

### 7. Integrity and signing

Every VM image resource records a `digest` (computed automatically at construction — `genericBlobDigest/v1` for raw blobs, as in [ADR-0013](0013_oci_format_compatibility.md)). The component version is signed with the existing signing machinery ([ADR-0008](0008_signing_verification.md), [ADR-0023](0023_gpg_signing.md)). Because the `vm.ocm.software/format` and `ocm.software/artifact-references` labels are `signing: true`, the image, its configuration, and their association are all covered by a single component signature. No new signing work is required.

### 8. Consumption (deploy-time)

Retrieval reuses existing tooling; no new download handler is required for the baseline:

* `ocm download resource <component-version> --identity name=disk` streams the disk blob to disk; the command takes at most one positional argument (`cobra.MaximumNArgs(1)`, `bindings/go/cli/cmd/download/resource/cmd.go:49`) and selects the resource with `--identity`. Its default `--extraction-policy auto` ([ADR-0007](0007_resource_download.md)) decompresses a `+gzip` media type and extracts a `+tar` one; for a plain disk media type it writes the raw stream unchanged. `--extraction-policy disable` writes the stream verbatim in every case.
* For OVA (`+tar`) or dir-packed configuration, the default `auto` policy unpacks the archive into a directory.
* **Signature verification is a separate step.** `ocm download resource` does not check signatures: it verifies the resource content against its digest in the *pinned* descriptor (`GetPinnedComponentVersion`, `bindings/go/cli/cmd/download/resource/cmd.go:173`; see its `--help` text at `:65`), which only binds the bytes to the descriptor the reference pins — not to a signer. A consumer that requires signature coverage MUST run `ocm verify component-version <reference>` (`bindings/go/cli/cmd/verify/component-version`) first, or pin the reference with the signed normalized digest (`{component}:{version}@jsonNormalisation.v4alpha3+sha256:<hex>`) so the download is tied to the digest the signature covers.
* The deploying platform (a hypervisor driver, Kubernetes CDI/KubeVirt, or a cloud image importer) reads the `vm.ocm.software/format` label to select the import routine and resolves the paired `VirtualMachineConfig` resource by running the artifact-reference lookup algorithm — finding the config resource whose `ocm.software/artifact-references` label points at the image's identity.

OCM's responsibility ends at delivering verified bytes plus typed metadata. Actually booting or importing the VM is out of OCM scope and belongs to the consuming platform — OCM makes no assumptions about how the content is finally deployed.

```mermaid
graph TD
    classDef ocm fill:#FFF3BF,stroke:#A68C00,color:#000
    classDef oci fill:#D0EBFF,stroke:#1971C2,color:#000
    classDef client fill:#D3F9D8,stroke:#2B8A3E,color:#000

    CV["Component Version<br>acme.org/vm/ubuntu-noble:24.04.1"]:::ocm
    IMG["Resource: disk<br>type=VirtualMachineImage<br>label vm.ocm.software/format=qcow2"]:::ocm
    CFG["Resource: config<br>type=VirtualMachineConfig<br>label ocm.software/artifact-references→disk"]:::ocm

    CV --> IMG
    CV --> CFG

    IMG -->|"File input (embedded) OR<br>Wget/OCIImageLayer (referenced)"| DESC["Signed Descriptor"]:::ocm
    CFG -->|"UTF8/Dir/File input"| DESC

    DESC --> STORE["OCI Registry / CTF<br>(CAS layers)"]:::oci
    STORE -->|"ResourceStream + oras.CopyGraph<br>(blob-by-blob, no tar)"| DL["ocm download resource<br>+ digest check vs pinned descriptor"]:::client
    DL -->|"format label selects importer"| PLAT["Platform import<br>(KubeVirt / hypervisor / cloud)"]:::client
    DL -->|"artifact-references resolves config"| PLAT
```

### 9. Large-Blob Splitting (delegated to ADR-0031)

**Problem.** OCI registries impose per-push / per-layer size limits (e.g. Google Artifact Registry's ~10 GiB layer cap). A VM disk larger than that cannot be pushed as a single blob layer. OCM v1 transparently split large blobs into chunk layers on upload and reassembled them on download; OCM v2 lacks this. This blocks the 40 GiB+ artifact use case that motivates EPIC [#1290](https://github.com/open-component-model/ocm-project/issues/1290) and the predecessor discussion in [#12](https://github.com/open-component-model/ocm-project/issues/12).

**Decision.** VM images do **not** get a VM-specific splitting mechanism. Oversized **embedded local blobs** (Flow A) are chunked by the general mechanism decided in [ADR-0031](0031_oci_local_blob_chunking.md): `localBlob.localReference` points at an OCI image manifest with `artifactType: application/vnd.ocm.software.chunked-blob.v1`, whose ordered `layers` are the byte chunks and whose config blob (`application/vnd.ocm.software.chunked-blob.config.v1+json`) records the media type, digest, and size of the complete logical content. Layer order is content order; there is no chunk-index annotation. ADR-0031 owns the wire contract, the chunk-size configuration (a repository/provider option, not a constructor input field), and the reassembly path; this ADR adds no requirements beyond it.

**Scope limit that VM publishers must know.** ADR-0031 chunks opaque local blobs only: "Native OCI artifacts and OCI image layouts keep their original manifests and layers. An oversized layer in a native artifact produces a clear target error" (ADR-0031, *Scope*). A disk referenced via Flow C is such a native artifact, so it is never chunked — if the target registry rejects its layer size, the transfer fails rather than splitting. **Consequence:** a disk that exceeds the target registry's layer limit MUST be packaged with Flow A (embedded `File` input), which is also the recommended default.

What that buys the VM use case, restated as the properties a VM publisher can rely on (all guaranteed by ADR-0031, none of them VM-specific):

* The component descriptor is unchanged — `LocalBlob/v1` with the logical disk media type (decision 3) regardless of whether the blob was chunked. A chunked 40 GiB `qcow2` and an unchunked 2 GiB one are indistinguishable in the descriptor.
* The resource `digest` stays the digest of the complete logical byte stream and is stable across chunk sizes, so the signing coverage in decision 7 is unaffected by chunking.
* Reassembled bytes are byte-identical to the original, and consumers using `ocm download resource` (decision 8) see the reassembled stream — chunking is invisible above the storage layer.
* Both OCI registries and directory-backed CTFs store the same chunk graph via `oras.CopyGraph`, so the transport contract of decision 6 still holds.

Content-defined (rolling-hash) chunk boundaries, which would let a minimal edit to a large image re-upload only the affected chunks ([@jneisener](https://github.com/open-component-model/open-component-model/pull/3595#issuecomment-5619906576)), are an optimization on top of ADR-0031's fixed-boundary contract and are tracked in EPIC [#1290](https://github.com/open-component-model/ocm-project/issues/1290), not decided here.

**Limits are registry-specific, so chunking is not universally needed.** A 15 GiB single-layer push to `ghcr.io` succeeds today ([measured on this PR](https://github.com/open-component-model/open-component-model/pull/3595#issuecomment-5619548058)), while Google Artifact Registry rejects at ~10 GiB and Quay enforces `MAXIMUM_LAYER_SIZE`. Whether a VM image needs chunking at all is therefore a property of the target registry, not of the image — so it is not something a VM publisher declares in the constructor. ADR-0031's initial version expresses the trigger as a **single global `maxChunkSize`** (`type: oci.config.ocm.software/v1alpha1`) with no host overrides and no auto-detection; a built-in per-registry limit table — OCM v1's `blobLimits` per host in `blobLimits.ocireg.ocm.config.ocm.software` — is explicitly deferred there for research. Until that lands, an operator pushing to a mix of registries must set `maxChunkSize` to the smallest limit among them.

---

## Pros and Cons of the Options

### Option 1 — Resource-typed convention with media-type registry + label binding (chosen)

Pros:

* No component-descriptor schema change; every existing OCM tool keeps working.
* Reuses the existing input/access/streaming/signing machinery — no new binding module for the baseline.
* Media-type registry enables format-aware download and import dispatch.
* Supports both air-gap (embedded) and OCI-native (referenced) delivery.
* Granular per-artifact digests and independent signing coverage for image and config.

Cons:

* The image↔config binding is a label convention (`ocm.software/artifact-references`), not a schema-enforced relation. This is the spec's own predefined linking label with a documented lookup algorithm, not a construct invented here, and it is `signing: true` so tampering is detectable; but it is still a soft link a consumer must resolve rather than a hard descriptor edge.
* Consumers must learn the media-type registry to dispatch correctly.
* The binding label needs a schema fix first: the constructor and descriptor v2 label schemas pin `version` to `^v[0-9]+$` and reject the spec's `v1alpha1` (decision 5).

### Option 2 — New first-class descriptor kind `virtualMachine`

Pros:

* Strongly typed disk/config fields; no label convention needed.

Cons:

* Requires a component-descriptor schema change and version bump.
* Breaks every existing tool that only understands resources.
* Contradicts the model principle that resources are the universal artifact abstraction.

### Option 3 — Single OVA-only tarball resource

Pros:

* One artifact to move; trivially simple.

Cons:

* Opaque blob defeats per-artifact digests and independent signing granularity.
* No media-type dispatch — a consumer cannot tell the disk format without unpacking.
* Forces a full download before any part (even config) can be inspected.

---

## Discovery and Distribution

The baseline convention (decisions 1–8) is almost entirely documentation-level: the media types and resource `type` strings are conventions, and so are the two label keys. It needs exactly **one code change** — relaxing the label `version` pattern `^v[0-9]+$` in `bindings/go/constructor/spec/v1/resources/schema-2020-12.json` and `bindings/go/descriptor/v2/resources/schema-2020-12.json` so the spec-mandated `ocm.software/artifact-references` version `v1alpha1` validates (decision 5). That fix is not VM-specific; it unblocks the spec's artifact-linking label for every consumer. The convention itself is distributed by publishing the media-type registry table and label contract in the website reference documentation.

Optional follow-ups (not required by this ADR):

* A VM-format `BlobTransformer` for on-download format conversion (e.g. `qcow2` → `raw`) per [ADR-0007](0007_resource_download.md).
* A Go constants file for the VM media types if the team later wants compile-time reuse.

**Chunking of oversized blobs is not part of this ADR** — [ADR-0031](0031_oci_local_blob_chunking.md) owns the representation and EPIC [#1290](https://github.com/open-component-model/ocm-project/issues/1290) the implementation (chunk packing/reading, chunk-size configuration, tests, end-user documentation). Decision 9 only records the properties VM publishers inherit from it.

---

## Conclusion

OCM ships VM images and their configuration as ordinary signed resources: dedicated `VirtualMachineImage` / `VirtualMachineConfig` types, a namespaced `application/vnd.ocm.software.vm.*` media-type registry, embedded (`File`) or referenced (`Wget` / `OCIImageLayer`) access, streaming transport for large blobs, a `vm.ocm.software/format` label declaring the disk format, and the spec's `ocm.software/artifact-references` linking label binding configuration to its image. This delivers verified, self-describing, air-gap-capable VM artifacts with no change to the component-descriptor schema — the one prerequisite is relaxing the label `version` schema pattern so the spec's `v1alpha1` linking label validates. Embedded images that exceed registry size limits need no VM-specific handling: they are chunked by the general mechanism from [ADR-0031](0031_oci_local_blob_chunking.md), transparently to the descriptor, the resource digest, and the download path; externally referenced native OCI artifacts are outside that mechanism's scope and must be embedded instead if they exceed a target's layer limit.
