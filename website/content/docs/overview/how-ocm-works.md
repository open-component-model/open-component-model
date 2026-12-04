---
title: "How OCM Works"
description: >
  How OCM gives software a verifiable identity and moves it securely across any boundary,
  from build to deployment in sovereign and air-gapped environments.
weight: 10
---

Most software supply chains have the same gap: you can build and sign container images, but once artifacts move across registries, organizations, or into an environment with no internet access, the trust chain breaks. There is no standard way to describe what a complete release contains, sign it as a whole, move it intact, and verify it at the destination.

OCM fills that gap with four steps: **Pack** your software into a verifiable delivery unit, **Sign** it once to establish an end-to-end trust chain, **Transport** it across any boundary without losing integrity, and **Deploy** it with configurable signature verification at the target.

## What Is a Component?

The foundation of OCM is the **component version**: a named, versioned collection of everything that belongs to a release - container images, Helm charts, config files, binaries, and documentation.

Each component version carries a **component descriptor**, a machine-readable manifest that records what is inside, where it came from, and how to access it. This descriptor is what every other step depends on. Pack creates it. Sign secures it. Transport carries it. Deploy reads it.

OCM is artifact-agnostic. OCI images, Helm charts, Kustomize configuration, and plain binaries are all described the same way, stored in standard OCI registries, and handled by the same tooling.

## Pack

Packing means declaring your artifacts in a component constructor file and storing the result as a component version in a repository: an OCI registry or a local CTF archive.

The result is a **Software Bill of Delivery (SBoD)**: a machine-readable record of everything in this release - which artifacts, their versions, where they live, and how to retrieve them. It is the single authoritative manifest for a delivery. Add a signature and it becomes cryptographically verifiable from build to deployment.

Components can [reference other components]({{< relref "component-identity.md" >}}), so a product made of multiple services becomes a component graph that travels as one unit. No manual coordination of which sub-service belongs to which release.

## Sign

OCM signs the **component descriptor**, not individual files. The descriptor records a cryptographic digest for each artifact it covers. One signature over that descriptor protects the full delivery: images, charts, configs, and the recorded digests of referenced sub-components.

The key design decision: **access coordinates are excluded from what gets signed**. What gets signed is what artifacts *contain* - their content digests - not where they are stored. When a component is transferred to a different registry, or moved across an air gap, the access references update to point at the new location. The content digests do not change. The signature stays valid.

Sign once in your build environment. Anyone with the public key can verify the component anywhere, even after it has crossed multiple registries or an air gap.

For regulated industries, the signed descriptor is a tamper-evident record of exactly what was shipped and by whom.

## Transport

Software needs to move between registries, across organizations, and into environments with no external network access. Sovereign cloud scenarios require data residency, operational independence, and a fully auditable supply chain - without depending on connectivity to the source.

OCM's [transfer model]({{< relref "transfer-concept.md" >}}) supports three patterns:

- **Registry to Registry**: direct copy between connected OCI registries.
- **Registry to CTF archive**: export to a portable [Common Transport Format (CTF)]({{< relref "docs/concepts/transfer-concept.md#common-transport-format-ctf" >}}) file for air-gapped or offline transfer.
- **CTF archive to Registry**: import into the target environment.

The CTF archive is the key to air-gapped delivery. It is a filesystem-based snapshot of a component version. When configured to embed all artifacts, it becomes fully self-contained: the component descriptor, the artifacts, and the signatures travel together. Copy the archive to a USB drive, transfer it via `scp`, or use whatever mechanism is available. On the other side, import it into the target registry. The same public key that verified the component in the build environment verifies it in the air-gapped cluster. No re-signing needed.

## Deploy

Once a component arrives, [OCM controllers]({{< relref "ocm-controllers.md" >}}) take over on Kubernetes. They resolve the right component version, fetch the specific artifacts, and apply them to the cluster automatically. When configured to verify signatures, the chain stops if any check fails before anything is applied.

Deployment is not a one-time event. The same cycle handles **day-2 operations**: upgrades, configuration changes, migrations - all within the target environment, without calling back to the source. For air-gapped and sovereign deployments, this matters: the target environment can receive, verify, deploy, and later upgrade software without any dependency on the network it was originally delivered from.

{{< callout title="Secure Delivery for Sovereign Clouds" >}}
"Sovereign" means more than air-gapped. It means the target environment can receive, verify, deploy, and **upgrade** software completely on its own. Components carry everything needed for the full lifecycle, making OCM a natural fit for regulated industries, government infrastructure, and any scenario where supply-chain control is non-negotiable.
{{< /callout >}}

## Dive Deeper

- **[Getting Started]({{< relref "getting-started.md" >}})**: hands-on with the OCM CLI.
- **[Component Identity]({{< relref "component-identity.md" >}})**: naming, versioning, and the descriptor in detail.
- **[Signing]({{< relref "signing-and-verification-concept.md" >}})**: cryptographic integrity, normalization, and trust anchors.
- **[Transfer]({{< relref "transfer-concept.md" >}})**: how content moves across boundaries.
- **[Controllers]({{< relref "ocm-controllers.md" >}})**: automated deployment on Kubernetes.
- **[Plugins]({{< relref "plugin-system.md" >}})**: extending OCM for your stack.
- **[Benefits]({{< relref "benefits.md" >}})**: why OCM matters.
