---
title: "Sign Once with Cosign, Verify Anywhere"
description: "A cosign signature on an OCM component version now survives transfer to another registry, even when the component references images that live elsewhere."
date: 2026-11-26T10:00:00+01:00
contributors: []
tags: ["ocm", "signing", "cosign", "sigstore", "transfer", "air-gap", "supply-chain"]
draft: true
---

[Cosign](https://docs.sigstore.dev/cosign/signing/overview/) is how most teams sign container images today. An OCM
component version is stored in an OCI registry, just like an image. So it is fair to ask: can we sign a component with
plain cosign, move it to another registry or into an air-gapped environment, and verify it there with plain cosign?

For some components the answer is already yes. In this post we show when it works, why it stops working for most
real-world components, and the idea that could make it work for all of them.

Our example is the component `acme.org/demo` in version `1.0.0` with a single resource, the `podinfo` image. We move
it from the registry `source.example.com` to the registry `target.example.com`.

## Cosign Signs a Manifest Digest

Cosign does not sign content directly. It signs the digest of an OCI manifest and stores the signature in the same
repository, as a referrer of that manifest. `cosign verify` looks up the signatures for a digest. If a single byte of
the manifest changes, its digest changes, and the signature no longer applies.

For a component version, the version tag points to a manifest that contains the *component descriptor* as a layer. The
descriptor lists the resources of the component, each with its digest and its *access*: the information where the
resource can be fetched. Any change to the descriptor therefore changes the manifest digest.

## It Already Works If Everything Travels Inside the Component

A resource can be stored inside the component version itself. OCM calls this a *local blob*. The access of a local
blob is not a location. It is the digest of the content. So first, we store `podinfo` as a local blob:

```yaml
name: podinfo
access:
  type: LocalBlob/v1
  localReference: sha256:bdb3d8b26f5e…
```

Such a component version is a self-contained OCI artifact: the descriptor and all content are layers of one manifest.
Nothing in it depends on the registry it is stored in. We can copy it like an image.

First, we ask the source registry for the manifest digest of our component version:

```console
$ oras resolve source.example.com/component-descriptors/acme.org/demo:1.0.0
sha256:f8e9c0b7e0df…
```

We sign exactly this digest with cosign:

```bash
cosign sign --key cosign.key \
  source.example.com/component-descriptors/acme.org/demo@sha256:f8e9c0b7e0df…
```

Then we copy the component to the target registry with plain `oras`. The flag `-r` also copies the referrers of the
manifest, and the cosign signature is one of them:

```bash
oras cp -r \
  source.example.com/component-descriptors/acme.org/demo:1.0.0 \
  target.example.com/component-descriptors/acme.org/demo:1.0.0
```

The target registry reports the same digest:

```console
$ oras resolve target.example.com/component-descriptors/acme.org/demo:1.0.0
sha256:f8e9c0b7e0df…
```

So the signature is still valid, and cosign verifies the component in the target registry:

```bash
cosign verify --key cosign.pub \
  target.example.com/component-descriptors/acme.org/demo@sha256:f8e9c0b7e0df…
```

## It Breaks When a Resource Lives Somewhere Else

Most components do not carry their images inside. They reference images stored in other repositories or even other
registries. So now we do not embed `podinfo`, but reference the image in the source registry:

```yaml
name: podinfo
access:
  type: OCIImage/v1
  imageReference: source.example.com/stefanprodan/podinfo:6.7.1
```

An air-gapped environment cannot reach `source.example.com`. A byte-for-byte copy of the component's oci artifact with `oras cp` does not help here:
the copied descriptor would still point to the source registry. This is the job of `ocm transfer`. It copies the image
to the target registry as well and rewrites the access to point to the copy:

```yaml
name: podinfo
access:
  type: OCIImage/v1
  imageReference: target.example.com/stefanprodan/podinfo:6.7.1
```

But now the descriptor changed, and with it the manifest digest. The source registry reports one digest:

```console
$ oras resolve source.example.com/component-descriptors/acme.org/demo:1.0.0
sha256:bdbd2e9a1786…
```

The target registry reports another:

```console
$ oras resolve target.example.com/component-descriptors/acme.org/demo:1.0.0
sha256:6188048b4394…
```

The cosign signature was made for a digest that does not exist in the target. It cannot be verified there.

OCM's own signatures (`ocm sign`) never had this problem, because they ignore locations. But they live inside the
descriptor, where cosign, policy engines and admission controllers cannot see them.

## The Idea: Store the Normalized Descriptor As A Separate Artifact

The image (so, the content) did not change when it was moved. Only its location (so, the image reference) did. So we split the descriptor into two documents:

* The **normalized descriptor**: the normalized descriptor is the concept that OCM's own signature use to ignore locations to keep the signatures valid across transfers. The normalized descriptor strips the descriptor of all its resource's accesses. It only keeps their digests which is used to ensure the actual content of the resource does not change during transfer.  
*The idea is to point the version tag to the normalized descriptor's oci artifact, and sign that with cosign. It is identical in every registry, and the signature survives transfer.*

* The **access descriptor**: the original descriptor that contains the locations of its resources. Those are required to access the content. As the locations change on every transfer, its digest changes on every transfer.  
*The idea is to store it as a referrer of the normalized descriptor's oci artifact.*

```mermaid
flowchart LR
    subgraph src["source.example.com"]
        direction TB
        S1["Cosign signature"] -->|signs| N1["Normalized descriptor"]
        A1["Access descriptor<br/><br/>resource location: source.example.com"] -.->|must match| N1
    end
    subgraph dst["target.example.com"]
        direction TB
        S2["Cosign signature"] -->|signs| N2["Normalized descriptor"]
        A2["Access descriptor<br/><br/>resource location: target.example.com"] -.->|must match| N2
    end
    src ==>|ocm transfer| dst
```

Is the unsigned part safe? Yes. Every time OCM reads a component, it removes the locations from the access descriptor
and checks that the result is byte for byte the signed, normalized descriptor. Every downloaded resource is checked
against the digest in the signed document. A location may change. The content it points to may not.

## Sign, Transfer, Verify

The new layout is experimental and not merged to `main`. On the branch of the
[pull request](https://github.com/open-component-model/open-component-model/pull/3888), we enable it in the OCM
configuration file `ocmconfig.yaml`:

```yaml
type: generic.config.ocm.software/v1
configurations:
  # store component versions as normalized descriptor + access descriptor
  - type: oci.storage.config.ocm.software/v1alpha1
    componentVersionLayout: normalized
  # take referenced images along on transfer
  - type: oci.uploader.transfer.config.ocm.software/v1alpha1
```

We publish the same component as before, with `podinfo` referenced as an image in the source registry:

```bash
ocm add componentversion --config ocmconfig.yaml \
  --repository oci::source.example.com \
  --constructor component-constructor.yaml
```

We ask the source registry for the manifest digest:

```console
$ oras resolve source.example.com/component-descriptors/acme.org/demo:1.0.0
sha256:2a6ee1eb95e4…
```

We sign it with cosign, exactly as before:

```bash
cosign sign --key cosign.key \
  source.example.com/component-descriptors/acme.org/demo@sha256:2a6ee1eb95e4…
```

We transfer the component, and the image with it:

```bash
ocm transfer componentversion --config ocmconfig.yaml \
  oci::source.example.com//acme.org/demo:1.0.0 \
  oci::target.example.com
```

The access of `podinfo` was rewritten from `source.example.com` to `target.example.com`, as in the previous section.
This time the target registry still reports the same digest:

```console
$ oras resolve target.example.com/component-descriptors/acme.org/demo:1.0.0
sha256:2a6ee1eb95e4…
```

And `ocm transfer` carried the signature along, so cosign verifies the component in the target registry:

```console
$ cosign verify --key cosign.pub \
    target.example.com/component-descriptors/acme.org/demo@sha256:2a6ee1eb95e4…

The following checks were performed on each of these signatures:
  - The cosign claims were validated
  - The signatures were verified against the specified public key
```

No second signature, no signing key in the target environment, no OCM-specific signing or verification tooling. The same works
across a real air gap, with the component carried as a CTF archive in between.

## The Two Storage Formats Compared

This is what the registry stores for our example component, with `podinfo` as an image reference, in both layouts. A
dotted arrow leads from a manifest to an OCI referrer of it. The `podinfo` image itself is stored in its own repository
in both cases. The descriptor only references it. Local blobs, if a component has any, are layers next to the
component descriptor.

### Current Layout

```mermaid
flowchart LR
    T1(["tag 1.0.0"]) --> M1
    subgraph M1["Component manifest · changes when an access is rewritten"]
        direction TB
        F1["Layer: component descriptor<br/>resources, digests and access"] ~~~ B1["Layers: local blobs, if any"]
    end
    M1 -.->|referrer| S1["Cosign signature"]
```

### Normalized Layout

```mermaid
flowchart LR
    T2(["tag 1.0.0"]) --> M2
    subgraph M2["Normalized manifest · identical in every registry"]
        N2["Layer: normalized descriptor<br/>resources and digests, no access"]
    end
    subgraph A2["Access manifest · rewritten on every transfer"]
        direction TB
        F2["Layer: component descriptor<br/>resources, digests and access"] ~~~ B2["Layers: local blobs, if any"]
    end
    S2["Cosign signature"]
    M2 -.->|referrer| A2
    M2 -.->|referrer| S2
```

| | Current layout | Normalized layout |
| --- | --- | --- |
| The version tag points to | the manifest with the full descriptor | the manifest with the normalized descriptor |
| `artifactType` of the tagged manifest | `…component-descriptor.v2` | `…component-descriptor.normalized.v1` |
| Manifest digest after a transfer | changes when an access is rewritten | stays the same |
| Access and local blobs | in the tagged manifest | in the access manifest, a referrer of the tagged manifest |
| Cosign signature after a transfer | not carried by `ocm transfer`, and lost when the digest changed | carried by `ocm transfer`, verifies as is |

## Where We Are

During the implementation, we discovered several issues with this experimental concept - to mention a few:

- Duplication of the access descriptors everytime the digest changes (e.g. adding or transferring the same component with different accesses, signing with OCM's own signature, adding a label, ...).
- Determining the correct access descriptor (the current experimental implementation uses a client side created timestamp on the access descriptor).
- Significant increase in the number of required HTTP HEAD and GET requests to resolve a component version.

Besides, we also have other ideas in mind that require OCM to own the signing of component versions. This would diminish the value of the normalized layout, as OCM would have to provide its own signing and verification tooling, which is not the goal of this concept.

Therefore, we are currently not planning to merge the normalized layout into `main`. We are still happy to receive feedback and further discuss the concept and implementation.
