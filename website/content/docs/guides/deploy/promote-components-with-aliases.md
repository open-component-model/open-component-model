---
title: "Promote Components via Aliases in OCM Controllers"
description: "Track mutable OCI component version aliases such as dev or prod in the OCM Component controller, with downgrade protection and promotion workflows."
weight: 26
toc: true
---

## Goal

Track a mutable OCI alias tag (such as `dev`, `staging`, or `prod`) with a Kubernetes `Component` resource so promoting a new version moves the alias in the OCI registry instead of editing version constraints in Git, while downstream controllers continue to pin to the concrete resolved version.

## Prerequisites

- [Controller environment]({{< relref "setup-controller-environment.md" >}}) running in your cluster
- A component published to an OCI registry (replace `ghcr.io/my-org/ocm` and `ocm.software/my-component` below with your own registry and component)
- OCI tagging access to the registry (for example via [`oras`](https://oras.land/) or the Go `oci.Repository.AddComponentVersionAlias` API — the `ocm` CLI does not yet provide a dedicated alias subcommand)

## Tag a component version with an alias

An alias is an additional mutable OCI tag pointing to the same manifest as an existing concrete component version under `<baseUrl>/component-descriptors/<component>`.

{{< tabs "alias-creation" >}}
{{< tab "oras CLI" >}}

```bash
oras tag \
  ghcr.io/my-org/ocm/component-descriptors/ocm.software/my-component:1.0.0 \
  prod
```

{{< /tab >}}
{{< tab "Go API" >}}

```go
err := ociRepo.AddComponentVersionAlias(ctx, "ocm.software/my-component", "1.0.0", "prod")
```

{{< /tab >}}
{{< /tabs >}}

Keep the concrete version tag (`1.0.0`) intact alongside the alias tag. Downstream controllers (`Resource`, `Replication`, `Discovery`, `Deployer`) fetch the component using `status.component.version`, not the alias.

## Track the alias in a `Component`

Set `spec.version.alias` instead of `spec.version.constraint`:

```yaml
apiVersion: delivery.ocm.software/v1alpha1
kind: Repository
metadata:
  name: my-repo
  namespace: default
spec:
  repositorySpec:
    type: OCIRepository
    baseUrl: ghcr.io/my-org/ocm
  interval: 10m
---
apiVersion: delivery.ocm.software/v1alpha1
kind: Component
metadata:
  name: my-component
  namespace: default
spec:
  repositoryRef:
    name: my-repo
  component: ocm.software/my-component
  version:
    alias: prod
  interval: 5m
```

Verify the reconciled version and alias using `-o wide`:

```bash
kubectl get components -o wide
```

You should see `1.0.0` in the `VERSION` column and `prod` in the `ALIAS` column:

- `status.component.version` always records the **concrete** version from the component descriptor (`1.0.0`), never the alias string.
- `status.component.alias` records the alias (`prod`) that produced `status.component.version` (omitted when using `spec.version.constraint`).
- Unlike `spec.version.constraint`, alias resolution skips listing all repository versions and performs a single tag resolve plus descriptor fetch per interval.

## Promote to a newer version

Move the alias tag in the OCI registry to the new component version:

```bash
oras tag \
  ghcr.io/my-org/ocm/component-descriptors/ocm.software/my-component:2.0.0 \
  prod
```

The controller does not cache OCI tag references, so on the next `spec.interval` tick it resolves `prod` to `2.0.0`, updates `status.component.version` and `status.component.digest`, and triggers dependent `Resource`, `Replication`, and `Discovery` objects.

## Roll back to an older version

By default, `spec.downgradePolicy` is `Deny`. If `prod` is moved backward from `2.0.0` to `1.0.0`, the controller refuses the transition, marks the `Component` `Ready=False` (`CheckVersionFailed`), and leaves `status.component.version` at `2.0.0`.

To intentionally roll back via re-tagging, set `spec.downgradePolicy: Allow`:

```yaml
spec:
  downgradePolicy: Allow
  version:
    alias: prod
```

Once rolled back, consider switching `spec.downgradePolicy` back to `Deny` to restore rollback protection.

## Rules and compatibility with custom versioning

- `spec.version.alias` is mutually exclusive with `spec.version.constraint`, `spec.version.filter`, and the deprecated `spec.semver`/`spec.semverFilter` fields.
- An alias must be a valid OCI tag (`^[A-Za-z0-9_][A-Za-z0-9_.-]{0,127}$`, 1–128 characters) and must **not** be a valid version under the component's effective versioning schemes (for example `1.0.0` under `loose-semver` or `2024.03.15` under `calver-full`). Use `spec.version.constraint` to pin a concrete version.
- The resolved `desc.Component.Version` must be valid under the component's effective versioning schemes so downgrade comparisons are well-defined. Configure custom schemes through `ocmConfig` as described in [Configure Custom Versioning Schemes in OCM Controllers]({{< relref "configure-controller-versioning.md" >}}).

## Caveats and security considerations

- **Promotion state lives in the registry, not Git:** Moving an alias updates cluster state without a Git commit. If you require Git-audited promotions, pin concrete versions with `spec.version.constraint` instead.
- **OCI tags are not signed:** OCM component signatures cover the component descriptor, not the OCI tag pointing to it. Configure signature verification to protect descriptor integrity, and keep `spec.downgradePolicy: Deny` (the default) to guard against rollback attacks via re-tagging to an older validly-signed version. Note that `downgradePolicy: Deny` does not prevent freeze attacks (holding an alias on an old version) or protect the initial reconciliation before `status.component.version` is set, and setting `spec.downgradePolicy: Allow` disables rollback protection.
- **Keep concrete version tags alongside aliases:** Downstream controllers re-fetch by `status.component.version`. Removing the concrete version tag breaks downstream reconciliation even if the alias tag still exists.
- **`Replication` does not transfer aliases:** `Replication` transfers the concrete component version recorded in `status.component.version`, not alias tags.
- **Immutable tag registries:** Registries configured with immutable tags reject moving an existing alias tag to a new version.
- **OCI and CTF repositories only:** Non-OCI repository plugins that do not resolve alias tags surface missing references as `Ready=False` (`GetComponentVersionFailed`).
- **Path-matcher resolvers with `versionConstraint`:** Because an alias is not a version, path-matcher rules that specify `versionConstraint` are skipped during alias lookup; alias resolution uses the first matching resolver without `versionConstraint` or falls back to the `Repository` spec.
- **Controller downgrade note:** Before downgrading to a controller release that does not support `spec.version.alias`, switch `Component` objects back to `spec.version.constraint` (or `spec.semver`). Older controllers reject `spec.version` objects without `constraint`.

## Troubleshooting

### Symptom: `CheckVersionFailed` — `alias "..." is a valid version under the configured versioning schemes`

**Cause:** The configured alias name matches a version scheme in the component's effective versioning config (for example `1.0.0` under default `loose-semver`).

**Fix:** Use `spec.version.constraint` for concrete versions, or rename the alias to a non-version tag such as `prod`. If a custom versioning `ConfigMap` accidentally matched the alias, update the `ConfigMap` — the controller retries automatically.

### Symptom: `CheckVersionFailed` — `component version cannot be downgraded`

**Cause:** The alias moved to an older version while `spec.downgradePolicy` is `Deny`.

**Fix:** Either move the alias forward again in the registry or explicitly set `spec.downgradePolicy: Allow` on the `Component`.

### Symptom: `GetComponentVersionFailed` — component version not found

**Cause:** The alias tag does not exist yet in the repository, or the repository backend does not support alias tags.

**Fix:** Tag an existing component version with the alias in your OCI registry. The controller retries with backoff and becomes `Ready=True` once the alias exists.

## Related documentation

- [Guide: Configure Custom Versioning Schemes in OCM Controllers]({{< relref "configure-controller-versioning.md" >}})
- [Guide: Verify Component Signatures on Deployment]({{< relref "verify-component-signatures-on-deployment.md" >}})
- [Reference: Component API]({{< relref "docs/reference/kubernetes-api/component.md" >}})
