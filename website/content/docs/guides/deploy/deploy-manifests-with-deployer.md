---
title: "Deploy Kubernetes Manifests with the OCM Deployer"
description: "Apply raw Kubernetes manifests to the cluster with the OCM Deployer alone, without kro, Helm, or any GitOps tool."
weight: 60
toc: true
aliases:
  - /docs/how-to/deploy-manifests-with-deployer/
---

This guide shows how to deploy raw Kubernetes manifests from an OCM component version using the OCM Controllers' built-in `NamespacedDeployer`. This approach requires only the OCM Controllers—no kro or Flux needed.

The `NamespacedDeployer` applies the manifests with the permissions of a service account, so you grant exactly the rights the deployment needs.

{{< callout context="tip" title="What you'll deploy" icon="outline/package" >}}
A Podinfo application (single pod) deployed directly from a Kubernetes Deployment manifest stored in an OCM component.
{{< /callout >}}

## Prerequisites

- [Controller environment]({{< relref "setup-controller-environment.md" >}}) with OCM Controllers installed
- [OCM CLI]({{< relref "ocm-cli-installation.md" >}}) installed
- Access to an OCI registry (e.g., [ghcr.io](https://docs.github.com/en/packages/learn-github-packages/introduction-to-github-packages))
- A GitHub account with a personal access token
- Any extra RBAC configured by following [Custom RBAC guide]({{< relref "docs/guides/deploy/configure-custom-rbac.md" >}})

## Environment Setup

Set environment variables for your GitHub username and OCM repository:

```bash
export GITHUB_USERNAME=<your-github-username>
export OCM_REPO=ghcr.io/$GITHUB_USERNAME/ocm-tutorial
```

## Create the Component Version

{{< steps >}}
{{< step >}}

### Create a working directory

```shell
mkdir /tmp/manifest-deploy && cd /tmp/manifest-deploy
```
{{< /step >}}

{{< step >}}

### Create the deployment manifest

Create a `deployment.yaml` file:

```yaml
apiVersion: apps/v1
kind: Deployment
metadata:
  name: podinfo
spec:
  minReadySeconds: 3
  revisionHistoryLimit: 5
  progressDeadlineSeconds: 60
  strategy:
    rollingUpdate:
      maxUnavailable: 0
    type: RollingUpdate
  selector:
    matchLabels:
      app: podinfo
  template:
    metadata:
      annotations:
        prometheus.io/scrape: "true"
        prometheus.io/port: "9797"
      labels:
        app: podinfo
    spec:
      containers:
      - name: podinfod
        image: ghcr.io/stefanprodan/podinfo:6.11.1
        imagePullPolicy: IfNotPresent
        ports:
        - name: http
          containerPort: 9898
          protocol: TCP
        - name: http-metrics
          containerPort: 9797
          protocol: TCP
        - name: grpc
          containerPort: 9999
          protocol: TCP
        command:
        - ./podinfo
        - --port=9898
        - --port-metrics=9797
        - --grpc-port=9999
        - --grpc-service-name=podinfo
        - --level=info
        - --random-delay=false
        - --random-error=false
        env:
        - name: PODINFO_UI_COLOR
          value: "#34577c"
        livenessProbe:
          exec:
            command:
            - podcli
            - check
            - http
            - localhost:9898/healthz
          initialDelaySeconds: 5
          timeoutSeconds: 5
        readinessProbe:
          exec:
            command:
            - podcli
            - check
            - http
            - localhost:9898/readyz
          initialDelaySeconds: 5
          timeoutSeconds: 5
        resources:
          limits:
            cpu: 2000m
            memory: 512Mi
          requests:
            cpu: 100m
            memory: 64Mi
        volumeMounts:
          - name: data
            mountPath: /data
      volumes:
        - name: data
          emptyDir: {}
```
{{< /step >}}

{{< step >}}

### Create the component constructor

Create a `component-constructor.yaml` file:

```yaml
components:
  - name: ocm.software/ocm-k8s-toolkit/simple
    provider:
      name: ocm.software
    version: "1.0.0"
    resources:
      - name: deployment-resource
        type: blob
        version: "1.0.0"
        input:
          type: File/v1
          path: ./deployment.yaml
```
{{< /step >}}

{{< step >}}

### Build and push

```shell
ocm add cv --repository $OCM_REPO
```

<details>
<summary>You should see this output</summary>

```text
COMPONENT                           │ VERSION │ PROVIDER
────────────────────────────────────┼─────────┼──────────────
ocm.software/ocm-k8s-toolkit/simple │ 1.0.0   │ ocm.software
```
</details>

{{< callout context="note" title="Private registries" icon="outline/lock" >}}
By default, packages in GitHub Container Registry are private. Either make your package public after upload, or [configure credentials]({{< relref "docs/guides/deploy/configure-controller-credentials.md" >}}) for the OCM controller resources before deploying.
{{< /callout >}}
{{< /step >}}

{{< step >}}

### Verify the upload

```shell
ocm get cv $OCM_REPO//ocm.software/ocm-k8s-toolkit/simple:1.0.0
```

<details>
<summary>You should see this output</summary>

```text
 NESTING  COMPONENT                            VERSION  PROVIDER      IDENTITY
          $OCM_REPO (OCIRepository)
    └─    ocm.software/ocm-k8s-toolkit/simple  1.0.0    ocm.software  name=ocm.software/ocm-k8s-toolkit/simple,version=1.0.0
```
</details>
{{< /step >}}
{{< /steps >}}

## Deploy with the OCM Controllers

{{< steps >}}
{{< step >}}

### Create the bootstrap resources

Create a `bootstrap.yaml` file with the controller resources:

```yaml
apiVersion: delivery.ocm.software/v1alpha1
kind: Repository
metadata:
  name: bootstrap-repository
spec:
  repositorySpec:
    baseUrl: $OCM_REPO
    type: OCIRegistry
  interval: 1m
---
apiVersion: delivery.ocm.software/v1alpha1
kind: Component
metadata:
  name: bootstrap-component
spec:
  component: ocm.software/ocm-k8s-toolkit/simple
  repositoryRef:
    name: bootstrap-repository
  semver: 1.0.0
  interval: 1m
---
apiVersion: delivery.ocm.software/v1alpha1
kind: Resource
metadata:
  name: bootstrap-deployment
  namespace: default
spec:
  componentRef:
    name: bootstrap-component
  resource:
    byReference:
      resource:
        name: deployment-resource
---
apiVersion: v1
kind: ServiceAccount
metadata:
  name: bootstrap-deployer
  namespace: default
---
apiVersion: rbac.authorization.k8s.io/v1
kind: Role
metadata:
  name: bootstrap-deployer
  namespace: default
rules:
  - apiGroups: ["apps"]
    resources: ["deployments"]
    verbs: ["get", "list", "watch", "create", "update", "patch", "delete"]
---
apiVersion: rbac.authorization.k8s.io/v1
kind: RoleBinding
metadata:
  name: bootstrap-deployer
  namespace: default
roleRef:
  apiGroup: rbac.authorization.k8s.io
  kind: Role
  name: bootstrap-deployer
subjects:
  - kind: ServiceAccount
    name: bootstrap-deployer
    namespace: default
---
apiVersion: delivery.ocm.software/v1alpha1
kind: NamespacedDeployer
metadata:
  name: bootstrap-deployer
  namespace: default
spec:
  resourceRef:
    name: bootstrap-deployment
  serviceAccountName: bootstrap-deployer
```

The resource chain works as follows:

- **Repository** — points to the OCM repository
- **Component** — references a specific component version
- **Resource** — selects the manifest resource from the component
- **ServiceAccount, Role, RoleBinding** — the permissions the `NamespacedDeployer` applies and prunes with
- **NamespacedDeployer** — downloads, verifies, and applies the manifest as the service account using server-side apply with ApplySets

{{< callout context="note" >}}
For details on how the deployers use ApplySets and service accounts, see [Kubernetes Deployer]({{< relref "/docs/concepts/kubernetes-deployer.md" >}}).
{{< /callout >}}
{{< /step >}}

{{< step >}}

### Substitute and apply

Replace the `$OCM_REPO` placeholder with your actual repository URL and apply:

{{< callout context="caution" title="RBAC required before you apply" icon="outline/alert-triangle" >}}
Please make sure that you updated your RBAC permissions before applying this command. Follow our [Configure Custom RBAC for Deployers]({{< relref "docs/guides/deploy/configure-custom-rbac.md" >}}) guide to know how to do that.
{{< /callout >}}

```shell
envsubst < bootstrap.yaml > deployment-subst.yaml
kubectl apply -f deployment-subst.yaml
```
{{< /step >}}

{{< step >}}

### Verify the deployment

Check the controller resources:

```shell
kubectl get resource,namespaceddeployer,component,repository
```

<details>
<summary>You should see this output</summary>

```text
NAME                                                  COMPONENT REF         RESOURCE              VERSION   READY   AGE   STATUS
resource.delivery.ocm.software/bootstrap-deployment   bootstrap-component   deployment-resource   1.0.0     True    20s   Applied version 1.0.0

NAME                                                          RESOURCE REF           READY   AGE   STATUS
namespaceddeployer.delivery.ocm.software/bootstrap-deployer   bootstrap-deployment   True    20s   Applied ocm.software/ocm-k8s-toolkit/simple:1.0.0, resource deployment-resource

NAME                                                  COMPONENT                             VERSION   READY   AGE   STATUS
component.delivery.ocm.software/bootstrap-component   ocm.software/ocm-k8s-toolkit/simple   1.0.0     True    20s   Applied version 1.0.0

NAME                                                    TYPE          READY   AGE   STATUS
repository.delivery.ocm.software/bootstrap-repository   OCIRegistry   True    20s   Successfully reconciled OCM repository
```
</details>

Check the deployed pod:

```shell
kubectl get pods -l app=podinfo
```

<details>
<summary>You should see this output</summary>

```text
NAME                       READY   STATUS    RESTARTS   AGE
podinfo-86b758c4bf-c44qk   1/1     Running   0          109s
```
</details>
{{< /step >}}
{{< /steps >}}

## Troubleshooting

### Authentication Errors

If you see `401: unauthorized` errors, your registry package is private. Either:

- Make the package public in GitHub Package settings
- [Configure credentials]({{< relref "docs/guides/deploy/configure-controller-credentials.md" >}}) for the controller resources

### Resource Not Reconciling

If resources stay in a pending state, check controller logs:

```shell
kubectl logs -n ocm-k8s-toolkit-system deployment/ocm-k8s-toolkit-controller-manager
```

## Cleanup

Delete the controller resources to remove all tracked objects:

```shell
kubectl delete -f deployment-subst.yaml
```

The `NamespacedDeployer` uses ApplySets, so deleting the resources automatically cleans up the deployed manifest:

```shell
kubectl get pods -l app=podinfo
# No resources found in default namespace.
```

## Next Steps

- [Guides: Deploy Helm Charts with Bootstrap]({{< relref "/docs/guides/deploy/deploy-helm-chart-with-kro-and-gitops.md" >}}) - Advanced deployment with kro and Flux orchestration
- [Guides: Configure Credentials for Controllers]({{< relref "docs/guides/deploy/configure-controller-credentials.md" >}}) - Set up private registry access
- [Guides: Custom RBAC]({{< relref "docs/guides/deploy/configure-custom-rbac.md" >}}) - Configure permissions for Deployer
