---
title: Kubernetes Controllers
description: "Learn about the OCM Kubernetes controllers: what they do, how they interact, and how they automate component delivery into a cluster."
icon: "🏁"
weight: 7
toc: true
hasMermaid: true
---

The OCM controllers reconcile OCM component versions into a Kubernetes cluster. They form a chain of four custom resources, each depending on the previous one becoming `Ready`:

- **Repository** validates that an OCM repository is reachable.
- **Component** resolves and verifies a component version from that repository.
- **Resource** fetches a specific resource from the component version.
- **[Deployer and NamespacedDeployer]({{< relref "kubernetes-deployer.md" >}})** download the resource content and apply it to the cluster.

A fifth resource, **Replication**, sits alongside the chain rather than within it. Instead of delivering content into the cluster, it transfers a resolved component version from one OCM repository to another, mirroring `ocm transfer` as a controller.

A sixth resource, **Discovery**, also sits alongside the chain. It publishes a filtered, optionally projected view of a `Component`'s transitive reference graph without downloading artifacts or applying anything to the cluster.

## Architecture

The OCM controllers act as a bridge between an OCM repository and a Kubernetes cluster. Rather than pulling manifests from a Git repository or a plain OCI image, they consume structured OCM component versions — complete with provenance, signatures, and access metadata — and translate them into running workloads.

This separation means that the same component version can be deployed to multiple clusters, across air-gapped environments, or with different credential configurations, without changing what was published. The controllers handle resolution, verification, and delivery. The component author controls what gets shipped and how it is signed.

<details>
<summary>Show architecture diagram</summary>

{{< inline-svg src="images/controller-tam.svg" >}}

</details>

## The Reconciliation Chain

Each custom resource in the chain depends on the previous one being `Ready`. A child object declares a reference to its parent by name, and will not proceed until the parent has been successfully reconciled. This gives each step a clear responsibility and a clear failure surface.

```mermaid
flowchart LR
    classDef crd fill:#e8f4fd,stroke:#2c7be5,color:#1a1a2e

    Repository["Repository"]
    Component["Component"]
    Resource["Resource"]
    Deployer["Deployer\n(cluster-scoped)"]

    Repository -->|referenced by| Component
    Component  -->|referenced by| Resource
    Resource   -->|referenced by| Deployer

    class Repository,Component,Resource,Deployer crd
```

### Repository

A `Repository` validates that a given OCM repository is reachable and healthy. It is the entry point for the entire chain — without a `Ready` repository, nothing downstream can proceed. You configure it with the registry base URL and type, plus any credentials needed to reach it.

[API reference]({{< relref "/docs/reference/kubernetes-api/repository.md" >}})

### Component

A `Component` tracks a specific OCM component within a repository. You give it a component name and a semver constraint, and it continuously resolves the highest matching version. Once resolved, the controller verifies the component descriptor and optionally checks cryptographic signatures. The resolved version and digest are published in its status for downstream objects to consume.

You can control whether the controller is allowed to move to a lower version if the constraint is relaxed (`downgradePolicy`), and narrow the candidate set further with a regex filter on version strings.

[API reference]({{< relref "/docs/reference/kubernetes-api/component.md" >}})

### Resource

A `Resource` selects a specific artifact from within a resolved component version. You identify the artifact by name (and optionally by a path through nested component references). Once the parent `Component` is `Ready`, the controller fetches the resource descriptor — access information, digest, type, labels — and stores it in its status.

You can attach CEL expressions via `additionalStatusFields` to extract values from the descriptor and surface them in `status.additional`. This is useful when downstream tools like [Kro](https://kro.run/) need to wire specific values — such as an image reference or chart version — into their own resources without parsing the full descriptor themselves.

With `verificationPolicy: Always` (the default), the controller checks the resource content against the digest in the
descriptor. Where it can, it checks against what the content is addressed by, without downloading it:

| Access | Verified against | Downloads the content |
| --- | --- | --- |
| `localBlob`, `relativeOciReference` | the digest the OCI repository or CTF archive stores it under | only for an OCI layout stored as one blob |
| `OCIImage`, `OCIImageLayer` | the resolved manifest or layer descriptor | no |
| `Helm` | the OCI manifest, or the digest in the Helm repository index | only if the index lists no digest |
| `wget` | a checksum the server advertises | if the server advertises none |
| `Git`, `GitHub`, `s3` | the content | on every reconcile |

The accesses in the last row are not optimized yet: their content is downloaded and hashed on every reconciliation,
which costs time and bandwidth for large repositories or objects. If a downstream step verifies the content anyway, for
example Flux fetching a pinned commit, set `verificationPolicy: Never` for such resources. A resource whose access type
the controller cannot verify at all fails unless verification is set to `Never`.

[API reference]({{< relref "/docs/reference/kubernetes-api/resource.md" >}})

### Deployer

A `Deployer` is a cluster-scoped object that watches a `Resource` and, once it is `Ready`, downloads the resource blob and applies the contained Kubernetes manifests to the cluster using server-side apply. It manages the full lifecycle of what it deploys: *creating* resources on first apply, *updating* them when the component version changes, and *pruning* resources that are no longer part of the manifest set.

A `NamespacedDeployer` does the same, but applies with the permissions of a service account in its namespace instead
of the controller's. Use it: the cluster-scoped `Deployer` is discouraged because of its cluster-wide permissions.

See [Kubernetes Deployer]({{< relref "kubernetes-deployer.md" >}}) for a full description of its apply semantics, drift detection, and caching behavior.

[API reference]({{< relref "/docs/reference/kubernetes-api/deployer.md" >}})

## Replication

A `Replication` references a `Component` for its source and a `Repository` for its target. It watches the source
`Component`'s status and, whenever the resolved version changes, transfers that version, together with the full
graph of components it references (if recursion is enabled), into the target repository. It is the controller
equivalent of `ocm transfer`, and fits delivery pipelines, promotion between environments, and backup or air-gap
scenarios where a management cluster mirrors content into a downstream registry.

```mermaid
flowchart LR
    classDef crd fill:#e8f4fd,stroke:#2c7be5,color:#1a1a2e
    classDef ext fill:#f5f5f5,stroke:#888,color:#1a1a2e

    Source["Repository\n(source)"]
    Component["Component"]
    Target["Repository\n(target)"]
    Replication["Replication"]

    Source -->|referenced by| Component
    Component -->|source version| Replication
    Target -->|target| Replication
    Replication -->|transfers to| TargetReg[("Target OCM\nrepository")]

    class Source,Component,Target,Replication crd
    class TargetReg ext
```

A few more things about replication:

- The transferred version is the one recorded in the source `Component`'s *status*, meaning a version that has already been successfully reconciled (and verified, if verification is configured). It does not re-evaluate the `Component`'s semver constraint itself.
- A successful transfer records the source digest in `status.lastTransferredDigest`. A reconciliation observing the same digest is a no-op, so re-applying or requeueing does not re-transfer unchanged content.
- First, it walks the component's reference graph to resolve every referenced descriptor. Then, it executes the transfer, reporting `TransferInProgress` until completion. Per-transformation failures are recorded in `status.lastFailedTransferEvents` and cleared on the next success.
- Recursion depth, copy mode, upload type, and the credentials for the target registry are supplied as OCM configuration referenced from `spec.ocmConfig` (a `Secret` or a `ConfigMap` object carrying a `transfer.config.ocm.software` entry). See [Replicate Component Versions with the Controller]({{< relref "docs/guides/transfer/replicate-component-versions.md" >}}) for a concrete example.

[API reference]({{< relref "/docs/reference/kubernetes-api/replication.md" >}})

## Discovery

A `Discovery` publishes a filtered, optionally projected view of the transitive reference graph of a `Component`. It is a read-only, query-style resource: it downloads no artifacts, creates no external resources, and provides no signature-verification guarantees for the descriptors it filters.

See [Kubernetes Component Discovery]({{< relref "/docs/concepts/component-discovery.md" >}}) for a full description and its querying behaviour.

[API reference]({{< relref "/docs/reference/kubernetes-api/discovery.md" >}})

## Configuration Propagation

OCM configuration such as credentials and resolvers flows through the reconciliation chain. Each object can declare its own config references and inherit configs from its parent:

```yaml
spec:
  ocmConfig:
    - kind: Secret
      name: registry-credentials
      policy: Propagate
```

`Propagate` makes the config available to child objects in the chain. `DoNotPropagate` scopes it to that object only. Supported sources are Kubernetes `Secrets`, `ConfigMaps`, and `OCMConfiguration` objects.

Configuration is request-scoped and loaded and applied per reconciliation, so changing a referenced `Secret` or `ConfigMap` takes effect on the next reconcile without restarting the controller.

The controller accepts a fixed set of OCM configuration types and silently drops the rest:

| Type                              | Purpose                                                                                                                        |
|-----------------------------------|--------------------------------------------------------------------------------------------------------------------------------|
| `credentials.config.ocm.software` | registry credentials                                                                                                           |
| `ocm.config.ocm.software`         | resolvers (the deprecated `aliases` field is ignored)                                                                          |
| `resolvers.config.ocm.software`   | path-matcher resolvers                                                                                                         |
| `transfer.config.ocm.software`    | replication settings                                                                                                           |
| `http.config.ocm.software`        | HTTP client timeouts, retries, per-host overrides, and `insecureSkipVerify` for local registries with self-signed certificates |

`filesystem.config.ocm.software` and `oci.cache.config.ocm.software` are deliberately **not** accepted. The OCI cache
remote policy is set for the whole controller instead, see
[Caching]({{< relref "docs/reference/configuration/caching.md#remote-policy-in-the-controller" >}}).

{{<callout context="caution" title="Shared OCI cache" icon="outline/alert-triangle">}}
One OCI blob cache serves every namespace. With the default remote policy `IfNotPresent`, cached manifests and
component descriptors are returned without checking the registry first, so an object can read blobs that, potentially,
it doesn't have credentials for. Use `Always` when namespaces MUST NOT share registry access. With `Always`, the cache
will verify access, before serving a cached blob.
{{</callout>}}

## Configuration Access

The controller reads OCM configuration with its own identity, which can read every namespace. Two rules keep an
object from reading another team's credentials through the controller:

- **The object's own namespace is trusted.** An object reads the `Secrets`, `ConfigMaps` and OCM objects of its
  namespace without any RBAC, the same way a `Pod` mounts a `Secret` of its namespace.
- **Another namespace needs a grant.** Before it reads a reference into another namespace, the controller asks the
  API server whether the object's service account may `get` the referenced object.

Every namespaced kind (`Repository`, `Component`, `Resource`, `NamespacedDeployer`, `Discovery`, `Replication`) names
that service account in its spec. It sits in the object's own namespace:

```yaml
spec:
  serviceAccountName: my-team-reader
  ocmConfig:
    - kind: Secret
      name: registry-credentials
      namespace: shared-credentials
```

The check is a
[SubjectAccessReview](https://kubernetes.io/docs/reference/access-authn-authz/authorization/#checking-api-access).
It covers the object's own `ocmConfig` and everything it inherits through propagation. Therefore a `Component` that
inherits a `Secret` in another namespace from its `Repository` needs `get` on that `Secret` as well. If any review
fails, the object is not ready with reason `GetConfigurationFailed`.

- **No service account set:** nothing is reviewed. The object reads configuration from any namespace with the
  controller's permissions, as it did before service accounts existed. This fallback is deprecated. A future release
  reviews the `default` service account of the namespace instead, so set `spec.serviceAccountName` on every object
  that reads from another namespace, see
  [Grant Service Accounts Access to Cross-Namespace OCM Configuration]({{< relref "docs/changelog/migrate-to-service-account-config-access.md" >}}).
  Every pod that names no service account runs as `default`, so prefer a dedicated service account. To review
  `default` already now, turn on [strict mode](#strict-mode).
- **The access review doesn't change anything:** the controller never acts as the service account to read
  configuration. It only asks the API server "can this service account read this object?".
- **`NamespacedDeployer`:** its service account also applies and prunes, and needs `list` and `watch` on every kind it
  deploys, in its own namespace too, because the drift watches run with the controller's identity as well. Without
  `spec.serviceAccountName` it impersonates `default` and is reviewed as `default`, never as the controller.
- **`Deployer`:** it is cluster-scoped and has no service account, so its configuration is not reviewed.

Reviews run on every reconcile, but the controller does not watch RBAC. A new `Role` or `RoleBinding` takes effect on
the next retry, which backs off up to 5 minutes. Grant access before you create the object to avoid the wait.

### Strict Mode

As long as the fallback exists, an object without a service account still reads another namespace's configuration
through the controller. To close that now, set the Helm value `manager.configAccess.strict` to `true`, which starts
the controller with `--strict-config-access`. The controller then reviews an object without `spec.serviceAccountName`
as the `default` service account of its namespace, which a future release does for every installation.

An object that reads from another namespace without a grant is then not ready with reason `GetConfigurationFailed`.
[Migrate your objects]({{< relref "docs/changelog/migrate-to-service-account-config-access.md" >}}) before you turn
it on.

### Review the Same Namespace

Trusting the namespace means that whoever may create an OCM object in a namespace can make the controller use the
`Secrets` of that namespace. To review those references as well, set the Helm value
`manager.configAccess.reviewSameNamespace` to `true`, which starts the controller with
`--review-same-namespace-config`. The service account then needs `get` on the configuration in its own namespace too.
An object without a service account is not reviewed here either, unless [strict mode](#strict-mode) is on.

The review checks the service account, not the user who created the object. Whoever may create an OCM object in a
namespace can name any service account of that namespace in `spec.serviceAccountName`, and so use whatever that
account may `get`. The same holds for references into other namespaces.

## Additional Status Fields

The `Resource` object supports `additionalStatusFields`, a map of field names to [CEL](https://github.com/google/cel-spec) expressions evaluated against the resource descriptor:

```yaml
spec:
  additionalStatusFields:
    registry: "resource.access.toOCI().registry"
```

Results are stored under `status.additional.<fieldName>` and can be consumed by downstream tools like [Kro](https://kro.run/) to wire values between resources in a `ResourceGraphDefinition`.

## Installation

See [Install the OCM Controllers]({{< relref "setup-controller-environment.md#install-the-ocm-controllers" >}}) for a step-by-step guide including prerequisites and verification.

{{<callout context="caution" title="Deployer tools" icon="outline/alert-triangle">}}
While the OCM controllers technically can be used standalone, it requires kro and a deployer, e.g. Flux or Argo CD, to deploy
an OCM resource into a Kubernetes cluster. The OCM controllers deployment, however, does not contain kro or any
deployer. Please refer to the respective installation guides for these tools:

- [kro](https://kro.run/docs/getting-started/Installation/)
- [Flux](https://fluxcd.io/docs/installation/)
- [Argo CD](https://argo-cd.readthedocs.io/en/stable/operator-manual/installation/)
  {{</callout>}}

## Related Documentation

- [Concept: Kubernetes Deployer]({{< relref "kubernetes-deployer.md" >}}) - how the Deployer applies and manages resources
- [Getting Started: Setup Controller Environment]({{< relref "setup-controller-environment.md" >}}) - prerequisites for running the controllers
- [Guides: Configuring Credentials for OCM Controllers]({{< relref "docs/guides/deploy/configure-controller-credentials.md" >}}) - setting up access to private OCM repositories
- [Guides: Replicate Component Versions with the Controller]({{< relref "docs/guides/transfer/replicate-component-versions.md" >}}) - transferring component versions between repositories
- [Guides: Discover Component Graphs]({{< relref "docs/guides/deploy/discover-component-graphs.md" >}}) - publishing a filtered view of a Component's reference graph
