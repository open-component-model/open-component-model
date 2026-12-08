---
title: "Grant Service Accounts Access to Cross-Namespace OCM Configuration"
description: "Give the service accounts of OCM Controller objects read access to the Secrets, ConfigMaps and OCM objects their ocmConfig uses from other namespaces."
icon: "arrow-autofit-right"
weight: 85
toc: true
---

## Goal

Grant the service accounts of your OCM Controller objects read access to the `Secrets`, `ConfigMaps` and OCM objects
that their `ocmConfig` uses from another namespace.

{{< callout context="caution" title="Breaking change" icon="outline/alert-triangle" >}}
The controller used to read any `Secret`, `ConfigMap` or OCM object an `ocmConfig` referenced, in any namespace, with
its own permissions. It now reads a reference into another namespace only if the object's service account may `get`
it, see [Configuration Access]({{< relref "docs/concepts/ocm-controllers.md#configuration-access" >}}). That is the
service account in `spec.serviceAccountName`, or the `default` service account of the object's namespace if the
object names none.

An object that reads configuration from another namespace without such a grant is no longer ready after the upgrade
and reports `GetConfigurationFailed`.

A `NamespacedDeployer` is reviewed as the service account it impersonates. That service account now also needs `list`
and `watch` on every kind the `NamespacedDeployer` deploys: in the namespace it deploys to, or cluster-wide for a
cluster-scoped kind. Without them the `NamespacedDeployer` is no longer ready after the upgrade and reports
`ApplyFailed`, see [Configure Custom RBAC]({{< relref "docs/guides/deploy/configure-custom-rbac.md" >}}).

Configuration in the object's own namespace is not affected. If all your `ocmConfig` references stay within one
namespace and you run no `NamespacedDeployer`, you have nothing to do.
{{< /callout >}}

## You'll end up with

- A list of the objects that read configuration from another namespace
- A service account per namespace that may `get` that configuration
- Objects that keep reading that configuration after the upgrade

**Estimated time:** ~5 minutes per namespace

## Prerequisites

- [kubectl](https://kubernetes.io/docs/tasks/tools/#kubectl) with permission to create `Roles` and `RoleBindings`
- [jq](https://jqlang.org/)
- For the upgrade, the OCM Controllers chart of this release. It grants the controller `create` on
  `subjectaccessreviews` and installs the CRDs with `spec.serviceAccountName`.

The examples use an object in namespace `my-team` that reads the `Secret` `registry-credentials` in namespace
`shared-credentials`.

## Steps

### Find the affected objects

Before you upgrade, list every object whose own or effective configuration points to another namespace:

```bash
kubectl get repositories,components,resources,namespaceddeployers,discoveries,replications -A -o json \
  | jq -r '.items[] | . as $o | (.spec.ocmConfig[]?, .status.effectiveOCMConfig[]?)
      | select((.namespace // "") as $ns | $ns != "" and $ns != $o.metadata.namespace)
      | "\($o.kind) \($o.metadata.namespace)/\($o.metadata.name) reads \(.kind) \(.namespace)/\(.name)"' \
  | sort -u
```

```text
Component my-team/my-component reads Secret shared-credentials/registry-credentials
```

No output means no object is affected. Inherited configuration counts as well. A `Component` that inherits the
`ocmConfig` of its `Repository` needs `get` on the `Repository`'s `Secret`.

### Create the service account

For an object without `spec.serviceAccountName` the controller reviews the `default` service account of the
namespace. Every pod in the namespace that names no service account runs as `default`, so create a dedicated one:

```bash
kubectl create serviceaccount ocm-reader -n my-team
```

A `NamespacedDeployer` keeps its existing service account. Grant that account `get` on the configuration it reads
from other namespaces.

### Grant read access

Bind a `Role` with `get` on exactly the referenced objects, in the namespace they live in:

```bash
kubectl create role ocm-config-reader -n shared-credentials \
  --verb=get --resource=secrets --resource-name=registry-credentials
kubectl create rolebinding ocm-config-reader -n shared-credentials \
  --role=ocm-config-reader --serviceaccount=my-team:ocm-reader
```

References to `Repository`, `Component` or `Resource` objects need `get` on `repositories.delivery.ocm.software`,
`components.delivery.ocm.software` or `resources.delivery.ocm.software`.

A `NamespacedDeployer`'s service account also needs `list` and `watch` on every kind it deploys, see
[Configure Custom RBAC]({{< relref "docs/guides/deploy/configure-custom-rbac.md" >}}).

### Verify

```bash
kubectl auth can-i get secret/registry-credentials -n shared-credentials \
  --as=system:serviceaccount:my-team:ocm-reader
```

You should see: `yes`.

### Upgrade and set the service account

Upgrade the OCM Controllers, then set the service account on every listed object, except `NamespacedDeployer`
objects:

```yaml
spec:
  serviceAccountName: ocm-reader
```

Between the upgrade and this step a listed object is reviewed as `default`. It is not ready with reason
`GetConfigurationFailed`, and its condition message names the service account and every object it may not read:

```text
secrets "registry-credentials" is forbidden: service account my-team/default may not get it in namespace shared-credentials
```

Nothing is removed in that time. Objects that a deployer already applied stay, and updates wait until the object is
ready again.

To avoid the gap, also bind the `Role` to the `default` service account before you upgrade. Every pod that runs as
`default` in the namespace can then read the referenced objects too, so delete that binding once the object names its
own service account:

```bash
kubectl create rolebinding ocm-config-reader-default -n shared-credentials \
  --role=ocm-config-reader --serviceaccount=my-team:default
```

The controller does not watch RBAC. An object that was not ready becomes ready on its next retry, at most 5 minutes
later.

## Troubleshooting

### Symptom: `failed to get service account`

**Cause:** The object reads configuration from another namespace, and `spec.serviceAccountName` names a service
account that does not exist in the object's namespace.

**Fix:** Create the service account or fix the name.

### Symptom: an object reports `service account my-team/default may not get it`

**Cause:** The object names no service account, so the controller reviews the `default` service account of its
namespace.

**Fix:** Set `spec.serviceAccountName` to a service account with a grant on the referenced object.

### Symptom: the `Deployer` still reads configuration from other namespaces

**Cause:** The cluster-scoped `Deployer` has no service account, so its configuration is not checked.

**Fix:** [Migrate it to a `NamespacedDeployer`]({{< relref "migrate-to-namespaced-deployer.md" >}}).

## Related documentation

- [Concept: OCM Controllers]({{< relref "docs/concepts/ocm-controllers.md" >}})
- [Guides: Configure Controller Credentials]({{< relref "docs/guides/deploy/configure-controller-credentials.md" >}})
- [Guides: Configure Custom RBAC]({{< relref "docs/guides/deploy/configure-custom-rbac.md" >}})
