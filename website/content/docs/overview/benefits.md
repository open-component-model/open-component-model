---
title: "Benefits of OCM"
description: "The specific problems OCM solves: a delivery manifest per release, one signature per release, air-gapped delivery, and sovereign day-2."
icon: "✨"
weight: 20
toc: true
---

Most delivery pipelines have no authoritative answer to "what exactly is in this release?" Images land in one registry, charts in another, configs in Git. There is no standard way to describe a complete release as a single unit, sign it, verify it after transfer, or move it into an isolated environment. OCM provides that standard.

## A delivery manifest for the entire release

When something goes wrong in production, the first question is: what exactly was deployed? For most teams, that answer requires manual digging across registries, Git history, and CI logs.

OCM gives every release a single **component descriptor**: a machine-readable manifest that records every artifact, its version, its content digest, and how to access it. Add a signature and it becomes a tamper-evident **Software Bill of Delivery (SBoD)**: a verifiable record of exactly what was shipped and by whom.

Unlike a Software Bill of Materials (SBOM), which describes dependencies inside a running application, an SBoD covers everything needed to deploy it: images, charts, configuration, and all supporting artifacts. If your images already carry SBOMs, OCM discovers and transfers them as part of the delivery. See [Software Bills of Materials]({{< relref "docs/concepts/sboms.md" >}}).

## One signature for the whole release

A single OCI image signed with Cosign can be copied to another registry and verified there, as long as the copy brings the signature along. The signature is a separate artifact next to the image, so every copy tool in the path has to carry it, and some drop it without warning. A release also consists of more than one image: charts, configuration, and other artifacts, each needing its own signature. A signature on an image says who signed that image. It does not say which release the image belongs to.

OCM signs the **component descriptor**, not individual files. The descriptor holds the content digest of every artifact in the release, so one signature covers the entire delivery, including which artifacts belong together. The signature is stored in the descriptor and travels with it, so it does not depend on a copy tool preserving separate signature artifacts. Registry addresses are excluded from what gets signed: the signed content is *what the artifacts contain*, not *where they are stored*. Artifacts can move to other registries or storage locations and the signature stays valid.

The result: sign once in your build pipeline. Verify anywhere, including in a cluster that cannot reach the registry the component was originally signed in.

## Air-gapped delivery with a portable format

Delivering software into an isolated network, a sovereign cloud, a government datacenter, or an industrial site, has no standard solution in vanilla OCI. Teams typically rely on manual procedures, proprietary tools, or one-off scripts to export artifacts and import them on the other side.

OCM provides the **Common Transport Format (CTF)**: a portable, filesystem-based repository format for component versions. OCM's transfer tooling moves a component version into a CTF archive. When configured to embed all artifacts, the archive becomes self-contained: component descriptor, artifacts, and signatures travel together. Move that file to the isolated environment by whatever means is available (USB drive, `scp`, shared storage), then import it into the target registry. No re-signing needed. No network access required at the destination. The same public key that verified the component at the source verifies it in the air-gapped cluster.

## Autonomous day-2 in sovereign environments

Getting software into an isolated environment is one problem. Keeping it up to date without a network connection back to the source is another. Without a standard model, upgrades require manual transfers, manual triggers, and human coordination across the air-gap boundary.

OCM's Kubernetes controllers automate deployment and reconciliation after a component version arrives. When a new version is imported into the local registry, the controllers detect it and reconcile the cluster to the new state automatically. When configured to verify signatures, the chain stops before anything is applied if a check fails. No callback to the source, no manual trigger.

For connected environments, the Replication controller watches an upstream registry and mirrors new component versions into a local one automatically. Combined with the other controllers, this means upgrades in a sovereign environment can be as automated as in a fully connected one.

## Works with your existing tools

OCM stores component versions as OCI artifacts. If your registry already handles OCI images, it handles OCM components too, without additional configuration or new infrastructure. GitHub Container Registry, Amazon ECR, Azure Container Registry, Harbor, and JFrog Artifactory all work out of the box.

Signing uses algorithms your team may already rely on: RSA key pairs, GPG, PEM certificate chains, or keyless Sigstore. No new signing service required.

For deployment, OCM fits into GitOps workflows you already operate. Flux and Argo CD deploy OCM-sourced artifacts once an orchestrator such as kro passes them the artifact locations. kro uses OCM Resource status fields to wire resolved artifact locations into its ResourceGraphDefinitions. If your stack needs something OCM does not cover out of the box, the plugin system lets you add custom access types, upload handlers, and downloaders without touching the core. See [Plugin System]({{< relref "docs/concepts/plugin-system.md" >}}).

## Traceable across the full lifecycle

Every component version has a stable, globally unique identity and records the content digest of every artifact it contains. That combination is the foundation for meaningful traceability.

For compliance audits: the signed component descriptor is a tamper-evident record of the artifacts and metadata covered by the signature. Any running workload can be traced back to the exact build that produced it.

For vulnerability response: when a CVE affects a specific artifact version, the content digest in the descriptor makes it possible to find every component version that bundles that artifact, and by extension every deployment that contains it. [Open Delivery Gear (ODG)](https://github.com/open-component-model/open-delivery-gear) is built on this foundation. ODG subscribes to OCM component versions, runs continuous security and compliance scans, tracks findings against configurable SLAs, and surfaces which of your deployments are affected when a vulnerability is published.

## Open source

OCM is Apache-2.0 licensed. The specification, CLI, Kubernetes controllers, and all tooling are developed in public repositories under the [open-component-model](https://github.com/open-component-model) GitHub organization.

OCM is a hosted project of the [NeoNephos Foundation](https://neonephos.org/), a Linux Foundation Europe initiative dedicated to advancing open source projects for cloud-native digital sovereignty. NeoNephos brings together organizations working on sovereign cloud infrastructure.

The project operates with open governance: a Technical Steering Committee oversees direction, Special Interest Groups (SIGs) drive specific areas of work, and all decisions happen in the open. The [community repository](https://github.com/open-component-model/community) is the starting point for getting involved, whether contributing code, joining a SIG, or following project decisions.

The project has active maintainers and contributors in adjacent open-source projects including [kro](https://kro.run/), [Flux](https://fluxcd.io/), and [External Secrets Operator](https://external-secrets.io/latest/).

## Start here

[Getting Started]({{< relref "docs/getting-started/_index.md" >}}) walks through creating a component version and deploying it. For signing, see the [Sign Guides]({{< relref "docs/guides/sign/_index.md" >}}).
