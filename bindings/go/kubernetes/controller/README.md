# OCM Kubernetes Controller Toolkit

> [!CAUTION]
> This project is in early development and not yet ready for production use.

The OCM Kubernetes Controller Toolkit

- supports the deployment of an OCM component and its resources, like Helm charts or other manifests,
into a Kubernetes cluster with the help of kro and a deployer, e.g. FluxCD or ArgoCD.
- provides a controller to transfer OCM components.

## What should I know before I start?

You should be familiar with the following concepts:

- [Open Component Model](https://ocm.software/)
- [Kubernetes](https://kubernetes.io/) ecosystem
- [kro](https://kro.run)
- Kubernetes resource deployers such as [FluxCD](https://fluxcd.io/) or [ArgoCD](https://argo-cd.readthedocs.io/).
- [Task](https://taskfile.dev/)

## Concept

> [!NOTE]
> The following section provides a high-level overview of the OCM Kubernetes Controller Toolkit and its components
> regarding the deployment of an OCM resource in a very basic scenario.

The primary purpose of OCM Kubernetes Controller Toolkit is simple: Deploy an OCM resource from an OCM component
version into a Kubernetes cluster.

The diagram below provides an overview of the architecture of the OCM Kubernetes Controller Toolkit.

![Architecture of OCM Kubernetes Controller Toolkit](./docs/assets/controller-tam.svg)

## Installation

Take a look at our [installation guide](https://ocm.software/docs/getting-started/set-up-controller-environments/#install-the-ocm-controllers) to get started.

> [!IMPORTANT]
> While the OCM Kubernetes Controller Toolkit technically can be used standalone, it requires kro and a deployer,
> e.g. FluxCD or ArgoCD, to deploy an OCM resource into a Kubernetes cluster. The OCM Kubernetes Controller Toolkit
> deployment, however, does not contain kro or any deployer. Please refer to the respective installation guides
> for these tools:
>
> - [kro](https://kro.run/docs/getting-started/Installation/)
> - [FluxCD](https://fluxcd.io/docs/installation/)
> - [ArgoCD](https://argo-cd.readthedocs.io/en/stable/getting_started/)

## Getting Started

- [Setup your (test) environment with kind, kro, FluxCD, and ArgoCD](https://ocm.software/docs/getting-started/set-up-controller-environments/)
- [Deploying a Helm chart using a `ResourceGraphDefinition` with FluxCD](https://ocm.software/docs/getting-started/deploy-helm-charts/)
- [Deploying a Helm chart using a `ResourceGraphDefinition` inside the OCM component version (bootstrap) with FluxCD](https://ocm.software/docs/tutorials/deploy-helm-charts-with-bootstrap-setup/)
- [Configuring credentials for OCM Kubernetes Controller Toolkit resources to access private OCM repositories](https://ocm.software/docs/how-to/configure-credentials-for-ocm-controllers/)

## Deployers

The OCM Kubernetes Controller Toolkit is deployer-agnostic: the kro.run `ResourceGraphDefinition` (RGD) you write determines
which tool reconciles the final workload. **FluxCD**, **ArgoCD**, and **Crossplane** are supported and tested.

See the working examples under [`examples/`](./examples/) — each `rgd.yaml` contains both a FluxCD and an
ArgoCD deployer block side by side, and the `crossplane-composition.yaml`/`crossplane-instance.yaml` pair shows the
same deployment driven by a Crossplane Composition.


## Discovery

The `Discovery` controller resolves a component graph and puts the resulting component
descriptor into the `status` of the `Discovery` object. It selects a repository per component
identity, using the effective OCM configuration (including inherited config and credentials) and
following the same resolver precedence as the `ocm` CLI.

To read more about how the `Discovery` works and how it could be used to fetch available
versions of certain components, please read the [Discovery Controller Documentation](https://ocm.software/docs/how-to/discover-component-graphs).

## Development

### Running e2e tests

| Task | Description |
|---|---|
| `task test/e2e/setup/local` | Create `ocm-e2e` Kind cluster with kro, FluxCD, and ArgoCD installed |
| `task test/e2e/setup/teardown` | Delete the `ocm-e2e` cluster and its registry container |
| `task test/e2e` | Run e2e tests against the running cluster (4 parallel Ginkgo processes). Pass Ginkgo CLI flags after `--`, e.g. `task test/e2e -- --focus=helm-simple` |
| `task test/e2e/fresh` | Tear down + setup + run in one shot. Accepts the same ginkgo flags |

### Open Delivery Gear on kind

One command builds the images and brings up Open Delivery Gear (the scanning service of the
chart, `odg.enabled`) in a local kind cluster, then scans a demo component. Run the tasks from
the repository root; they need Docker with buildx, kind, kubectl and Helm.

```bash
task bindings/go/kubernetes/controller:odg/kind/up
```

A first run takes about five minutes on a fast network: Trivy and Grype download their
vulnerability databases before they are ready. Without the buildx plugin, pass the path of a
standalone buildx binary as `BUILDX=<path>`. Running the task again updates what is there and
restarts only what runs an image that changed.

| What it starts | |
|---|---|
| kind cluster `ocm-odg` (context `kind-ocm-odg`) | from `hack/odg/kind-cluster.yaml` |
| registry container `ocm-odg-registry` | `localhost:5557` on the host, `ocm-odg-registry:5000` in the cluster |
| the OpenReports CRDs and [reports-server](https://github.com/kyverno/reports-server) in namespace `reports-server` | `hack/odg/reports-server.sh` with `REPORTS_SERVER_VERSION` of the root `.env`: what serves the reports the controller publishes (`openreports.io`), with a PostgreSQL of its own on a volume of the cluster, so that none of them is stored in etcd |
| a development PostgreSQL | `hack/odg/postgres.yaml`; its data is gone with its pod |
| the chart with `hack/odg/values.yaml` | controller manager, the service and its dispatcher, the Trivy, Grype and licence scanners, and `ci-sarif`: the name of a tool that pushes its findings and is never asked (no pod); authentication off |
| the demo | component `ocm.software/odg/demo:1.0.0` (one image) in the registry, a `Repository`, `Component` and `ScanPolicy` named `odg-demo` in namespace `default` (`hack/odg/demo.yaml`), and a SARIF log with two results about the image (`hack/odg/demo.sarif`), pushed as `ci-sarif` |

The task ends when the `ScanPolicy` is ready, that is, scanned by every scanner, its
findings are published and the report names the two pushed results as well; it then lists
the reports.

| Task or command | |
|---|---|
| `task bindings/go/kubernetes/controller:odg/kind/port-forward` | The dashboard at <http://localhost:8082>, the API below `/api/v2`. Start it again after every `up` or `install` that replaces the service pod (below) |
| `kubectl --context kind-ocm-odg get scanpolicy,reports -A` | The policies and the OpenReports `Report` objects with their findings, one or more per scanned resource (`-o wide` names the `Component` a report is about; `-l reports.delivery.ocm.software/policy=odg-demo` selects those of one policy) |
| `kubectl --context kind-ocm-odg get clusterreport odg-scanners -o yaml` | The scanners of the service: `pass` while a scanner answers, `fail` with the reason while it does not (`skip` for one that only pushes its reports and is never asked). The scan queue and long-running work are in the dashboard and the API |
| `kubectl --context kind-ocm-odg apply -f bindings/go/kubernetes/controller/hack/odg/demo-second-tenant.yaml` | A second tenant: the same component, selected by a `ScanPolicy` of namespace `team-b`. The image is not scanned again; the tenant gets its own report and assessments |
| `task bindings/go/kubernetes/controller:odg/kind/install AUTH=true` | Turn authentication on (below); without `AUTH` the task turns it off again. It builds nothing, and puts the triage policy of the values in force when that is another one than before |
| `task bindings/go/kubernetes/controller:odg/kind/up CLAMAV=true` | Also build, load and enable the ClamAV scanner (below) |
| `task bindings/go/kubernetes/controller:odg/kind/install FETCH=true` | Let the Trivy scanner fetch images by reference (below); without `FETCH` the task sends it the content again |
| `task bindings/go/kubernetes/controller:odg/kind/down` | Delete the cluster and the registry container |

**The port-forward.** `kubectl port-forward` binds to the pod that runs when it starts. When
that pod is replaced (an `up` that built a new service image, every `install` that changes
the configuration, such as `AUTH=true`), the process does not end: it keeps listening on
the port and answers nothing, so that the dashboard stays empty and `curl` gets no reply.
Stop it and start it again. The dashboard works on port 8082 only: the page calls the API
at the address the service is configured with (`odg.config.server.baseURL` in
`hack/odg/values.yaml`, `http://localhost:8082`), whichever port it was loaded from. The
API alone can be forwarded to any port:
`kubectl --context kind-ocm-odg -n ocm-k8s-toolkit-system port-forward svc/ocm-k8s-toolkit-odg 18082:80`.

**Pushed findings.** A tool the service never asks, such as a check of a pipeline, pushes
what it found about an image as a SARIF log, under the name of a scanner entry without
endpoint in the scan configuration of the service (`odg.scan.scanners` in
`hack/odg/values.yaml`). The demo does that once with `hack/odg/push-sarif.sh`; by hand,
with the port-forward running:

```bash
digest="$(curl -s 'localhost:8082/api/v2/resources?policy_id=kind.default.odg-demo' | jq -r '.resources[0].resource.digest')"
curl -X POST -H 'Content-Type: application/sarif+json' \
  --data-binary @bindings/go/kubernetes/controller/hack/odg/demo.sarif \
  "localhost:8082/api/v2/scan-reports/sarif?scanner=ci-sarif&digest=${digest}"
```

The results are findings of the type `finding/sarif` of the image, with `ci-sarif` as their
source: every tenant that uses the image has them in its report, the dashboard shows a chip
for them on the resource and lists `ci-sarif` as "Push only", and the `ClusterReport`
`odg-scanners` has a `skip` for it. A log that is pushed again changes nothing; one without
a result that was pushed before resolves that finding. With `AUTH=true` the push needs the
role `scanner` or `admin` for every tenant that uses the image: the script presents a token
of `odg-admin` (below).

**Restarts and reports that are gone.** The reports outlive a restart of every pod and of
the node (`docker stop ocm-odg-control-plane`, then `docker start`): the PostgreSQL of
reports-server keeps its data on a volume (`postgresql.primary.persistence` in
`hack/odg/reports-server-values.yaml`). That is on purpose. With persistence off, the
PostgreSQL chart that reports-server 0.1.7 bundles mounts no volume at its data directory,
not even the `emptyDir` it declares, and every restart of the PostgreSQL container leaves an
empty database: no report and no table either. reports-server creates its tables only when
it starts, so that after a restart of PostgreSQL alone every request for a report fails
(`relation "reports" does not exist` in its log) until reports-server is restarted as well.

When reports are gone all the same, the controller manager publishes them again, without a
change of a finding: with its first reconciliations when it starts, with the first poll
(30 seconds) after the cluster answers for the reports again or serves an emptied store, and
within 10 minutes and one poll for a single report somebody deleted. From the moment the
manager finds reports missing until they are written again, the `ScanPolicy` says
`ReportsPublished` `Unknown`, reason `Unverified`, instead of `Published`. Try it with
`kubectl --context kind-ocm-odg -n default delete report odg-demo-1-0`.

A cluster that was created before the volume was added keeps a StatefulSet without one,
which Helm cannot change in place. Delete it once, install again, and restart
reports-server so that it creates its tables in the new database; the reports are published
into it with the next poll:

```bash
kubectl --context kind-ocm-odg -n reports-server delete statefulset reports-server-postgresql
task bindings/go/kubernetes/controller:odg/kind/reports-server
kubectl --context kind-ocm-odg -n reports-server rollout restart deployment reports-server
```

**Policy Reporter.** [Policy Reporter](https://github.com/kyverno/policy-reporter) reads the
reports without configuration: every result carries the property `resultID`, which Policy
Reporter takes as the id of the result, so that results that read alike (a vulnerability
that Trivy and Grype report for the same package, the same finding in the reports of two
tenants) stay results of their own. Checked with Policy Reporter 3.11.2: its REST API
lists 482 results for each of the two tenants of the demo.

```bash
helm upgrade --install policy-reporter policy-reporter --repo https://kyverno.github.io/policy-reporter \
  --kube-context kind-ocm-odg --namespace policy-reporter --create-namespace \
  --set rest.enabled=true --set metrics.enabled=true
```

**Metrics.** Every process serves `/metrics` on its own port. The counter of executed scans,
`ocm_system_ocm_k8s_toolkit_scans_total`, is counted where scans are run: by the dispatcher,
not by the service the port-forward above reaches.

```bash
kubectl --context kind-ocm-odg -n ocm-k8s-toolkit-system port-forward deploy/ocm-k8s-toolkit-odg-dispatcher 8083:8082 &
curl -s localhost:8083/metrics | grep scans_total
```

**ClamAV.** `CLAMAV=true` (on `odg/kind/up`, which builds and loads the image, or on
`odg/kind/install`) adds the ClamAV scanner and a triage configuration for the malware it
reports (`hack/odg/clamav.yaml`). It is off by default: every scan is one `clamscan` process
that holds the signatures in about 1 GiB of memory, and the scanner downloads them (about
120 MiB) before it is ready. In a cluster that is running already, the task first puts the
triage policy with the malware configuration in force; the scan policies that are there
are scanned by ClamAV once it has told the service what it reports (about half a minute),
at the latest when they are next resolved (their `interval`, 10 minutes in the demo). The
demo image has no malware: its report gains one `pass` for the scanner and no result.

**Fetch by reference.** `FETCH=true` (on `odg/kind/up` or `odg/kind/install`) adds
`hack/odg/values-fetch.yaml`: the Trivy scanner is made able to pull images itself, and its
entry in the scan configuration of the service is written out with `fetch: reference`. The
service then tells the scanner where an image is instead of sending it, wherever it finds
that possible; `hack/odg/fetch.yaml` is what the scanner is told about the registry of the
workflow (plain HTTP). It is off by default. Whether a scan was by reference is in its
details, with the reason when it was not:

```bash
curl -s 'localhost:8082/api/v2/scans?scanner=trivy' | jq '.scans[] | {id, kind, target, details}'
```

`"target": "reference"` with `"fetch": "reference"` says that the scanner fetched: with
`odg/kind/up FETCH=true` from the start that is so for the demo image, which Trivy then pulls
from its public registry without a credential. `"fetch": "content"` with
`"fetch_fallback": "digest: …"` says that the component version does not record the manifest
digest of the image, so that nothing says which image to fetch. An image that was scanned
before is not scanned again for the switch; one that is scanned for the first time is.

**Authentication.** With `AUTH=true` (on `odg/kind/up` or `odg/kind/install`) the chart is
installed with `hack/odg/values-auth.yaml` on top: the service authenticates every request, and
its identity provider is the cluster. The controller manager presents a service account token
of the audience `odg`, which the chart mounts into it;
`hack/odg/auth.yaml` holds what the service needs in the cluster, and its session key is
generated into a Secret when the task runs. A cluster issues tokens and has no login page, so
nobody can log in to the dashboard in this variant. Call the API with a token of that
audience (the service refuses a token that is meant for the kube-apiserver, which is what
`create token` makes without `--audience`):

```bash
token="$(kubectl --context kind-ocm-odg -n ocm-k8s-toolkit-system create token odg-admin --audience odg)"
curl -H "Authorization: Bearer ${token}" http://localhost:8082/api/v2/scan-policies
```

Installing without `AUTH` again turns authentication off and removes what the variant put
into the cluster beside the chart: the binding and the service account of
`hack/odg/auth.yaml`, and the Secret with the session key (the next `AUTH=true` makes a new
one).

What a cluster outside development needs for the same is in the
[chart README](chart/README.md#the-cluster-as-an-identity-provider).

## Contributing

Code contributions, feature requests, bug reports, and help requests are very welcome. Please refer to our
[Contributing Guide](https://github.com/open-component-model/.github/blob/main/CONTRIBUTING.md)
for more information on how to contribute to OCM.

OCM Kubernetes Controller Toolkit follows the
[Linux Foundation EU Code of Conduct](https://linuxfoundation.eu/policies/code-of-conduct)
