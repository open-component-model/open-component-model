---
title: "We did another Hackathon!"
description: "Recap of the second IPCEI-CIS hackathon at SAP Innovation Center in Potsdam: what the OCM team built during three days of hacking in November."
date: 2026-12-14T12:00:00+01:00
contributors: []
tags: ["ocm", "kro", "flux", "cosign", "attestation", "oci", "neonephos"]
draft: false
---

## Back @ SAP Innovation Center Potsdam

From 24.11.2026 to 26.11.2026 we were back at the [SAP Innovation Center in Potsdam](https://maps.app.goo.gl/xWjXeojfLuXJdyzw8)
for the second [IPCEI-CIS hackathon](https://apeirora.eu/content/news/apeirora-ipcei-cis-hackathon/). Potsdam in November
wasn't quite as cozy [as it had been in July]({{< relref "2026-08-03-ipcei-cis-hackathon-potsdam.md" >}}), so we stayed
inside and took over the ground floor of the Potsdam office with about twice as many attendees as last time.

The [IPCEI-CIS Initiative](https://www.8ra.com/) brings sovereignty to Cloud Infrastructure and Services in Europe.
A sovereign cloud is only useful if you can get software into it, keep it verifiable on the way, and run it once it is
there. So that is what the OCM team focused on this time.

This is what twice as many attendees looked like:
![The hackathon participants at SAP Innovation Center Potsdam in November](/images/ipcei-cis-potsdam-november.jpg)

We worked on several projects, most notably these six:

### Controlled rollouts with OCM and kro

One cluster, three environments, one new component version, and suddenly everything runs the new version, because a
kro `ResourceGraphDefinition` is cluster-scoped. We looked at revision pinning from
[KREP-009](https://github.com/kubernetes-sigs/kro/blob/main/docs/design/proposals/versioning.md): an `Instance`
chooses the revision of the RGD that it uses, so you deliver once and promote each environment when it is ready, as
long as the `Component` is part of the graph.

You can read more about this in
[Deliver Once, Promote When Ready: Controlled Rollouts on Shared Clusters with OCM and kro]({{< relref "2026-11-25-revision-gated-instance-deployment-with-kro.md" >}}).

### A "simple" way to deploy with OCM

_I have an OCM component with a Helm chart in it. How do I deploy it?_ Today, the answer involves a
`ResourceGraphDefinition` per chart and a hand-written mapping of every image to the chart values. We built a proof of
concept that deploys a component with one object that looks like a Flux `HelmRelease`, and localizes the chart images
with a signed label in the component.

You can read more about this in [A "Simple" Way to Deploy with OCM?]({{< relref "2026-11-27-a-simple-way-to-deploy-with-ocm.md" >}}).

### Signing OCM components with cosign

Can you sign a component version with plain cosign, transfer it into an air-gapped environment, and verify it there
with plain cosign? Sometimes, yes. For most real-world components, the transfer changes the manifest digest and the
signature no longer applies. We tried an experiment that kept the signature valid, and learned why we do not pursue it.

You can read more about this in
[Signing OCM Components with Cosign: An Experiment]({{< relref "2026-12-01-cosign-signable-components.md" >}}).

### From scanner output to signed verdict

_Was this component scanned, and did it pass?_ Scanner output usually stays in DevOps tooling, so each consumer
downstream must decide again if they trust it. We scanned the SBOMs and Helm charts of a component with Trivy and
Kubescape, checked the findings with Rego policies, and signed the verdict as an in-toto attestation. We attached the
attestation to the component descriptor as an OCI referrer, so a deployment pipeline can verify the verdict before it
accepts the component. `ocm transfer` does not copy this referrer yet. When you map the verdict to OSCAL controls, it
also gives compliance teams machine-readable audit evidence.

You can read more about this in
[From Scanner Output to Signed Verdict]({{< relref "2026-12-02-scan-verdict-attestation.md" >}}).

### What's in this registry?

_Which components are in this registry?_ Until now, you needed 3rd party tools to answer this for an OCI registry. With
the catalog API, `ocm get cv` and `ocm transfer cv` now list the components of OCI registries that support it, and the
new `ocm get components` makes the available component names discoverable through OCM.

You can read more about this in
[What's in This Registry? Listing Components with OCM]({{< relref "2026-12-09-listing-components-in-oci-registries.md" >}}).

### What is attached to this component?

_Which SBOMs, VEX documents, signatures, and provenance come with this component?_ Tools attach this evidence through
three different channels: OCI referrers, BuildKit in-toto attestations in the image index, and OCM-local resources. No
single query showed all of them. The prototype command `ocm get attestations` queries all three channels, merges the
results per resource, and can follow component references through a whole product.

You can read more about this in
[Inspecting Every Attestation Attached to a Component]({{< relref "2026-12-14-inspecting-attestations-with-ocm.md" >}}).

## Conclusion

We again had a great time in Potsdam working on this mix of concepts, proofs of concept, and new features that will land
in the near future. With all of them, we hope to advance the IPCEI-CIS effort of providing independent cloud
infrastructure for European citizens.

If you want to tell us what you think about any of them, the [community page]({{< relref "community/_index.md" >}})
shows how to reach us.

Thanks to everyone in Potsdam for three good days of hacking. See you at the next one!
