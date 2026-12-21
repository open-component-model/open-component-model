---
title: "Run the OCM Controllers in Production"
description: "Install the OCM controllers with production settings for availability, memory and monitoring, and find the setting to change when a symptom shows up."
weight: 80
toc: true
---

## Goal

To run the OCM controller reliably in a high density environment and give enough metrics and reporting so users know
what is happening and provide tuning guides for improved performance under high load.

## You'll end up with

- Two controller replicas with leader election
- A memory limit with a matching `GOMEMLIMIT`
- Controller metrics in Prometheus
- A table that explain which metric reports on which symptom

**Estimated time:** ~15 minutes

## Prerequisites

- A Kubernetes cluster and [Helm](https://helm.sh/docs/intro/install/)
- The [Prometheus Operator](https://prometheus-operator.dev/) in the cluster, if the chart should create the `ServiceMonitor`
- Familiarity with the [OCM controllers]({{< relref "docs/concepts/ocm-controllers.md" >}}) and the objects they reconcile

The values in this guide work for a new installation and for an existing release.

## Install with production values

Save the following as `production-values.yaml`. We'll explain the values below.

```yaml
manager:
  replicas: 2
  affinity:
    podAntiAffinity:
      preferredDuringSchedulingIgnoredDuringExecution:
        - weight: 100
          podAffinityTerm:
            topologyKey: kubernetes.io/hostname
            labelSelector:
              matchLabels:
                control-plane: controller-manager
                app.kubernetes.io/instance: ocm-k8s-toolkit # your release name
  resources:
    limits:
      memory: 512Mi
  env:
    - name: GOMEMLIMIT
      value: 460MiB # 90% of the memory limit
  metricsServer:
    bindAddress: ":8443"
    secure: true
prometheus:
  enable: true
```

Install the chart, or upgrade your release, with these values:

```bash
helm upgrade --install ocm-k8s-toolkit "oci://ghcr.io/open-component-model/kubernetes/controller/chart" \
  --namespace ocm-k8s-toolkit-system \
  --create-namespace \
  -f production-values.yaml
```

On an existing release, add the values you already set to the same file. `helm upgrade` does not keep them when you
pass new values.

### Two replicas on different nodes

Only one replica reconciles at a time. The other one waits and takes over when the leader stops renewing its lease,
which takes about 15 seconds. A second replica therefore shortens an outage, but it does not make reconciliation
faster.

`manager.affinity` is empty by default, so both replicas can run on the same node. To make sure the two replicas
aren't running on the same node, we add an anti-affinity rule.

### Memory limit and GOMEMLIMIT

The Go runtime does not know the memory limit of its container. Without `GOMEMLIMIT` the heap can grow past the limit
before the garbage collector runs, and Kubernetes kills the pod with OOMKill error. With `GOMEMLIMIT` the runtime
collects more often as it gets close to that value, giving the controller a change at catching up and not getting killed.

Set `GOMEMLIMIT` to about 90% of `manager.resources.limits.memory`, and change it if the other one changes. The
[Go GC guide](https://go.dev/doc/gc-guide#Suggested_uses) recommends 5-10% of headroom for memory the runtime does not account for.

`GOMEMLIMIT` does not reduce what the controller needs! If the working set stays close to the limit, raise the limit.

For orientation: in our [performance benchmark](https://github.com/open-component-model/open-component-model/tree/main/bindings/go/kubernetes/controller/test/performance), a controller with these values rolled out and then updated 1000
Components, 1000 Resources and 1000 NamespacedDeployers with a peak working set of 252 MiB. With 2000 of each the peak
was 430 MiB, which leaves little room below the 512Mi limit. These are data points, not a sizing rule. Watch the
working set of your own workload.

### Metrics

Metrics are off by default. `manager.metricsServer.bindAddress` turns them on, and `secure: true` serves them over TLS
with a certificate the controller generates at startup. With `prometheus.enable: true` the chart creates a `Service`
and a `ServiceMonitor` for the metrics port. Without the Prometheus Operator, leave `prometheus.enable` off and scrape
port `8443` of the controller pods yourself.

{{< callout context="caution" title="The metrics endpoint has no authentication" icon="outline/alert-triangle" >}}
Everyone who can reach the controller pod on the metrics port can read the metrics. The chart's
`manager.networkPolicy` admits that port from every source, and extra rules in `manager.networkPolicy.ingress` cannot
narrow it. To restrict access, leave the chart's policy off and apply a `NetworkPolicy` of your own.
{{< /callout >}}

### Logging

The chart logs JSON at level `info`, which log aggregators can parse. Keep it. To troubleshoot, set
`manager.logging.level` to `debug` and revert it afterwards: the level is a container argument, so the change restarts
the pods, and debug logging increases log volume and CPU usage.

## Verify the installation

1. Check that both replicas run, on different nodes:

   ```bash
   kubectl -n ocm-k8s-toolkit-system get pods -l control-plane=controller-manager -o wide
   ```

2. Check that one of them holds the leader lease. The output starts with the name of a running pod:

   ```bash
   kubectl -n ocm-k8s-toolkit-system get lease 56490b8c.ocm.software -o jsonpath='{.spec.holderIdentity}{"\n"}'
   ```

3. Check that `GOMEMLIMIT` is set:

   ```bash
   kubectl -n ocm-k8s-toolkit-system set env deployment/ocm-k8s-toolkit-controller-manager --list
   ```

4. Check that Prometheus scrapes the controller. The query `controller_runtime_max_concurrent_reconciles` returns one
   series per controller, with the number of workers of each.

## Find the setting for a symptom

In the metrics below, the `controller` label is one of `repository`, `component`, `resource`, `deployer`,
`namespaceddeployer`, `replication` and `discovery`.

The following table can be used to identify which value can alleviate what problems with regard to the controllers. 

| Symptom                                                                         | Check                                                                                                                          | Change                                                                                              |
|---------------------------------------------------------------------------------|--------------------------------------------------------------------------------------------------------------------------------|-----------------------------------------------------------------------------------------------------|
| The controller pod restarts with `OOMKilled`                                    | `container_memory_working_set_bytes` is close to the memory limit                                                              | Raise `manager.resources.limits.memory` and `GOMEMLIMIT` together                                   |
| Many new objects become `Ready` slowly while the controller is idle             | `workqueue_depth` is 0, and the number of `Ready` objects grows by about 10 per second                                         | Raise the [rate limiter](#rate-limiter) of that controller                                          |
| Objects wait in the queue                                                       | `workqueue_depth` stays above 0, and `controller_runtime_active_workers` equals `controller_runtime_max_concurrent_reconciles` | Raise the [concurrency](#concurrency) of that controller                                            |
| Reconciles are slow and the pod is at its CPU limit                             | `container_cpu_cfs_throttled_periods_total` grows                                                                              | Raise `manager.resources.limits.cpu`                                                                |
| The registry throttles the controller, for example with `429 Too Many Requests` | `controller_runtime_reconcile_errors_total` grows, and the controller log shows the registry errors                            | Raise `spec.interval` of your Repositories and Components, or lower the [concurrency](#concurrency) |
| A Deployer downloads a resource again that it deployed before                   | `cache_evict_total{name="deployer_download_cache"}` grows                                                                      | Raise `manager.cache.deployerDownloadSize`                                                          |
| A Deployer is not `Ready` with `exceeds maximum allowed size`                   | The `Ready` condition of the Deployer                                                                                          | Raise `manager.cache.deployerDownloadMaxResourceSize`                                               |

### Rate limiter

Every controller has a rate limiter in front of its queue. By default, it admits 100 objects at once and 10/s after that.
If you create 1000 Components at the same time, the last one is admitted about 90 seconds later, however idle the controller is.

Objects that wait for the rate limiter are not counted in `workqueue_depth`, so an empty queue does not mean that the
controller is done.

If you roll out many objects at once, for example with a GitOps tool, raise the limit of the kinds you create in bulk:

```yaml
manager:
  rateLimiter:
    component:
      qps: 100
      burst: 1000
```

The same limit applies to retries. With a higher value, many failing objects send more requests to the registry and to
the API server.

### Concurrency

Every controller has its own workers, 4 by default. A worker handles one object at a time.

| Value                             | What its workers do                                                                           |
|-----------------------------------|-----------------------------------------------------------------------------------------------|
| `manager.concurrency.repository`  | Check that a repository is reachable, every `spec.interval`                                   |
| `manager.concurrency.component`   | Find the newest matching version, resolve it and verify its signatures, every `spec.interval` |
| `manager.concurrency.resource`    | Resolve a resource and verify its digest                                                      |
| `manager.concurrency.deployer`    | Download a resource, apply its manifests, and apply them again on drift                       |
| `manager.concurrency.replication` | Transfer a component version to another repository                                            |
| `manager.concurrency.discovery`   | Walk the reference graph of a Component                                                       |

`manager.concurrency.deployer` sets the workers of the Deployer and of the NamespacedDeployer controller, each.

Count your objects per kind to see which workers matter. A product that ships as one component version with 200
resources needs one Repository and one Component, but 200 Resources and 200 Deployers. Raising `resource` and
`deployer` helps there, raising `component` does not.

Resources with `Git`, `GitHub` or `s3` access are downloaded and hashed on every reconcile, see
[Resource]({{< relref "docs/concepts/ocm-controllers.md#resource" >}}). They keep a worker busy for longer.

More workers need more CPU. If the pod is already at its CPU limit, raise that first.

## Related documentation

- [Concept: OCM controllers]({{< relref "docs/concepts/ocm-controllers.md" >}})
- [Configure Controller Credentials]({{< relref "docs/guides/deploy/configure-controller-credentials.md" >}})
- [Configure Custom RBAC]({{< relref "docs/guides/deploy/configure-custom-rbac.md" >}})
- [Verify Component Signatures on Deployment]({{< relref "docs/guides/deploy/verify-component-signatures-on-deployment.md" >}})
- [Chart values](https://github.com/open-component-model/open-component-model/blob/main/bindings/go/kubernetes/controller/chart/README.md)
