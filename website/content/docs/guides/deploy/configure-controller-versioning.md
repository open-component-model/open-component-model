---
title: "Configure Custom Versioning Schemes in OCM Controllers"
description: "Configure custom component versioning schemes such as CalVer in the OCM Component controller using ocmConfig and spec.version."
weight: 25
toc: true
---

## Goal

Reconcile OCM components that use non-semver version schemes (such as calendar versioning or build numbers) in the Kubernetes Component controller, and migrate existing `Component` manifests from `spec.semver` to `spec.version`.

## Prerequisites

- [Controller environment]({{< relref "setup-controller-environment.md" >}}) running in your cluster
- A component published with custom versions in an OCM repository (see [Configure a Versioning Scheme]({{< relref "docs/guides/pack/configure-versioning.md" >}}))

## Configure versioning via `ocmConfig`

The Component controller reuses the same `versioning.config.ocm.software/v1alpha1` configuration type as the OCM CLI. Store it in a `ConfigMap` under the `.ocmconfig` key and reference it from a `Repository` with `policy: Propagate` so every `Component` using that repository inherits the schemes, provided it does not specify its own `spec.ocmConfig`. A `Component` that sets its own `spec.ocmConfig` does not inherit the repository's configuration, so reference the versioning `ConfigMap` there as well (otherwise the controller falls back to `loose-semver` only).

```yaml
apiVersion: v1
kind: ConfigMap
metadata:
  name: calver-versioning
  namespace: default
data:
  .ocmconfig: |
    type: generic.config.ocm.software/v1
    configurations:
      - type: versioning.config.ocm.software/v1alpha1
        schemes:
          - builtin: calver-full
          - builtin: loose-semver
---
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
  ocmConfig:
    - kind: ConfigMap
      name: calver-versioning
      policy: Propagate
```

Once at least one scheme is listed, `loose-semver` is not added automatically. Include `- builtin: loose-semver` (usually last) if other components in the same repository still use semantic versions. See the [Versioning Configuration Reference]({{< relref "docs/reference/configuration/versioning.md" >}}) for the full built-in catalog and custom regex syntax.

## Select versions with `spec.version`

Use `spec.version.constraint` to specify a constraint in the configured scheme's grammar, and optionally `spec.version.filter` to pre-filter candidate versions with a regular expression:

```yaml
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
    constraint: ">=2024.03.15 <2024.10.01"
    filter: "^2024\\."
  interval: 10m
```

- An exact version valid under the configured schemes (for example `constraint: "2024.03.15"`) takes the fast path without listing all repository versions.
- Versions whose scheme cannot interpret `constraint` are excluded, so a semver constraint on a mixed-scheme repository will not select a CalVer version as long as the CalVer scheme is listed before `loose-semver`. Note that `ocm get cv --latest --constraint` uses listing semantics (retaining foreign-grammar versions), so the CLI can pick a different version than the controller on a mixed-scheme repository.
- An invalid versioning configuration (for example an unknown `builtin` or invalid regex) marks the `Repository` as `Ready=False` (`GetRepositoryFailed`) when configured there with `policy: Propagate`, causing dependent `Component` resources to report `GetResourceFailed`. When referenced directly from a `Component`'s own `spec.ocmConfig`, the `Component` reports `Ready=False` (`GetConfigurationFailed`) and retries until the `ConfigMap` is fixed.
- Version resolution and downgrade errors (`CheckVersionFailed`, such as a missing scheme or misordered scheme list in the `ConfigMap`) retry with backoff and recover automatically once the `ConfigMap` is fixed.

## Scheme ordering and live config changes

Scheme list order is part of version ordering: versions matching an earlier scheme sort ahead of versions matching a later scheme. Reordering schemes in a `ConfigMap` can therefore turn a version transition into an upgrade or a downgrade.

If you change the versioning configuration on a live `Component` so that its previously reconciled `status.component.version` is no longer valid under the new schemes:

- With `spec.downgradePolicy: Deny` (the default), the controller refuses to skip the downgrade check and reports `Ready=False` (`CheckVersionFailed`).
- To migrate a live `Component` to an incompatible scheme, either include the previous scheme **after** the new scheme in the `ConfigMap` during the transition (so the new scheme sorts ahead of the previous one) or temporarily set `spec.downgradePolicy: Allow`.
- Update `spec.version.constraint` to the new scheme's grammar in the same step (a constraint in the old scheme's grammar will not match versions of the new scheme).

## Migrating from `spec.semver` to `spec.version`

`spec.semver` and `spec.semverFilter` are deprecated in `v1alpha1` and will be removed in the next API version. Replace them with `spec.version.constraint` and `spec.version.filter`:

```yaml
# Before (deprecated)
spec:
  semver: ">=1.2.0"
  semverFilter: "^1\\.2\\..*"

# After
spec:
  version:
    constraint: ">=1.2.0"
    filter: "^1\\.2\\..*"
```

`spec.version` and `spec.semver` are mutually exclusive; setting both is rejected by the API server.

Upgrade and rollback notes:

- Existing `Component` objects with `spec.semver: ""` fail with `CheckVersionFailed` after upgrading and require a non-empty selector (they can still be deleted).
- Combining an exact `spec.semver` with a `spec.semverFilter` that does not match it (or an invalid filter regex) now fails with `CheckVersionFailed` instead of ignoring the filter.
- Before rolling back to a controller version that does not support `spec.version`, move selectors back to `spec.semver`. An older controller ignores `spec.version` and reads a migrated `Component` as `spec.semver: ""`, which it treats as selecting the latest version (and `spec.downgradePolicy: Deny` does not block upgrading to a newer version).

## Related documentation

- [Reference: Versioning Configuration]({{< relref "docs/reference/configuration/versioning.md" >}})
- [Reference: Component API]({{< relref "docs/reference/kubernetes-api/component.md" >}})
- [Guide: Configure a Versioning Scheme (CLI)]({{< relref "docs/guides/pack/configure-versioning.md" >}})
