# chart

![Version: 0.1.0](https://img.shields.io/badge/Version-0.1.0-informational?style=flat-square) ![Type: application](https://img.shields.io/badge/Type-application-informational?style=flat-square) ![AppVersion: 0.1.0](https://img.shields.io/badge/AppVersion-0.1.0-informational?style=flat-square)

A Helm chart for deploying the OCM Kubernetes Toolkit controller

**Homepage:** <https://ocm.software>

## Description

The OCM Kubernetes Toolkit controller manages OCM (Open Component Model) resources in Kubernetes clusters.
It provides controllers for:
- **Repository** - OCM repository references
- **Component** - OCM component version tracking
- **Resource** - OCM resource extraction
- **NamespacedDeployer** - Resource deployment with the permissions of a service account in its namespace
- **Deployer** - Resource deployment with the controller's permissions (deprecated, use NamespacedDeployer)

## Installation

```bash
helm install ocm-k8s-toolkit oci://ghcr.io/open-component-model/kubernetes/controller/chart \
  --namespace ocm-system \
  --create-namespace
```

## Upgrading

```bash
helm upgrade ocm-k8s-toolkit oci://ghcr.io/open-component-model/kubernetes/controller/chart \
  --namespace ocm-system
```

## Uninstallation

```bash
helm uninstall ocm-k8s-toolkit --namespace ocm-system
```

> **Note:** CRDs are kept by default when uninstalling. To remove them:
> ```bash
> kubectl delete crd components.delivery.ocm.software deployers.delivery.ocm.software namespaceddeployers.delivery.ocm.software repositories.delivery.ocm.software resources.delivery.ocm.software
> ```

## Open Delivery Gear

With `odg.enabled` the chart also deploys Open Delivery Gear, the service that scans what
OCM component versions deliver and keeps the findings and their triage:

| Workload | What it is |
|---|---|
| `<fullname>-odg` | The service: REST API, user interface, legacy routes and the scheduler |
| `<fullname>-odg-dispatcher` | The workers that take scan tasks from the queue, download content and send it to scanners |
| `<fullname>-odg-<name>-scanner` | One scanner service per enabled scanner (`trivy` by default; `grype`, `license`, `blackduck`, `bdba`, `clamav`, and those of `odg.scanners.extra`) |
| `<fullname>-odg-migrate` | A hook Job that migrates the database schema before an install or upgrade replaces pods |

The controller manager becomes a client of the service: `ScanPolicy` objects are mirrored
into it under the tenant `<odg.clusterID>/<namespace>`, and what the service finds comes
back into the cluster as OpenReports objects (see [Findings in the cluster](#findings-in-the-cluster-openreports)).

The chart deploys no database. Every process is configured by OCM configuration only, which
the chart renders into ConfigMaps from `odg.config`, `odg.scan`, `odg.triage`,
`odg.telemetry`, `odg.extraConfigurations` and `odg.scanners.*.config`. Nothing secret is a
value of the chart.

### What you provide

1. **A PostgreSQL database**, and `odg.config.database.host` and `.name`.
2. **A Secret with the credentials of the service**, named by `odg.ocmConfigSecretRef`. Its key
   (default `.ocmconfig`) is an OCM configuration file with a `credentials.config.ocm.software`
   entry. The database login is required; the rest depends on what you use:

   ```yaml
   type: generic.config.ocm.software/v1
   configurations:
     - type: credentials.config.ocm.software
       consumers:
         # the database login: the properties username and password
         - identity: {type: PostgreSQL/v1, hostname: odg-postgres.db.svc, port: "5432", path: odg}
           credentials:
             - type: Credentials/v1
               properties: {username: <user>, password: <password>}
         # a session key, for every name in odg.config.auth.sessionKeys (RSA, at least 2048 bits)
         - identity: {type: RSA/v1, algorithm: RSASSA-PKCS1-V1_5, signature: odg-session}
           credentials:
             - type: RSACredentials/v1
               privateKeyPEM: <PEM-encoded private key>
         # the client secret of an OIDC provider (none: the service is a public client with PKCE)
         - identity: {type: OIDCClient/v1, hostname: idp.example.org, clientID: odg}
           credentials:
             - type: Credentials/v1
               properties: {clientSecret: <client secret>}
         # credentials of the registries the scan policies read from, as for every OCM tool
   ```

   This Secret is for the service and the dispatcher only. The other processes have
   configurations of their own with nothing but their own entries: a process refuses a
   configuration that holds a credential type it does not know, such as the session key of
   the service.
3. **`odg.clusterID`**: one DNS label that names this cluster among the clusters of one service.
   It is part of every policy id and tenant of the cluster and must never change.
4. **`odg.config.server.baseURL`** and a way for users to reach the Service `<fullname>-odg`
   under it (an Ingress or a Gateway route of yours; the chart renders none). With
   authentication on it must be an `https://` URL: the service refuses to start otherwise, and
   so does the chart.
5. **Authentication** (`odg.config.auth`), unless you turn it off with `disabled: true` for
   development:
   - at least one OIDC provider under `oidc`, with role bindings (`reader`, `writer`, `admin`,
     `scanner`, each for the tenants its `tenants` patterns match);
   - at every provider the redirect URI `<baseURL>/auth/oidc/callback/<provider name>`;
   - `sessionKeys` when the service runs more than one replica, or sessions are to survive a
     restart.
6. **A role binding for the controller manager**, when authentication is on. It presents a
   service account token of the cluster, so the service-account issuer of the cluster is one
   of the providers, with `odg.clientAudience` (default `odg`) as its only entry in `audiences`
   (see [The cluster as an identity provider](#the-cluster-as-an-identity-provider) for what
   the service needs to verify it).

   | Client | Subject (`oidc-sub`) | Role | Tenants |
   |---|---|---|---|
   | Controller manager | `system:serviceaccount:<namespace>:<fullname>-controller-manager` | `writer` | `<clusterID>/.*` |
   | A scanner that pushes reports (none of this chart does) | its service account | `scanner` | `.*` |

   `values.yaml` shows a complete `odg.config` with these bindings, and the notes of an
   install print the subject and redirect URIs of the release.

   The token needs nothing from you. The token Kubernetes mounts into every pod is meant for
   the kube-apiserver, and a service that accepted it would hold tokens the kube-apiserver
   accepts. So with authentication on the chart mounts a second token into the controller
   manager: a projected service account token with the audience `odg.clientAudience`, at
   `/var/run/secrets/odg/token`, renewed by the kubelet. It also writes the credential that
   names the file, for the consumer identity
   `{type: ODG/v1, hostname: <fullname>-odg, port: "<odg.service.port>"}`, into the configuration of
   the manager. The chart refuses an audience that is the issuer of a provider, which is what a
   kube-apiserver accepts by default.

   With `odg.clientAudience: ""` the chart mounts and writes nothing, and the manager needs that
   credential, with `bearerToken` or `bearerTokenFile`, in a Secret named by
   `manager.ocmConfigSecretRef`. Do not set both: a client must find one credential for the
   service.
7. **For Black Duck** (`odg.scanners.blackduck.enabled`): `config.url` and a Secret, named by
   its `ocmConfigSecretRef`, with the credential `{type: BlackDuck/v1, scheme: https, hostname: <host of the URL>}`
   and the property `apiToken`.
8. **For BDBA** (`odg.scanners.bdba.enabled`): `config.url`, `config.group` and a Secret, named by
   its `ocmConfigSecretRef`, with the credential `{type: BDBA/v1, hostname: <host of the URL>}`
   and the property `apiToken`.

### The cluster as an identity provider

The entry of `odg.config.auth.oidc` for the service-account issuer of the cluster:

- `issuer`: the `iss` claim of the cluster's service account tokens, character for character.
  `kubectl get --raw /.well-known/openid-configuration` prints it (`issuer`) together with
  where the keys are (`jwks_uri`).
- `audiences`: `odg.clientAudience`, and nothing else. Never the audience of the
  kube-apiserver (the issuer, unless the kube-apiserver was started with `--api-audiences`):
  that is the audience of the token Kubernetes mounts into every pod of the cluster, and of
  `kubectl create token` without `--audience`. A person who calls the API with a service
  account asks for the audience: `kubectl create token <service account> --audience odg`.
- `clientID`: required, and without meaning here: nobody logs in through this provider. The
  discovery document of a cluster names no login endpoints, so the service lists the provider
  on no login page and accepts its tokens only. Users need a provider of their own.

The service reads `<issuer>/.well-known/openid-configuration` and the `jwks_uri` named there,
without credentials (its pods carry no service account token). What that takes depends on who
serves the two documents:

- **An issuer with a public URL** (what managed Kubernetes offerings configure) serves them to
  anybody, with a certificate of a public CA: the service needs the network path and nothing else.
- **The kube-apiserver itself** (the default of kubeadm and kind:
  `https://kubernetes.default.svc.cluster.local`) needs three things:
  1. Anonymous requests may read the two documents. Kubernetes lets only service accounts:

     ```yaml
     apiVersion: rbac.authorization.k8s.io/v1
     kind: ClusterRoleBinding
     metadata:
       name: odg-service-account-issuer-discovery
     roleRef:
       apiGroup: rbac.authorization.k8s.io
       kind: ClusterRole
       name: system:service-account-issuer-discovery
     subjects:
       - apiGroup: rbac.authorization.k8s.io
         kind: Group
         name: system:unauthenticated
     ```

     (The kube-apiserver must accept anonymous requests at all, which is its default.)
  2. The service trusts the cluster CA for that host, in `odg.extraConfigurations`:

     ```yaml
     odg:
       extraConfigurations:
         - type: http.config.ocm.software/v1alpha1
           hosts:
             "kubernetes.default.svc.cluster.local":
               rootCAsPEM: |
                 <the ca.crt of the ConfigMap kube-root-ca.crt>
     ```

     (`rootCAsPEMFile` names a file instead, for example a further key of the Secret of
     `odg.ocmConfigSecretRef`, which is mounted at `/etc/ocm-secret`.)
  3. The `jwks_uri` is a host the service reaches and trusts. By default the kube-apiserver
     names its own address there (`https://<address>:6443/openid/v1/jwks`), not its in-cluster
     name. Either start it with
     `--service-account-jwks-uri=https://kubernetes.default.svc.cluster.local/openid/v1/jwks`,
     or give that address a `hosts` entry with the same CA.

A service that cannot read the documents answers every token of the cluster with 503 and says
why in its log (`the identity provider cannot be reached`, with the cause); the manager logs
the 503 at every poll.

### Restricting what tenants may read

The service reads repositories with its own credentials, which may reach more than a tenant
is meant to see. `odg.config.tenants` is an allow-list per tenant:

```yaml
odg:
  config:
    tenants:
      - pattern: "prod-eu-1/team-a"          # a regular expression over tenant names
        repositories: [ghcr.io/acme, "*.pkg.dev/acme-prod", "registry.example.org:5000"]
```

A tenant no entry matches is not restricted. Creating a `ScanPolicy` is therefore a permission
to grant on purpose: it is in no built-in role (`rbacHelpers.enable` installs the
`scanpolicy-editor-role` to bind).

### Scanners and their capacity

A scanner admits `maxConcurrentScans` scans at once per replica and answers 429 beyond that; a
task that is answered 429 goes back to the queue for at least half a minute. The entry the
chart generates for a scanner therefore sets `concurrency` (scans in flight per dispatcher) to
`replicas x maxConcurrentScans / odg.dispatcher.replicas`. To scan more at once, raise the
replicas of the scanner (or its `config.maxConcurrentScans`, if its pods have the memory).

Trivy and Grype are ready only once their vulnerability databases are downloaded, which takes
minutes on a first start; `cache.persistence.enabled` keeps the databases across restarts.
The same holds for ClamAV and its signature database (about 120 MiB, seconds to download).

#### Malware scanning (ClamAV)

`odg.scanners.clamav.enabled` adds a scanner that runs ClamAV on the files of every layer of
every platform of an image, and on archives and files. A file that a later layer removes is
still scanned: it is shipped with the image. Things to know before turning it on:

- **Nothing is reported under the built-in triage policy.** The findings are of the type
  `finding/malware`, which the built-in policy does not configure. A scanner is asked only for
  the types the policy in force configures, unless a scan policy names it; what it finds then is
  stored and still not reported. Add the type to `odg.triage.findings` (the list replaces the
  built-in one as a whole, so repeat what is to stay) and activate the policy:

  ```yaml
  - type: finding/malware
    categorisations:
      - {id: false-positive, display_name: False-Positive, value: 0, rescoring: manual}
      - {id: scanner-limitation, display_name: Scanner-Limitation, value: 16, allowed_processing_time: 0}
      - {id: found, display_name: Found, value: 16, allowed_processing_time: 0, rescoring: manual}
  ```

  `found` is a file ClamAV has a signature for. `scanner-limitation` is a file that was not
  scanned to its end and is therefore not known to be clean: it exceeds one of the limits of
  `odg.scanners.clamav.config`, or it is a RAR archive.
- **RAR archives are not unpacked.** ClamAV unpacks them with a module under the UnRAR licence,
  which the image does not carry. Every RAR archive among the scanned files is reported as
  `scanner-limitation` and counted in the details of the scan (`rar_archives_not_unpacked`); a
  RAR archive inside of another archive is not seen.
- **Newer signatures start no scans.** A scan needs the content, so artifacts are scanned again
  once a week (`resyncInterval` of the generated entry) or at the `rescanInterval` of their
  policy, with the signatures of that moment; the details of a scan name them.
- **Memory.** Every scan is one `clamscan` process with the signatures in about 1 GiB of memory.
- **Network.** The pod downloads signatures from `database.clamav.net` unless
  `config.dbMirror` names a private mirror. It is not ready without signatures, nor with
  signatures older than `config.dbMaxAge` (a week).

#### Scanners that pull images themselves (fetch by reference)

By default the dispatcher downloads what is scanned and sends it to the scanner. Trivy and Grype
can instead be told where an image is and pull it themselves, by digest. Trivy then keeps what
it learned about a layer and does not pull a layer again that it has analysed: a new version
of an image that shares its base layers costs the changed layers only. It is off by default
and takes **two switches**, because two parties decide:

1. **The scanner must be able to.** `odg.scanners.trivy.fetch.enabled` (or `…grype…`) sets
   `fetch.enabled` in the configuration of the scanner, which then declares that it fetches. Its
   pods need a way out to the registries, which a scanner that is sent content never needs: a
   decision about the deployment.
2. **The service must be told to.** The entry of the scanner in `odg.scan.scanners` says
   `fetch: reference`. The chart never generates that; write the entry out:

   ```yaml
   odg:
     scanners:
       trivy:
         fetch:
           enabled: true
     scan:
       scanners:
         - name: trivy
           endpoint: http://<fullname>-odg-trivy-scanner:8080
           concurrency: 2   # replicas x maxConcurrentScans / odg.dispatcher.replicas
           timeout: 15m     # 30m for Grype
           fetch: reference
   ```

With one switch alone the scanner is sent content as before: a scanner that is told to fetch and
does not declare it is handed the content, and so is a scanner that declares it and is not told.

**Network.** `odg.scanners.<name>.fetch.networkPolicy.enabled` renders a `NetworkPolicy` for the
scanner pods, for clusters that close egress by default. It is about egress only and opens DNS
(port 53, UDP and TCP) and TCP 443 to any destination: the registries, their token services and
the storage they redirect blob downloads to, and the database downloads the scanner does anyway.
`…networkPolicy.egress` replaces these rules, for registries on other ports or to narrow the
destinations. Mind that the policy then also governs everything else these pods send, an OTLP
collector for example. A scanner reaches registries with the certificates its image trusts
(public authorities). For a registry with a private authority, or one without TLS, name a
Secret in `odg.scanners.<name>.ocmConfigSecretRef` that holds an `http.config.ocm.software`
entry for its host: the same setting the service has for it in `odg.extraConfigurations`.

**What a scanner receives, and for how long.** Either `{oci: <registry>/<repository>@<digest>}`
or, for a plain HTTPS download, `{url, digest}`; and, only where the content is not public, a
bearer token. That token is one the registry's own token service issued to the service for this
scan: the service reads its claims and hands it out only if it allows pulling that one
repository and nothing else and expires within an hour (registries usually issue five
minutes). The scanner uses it for that scan and stores it nowhere; when it runs out before the
pull is done, the scan fails and is asked for again with a new token. **The login of the service
at a registry, a configured access token or any other long-lived secret is never sent to a
scanner.** Where that cannot be guaranteed, the content is sent instead, and the details of the
scan say so (`fetch: content`, `fetch_fallback: <reason>: …`), as does the counter
`ocm_system_ocm_k8s_toolkit_scan_fetches_total{scanner, fetch, reason}` of the dispatcher:

| Reason | The content is sent because |
|---|---|
| `scanner` | the scanner does not declare that it fetches |
| `access` | the content is stored with its component version (local blob), or its access is neither an OCI image by an absolute reference nor a plain GET of an `https` URL |
| `digest` | the digest a scanner would pull by is not the digest the artifact is identified by: the component version records no manifest digest (`ociArtifactDigest/v1`) for the image, or records another one than the reference names; a URL without `genericBlobDigest/v1` |
| `not_allowed` | the tenant may not read the location (`odg.config.tenants`), as for downloads |
| `static_credentials` | the registry wants the login itself with every request (Basic), the service's credential for it is a configured token, or a URL needs a login |
| `token` | the registry's token is not a JSON Web Token whose `access` is exactly pulling that repository, has no expiry, is valid for more than an hour, or does not open the manifest |
| `registry` | the registry or its token service could not be asked |
| `error` | it could not be found out; the download then says what is wrong |

A scanner of another vendor that answers a scan later (202) gets the same details on its
report; for content that was sent, the detail then reads `not_kept` in place of the reason,
which the counter and the log of the dispatcher have from the moment the scan was asked for.

Which registries that makes eligible, **by their documented behaviour, not tried** (the tests
run against a registry in the test process only): Docker Hub, Harbor, GitLab, Quay and
`distribution` with a token server issue repository-scoped JSON Web Tokens and should be
eligible. ghcr.io with a personal access token (opaque token), Artifactory and Google Artifact
Registry (tokens not scoped to one repository), ECR and every registry that only knows Basic
authentication fall back to content. Public repositories are pulled without any credential.

### Monitoring

With `prometheus.enable` the chart adds a `ServiceMonitor` per component, a `PrometheusRule`
with the alerts below (thresholds under `odg.alerts`) and a ConfigMap with a Grafana dashboard
(label `grafana_dashboard: "1"`).

| Alert | Fires when |
|---|---|
| `ODGScanTaskStuck` | the oldest pending task of a lane is older than an hour |
| `ODGRematchWaveOverdue` | re-matching after a scanner database refresh takes longer than six hours, or was overtaken by the next refresh |
| `ODGExpansionLagging` | a scan policy that is due waits more than 15 minutes for its expansion |
| `ODGSummaryStale` | a policy summary is outdated for more than five minutes |
| `ODGMaintenanceStale` | a maintenance task has not succeeded for 15 minutes |
| `ODGDefaultPartitionHasRows` | a history table has rows outside its monthly partitions |
| `ODGOperationStuck` | an operation runs for more than a day |
| `ODGScannerUnavailable` | tasks of a scanner keep going back to the queue and none of its scans ends |
| `ODGChangeFeedStale` | the change feed of a scanner has not been read for 15 minutes |
| `ODGResyncOverdue` | artifacts have not been read again from a scanner for twice its resync interval |
| `ODGWritebackFailing` | triage decisions are still to be written back to the source of a scanner, and writing them failed in the last 30 minutes or a write-back task failed for good |

### Findings in the cluster: OpenReports

The controller manager publishes what the service found as [OpenReports](https://openreports.io)
objects (`openreports.io/v1alpha1`), the format Kyverno, Trivy Operator, Falco and others report
in, so that the findings show up wherever those reports do:

- **A `Report` per scanned resource** of a `ScanPolicy`, in the namespace of the `ScanPolicy`,
  owned by it (deleted with it), named `<ScanPolicy>-<resource id>-<chunk>` and labelled
  `reports.delivery.ocm.software/policy`, `/resource-id` and `/chunk`. Its `scope` is the
  `Component` or `Resource` the `ScanPolicy` refers to, by name and UID; its annotations name
  the component version and the resource. Every open finding is one result:

  | Field | Content |
  |---|---|
  | `source` | the scanner (`trivy`, `grype`, `license`, ...) |
  | `policy`, `rule` | what was found and where: the CVE and `<package>@<version>`, the licence and the package, the malware signature and the file, the rule of a SARIF log and `<file>:<line>` |
  | `category` | the finding type (`finding/vulnerability`, ...) |
  | `result` | `fail` while something is to be done; `skip` once the finding was triaged to a categorisation without value; `error` for a scan that failed or a resource that may not be read (`policy: scan`, the reason as `message`) |
  | `severity` | `critical`, `high`, `medium`, `low`, `info`: the effective categorisation, after triage |
  | `timestamp` | the day the finding was discovered |
  | `message` | the summary of the finding; for a result of a SARIF log what the tool said |
  | `properties` | `id` (of the finding), `resultID` (what the result goes by among all results of the cluster: 32 hex digits that stay the same while the result changes), `severity` and `effective_severity` (the categorisation ids), `due_date`, `digest`, `platforms`, `rescoring_id`, `justification` (why the finding does not affect the resource, when the rescoring that decides says so), `triage_policy`, `tenant` |

  A report holds at most `odg.openReports.maxResultsPerReport` results (500); a resource with
  more has several reports, its chunks. A result stays in its chunk, so a change of one
  finding writes one report. `summary` counts the results of that report; a scanner that
  scanned the resource and has nothing open counts as one `pass` in chunk 0. The manager
  reads the findings of a resource only when the service says that the resource changed
  (also for a decision that changes no count), and leaves the reports of the others alone:
  a scan that finds what was found before writes nothing.
- **The `ClusterReport` `odg-scanners`**: one result per scanner of the service, `pass` while
  it answers, `fail` with the reason while it does not, and `skip` for a scanner that only
  pushes its reports (an entry of `odg.scan.scanners` without `endpoint`): the service never
  asks it, so nothing is known of its health.

```console
$ kubectl get reports -A
NAMESPACE   NAME              PASS   FAIL   WARN   ERROR   SKIP   AGE
default     odg-demo-1-0      1      41     0      0       1      5m
$ kubectl get reports -n default -l reports.delivery.ocm.software/policy=odg-demo -o wide
$ kubectl get clusterreport odg-scanners
```

**The cluster has to serve the API; the chart ships nothing for it.** Both ways to serve it
are cluster-wide and may be there for another tool already:

- the [OpenReports CRDs](https://github.com/openreports/reports-api) (`helm install openreports
  oci://ghcr.io/openreports/charts/openreports`): the reports are stored in etcd;
- [reports-server](https://github.com/kyverno/reports-server), an aggregated API server that
  stores them in a database of its own. **Use it for anything but a small cluster**: every
  open finding is a result of 0.3 to 1 kB, a report can reach several hundred kB, and with the
  CRDs all of it is in etcd and in the memory of everything that watches reports.
  **Give its database persistent storage.** reports-server keeps the reports nowhere else, and
  creates its tables only when it starts. The PostgreSQL chart it bundles (reports-server
  0.1.7) persists by default; with `postgresql.primary.persistence.enabled: false` it mounts
  no volume at the data directory at all, so that every restart of the PostgreSQL container,
  also the one a restarted node brings, leaves an empty database: all reports are gone, and
  if reports-server did not restart with it, every request for a report fails until it is
  restarted (`relation "reports" does not exist` in its log). The manager publishes the
  reports again as described below, but nobody can read them in between.

Until the cluster serves the API, the manager mirrors scan policies as it does otherwise and
says so on every `ScanPolicy`: the condition `ReportsPublished` is `False` with the reason
`OpenReportsNotInstalled`. It starts publishing when the API appears, without a restart.
`PublishFailed` is a publication that failed and is retried; `Ready` never depends on the
reports. `odg.openReports.enabled: false` turns publishing off; reports that are there stay.

**Reports that are gone are published again**, without a change of a finding. That a
`ScanPolicy` says `Published` is a note of the manager and outlives the reports: a store
can lose them, and anybody who may can delete one. The manager therefore believes the note
only together with what it has seen itself:

| What happened | When the reports are back |
|---|---|
| The manager started (also on a store that came back empty meanwhile) | with the first reconciliation of every `ScanPolicy`, seconds after the start |
| The cluster answers for the API again after it did not | with the poll that finds it answering (the manager asks every 30 seconds) |
| The store was emptied or exchanged under the running manager (the `ClusterReport` `odg-scanners` is gone or another object) | with the poll that finds that |
| Somebody deleted a report | within 10 minutes and one poll: every 10 minutes the manager lists the metadata of all its reports once and counts them against what it published |

Each of these compares the reports of a `ScanPolicy` with the resources of its scan policy:
one list of the metadata of its reports and one request to the service, no finding read and
nothing written while every report is in place, and only the resources whose reports are
missing are read and written otherwise. While the manager knows that reports are missing,
from the moment it finds out until they are written again, and while reports are due for
that comparison and the service cannot be asked, `ReportsPublished` is `Unknown` with the
reason `Unverified` instead of `Published`.

A `ScanPolicy` that is deleted takes its reports with it. The manager deletes them itself
before it lets the object go: an aggregated server such as reports-server is not known to
the garbage collector of the cluster. While the cluster serves the API and does not answer
for it (the pods behind its APIService are away and the APIService still names them), such
a `ScanPolicy` therefore stays, with the reason `DeletionFailed`, until the server is back
or its APIService is removed; a cluster in that state does not finish the deletion of a
namespace either. A cluster that does not serve the API holds no `ScanPolicy`.

The reports a cluster serves can change under the manager. reports-server hands the API
back when it is stopped: to the OpenReports CRDs if the cluster has them as well, which
then serve what is in etcd, and to nobody otherwise. When it returns it serves its database
again, into which it moves the `Report` objects that were written into etcd meanwhile (seen
with reports-server 0.1.7; a `ClusterReport` stays in etcd, out of sight). The manager
notices that the reports are others than it wrote (the `ClusterReport` `odg-scanners` is
gone or another object), publishes the reports of every `ScanPolicy` again where they
differ, and deletes the reports of a `ScanPolicy` that no longer exists; it also looks for
such reports when it starts and every 10 minutes.

Who may read the reports of a namespace is decided with the roles of the OpenReports API: the
roles of this chart grant `reports` to the controller manager only. Reports are written when
a resource of a scan policy changed (a finding, its assessment, the state of a scan), which
the manager finds out by asking the service every 30 seconds.

Consumers of OpenReports read these like any other producer's reports, for example
[Policy Reporter](https://kyverno.github.io/policy-reporter/) for a UI, metrics and
notifications. A consumer that keeps results by an id finds one in the property `resultID`
of every result, which Policy Reporter uses as it is: without it, results that read alike
(one vulnerability in one package, reported by two scanners or for two namespaces) would be
one result to it. The queue of scan tasks and the operations of the service are not reports:
they are in the dashboard and the API of the service.

## Maintainers

| Name | Email | Url |
| ---- | ------ | --- |
| OCM Team |  | <https://github.com/open-component-model> |

## Source Code

* <https://github.com/open-component-model/open-component-model>

## Requirements

Kubernetes: `>=1.26.0-0`

## Values

| Key | Type | Default | Description |
|-----|------|---------|-------------|
| certManager.enable | bool | `false` | Enable cert-manager for TLS certificates |
| crd.enable | bool | `true` | Install CRDs with the chart |
| crd.keep | bool | `true` | Keep CRDs when uninstalling |
| manager.affinity | object | `{}` | Pod affinity rules |
| manager.cache.deployerDownloadMaxResourceSize | string | `"2Mi"` | Maximum size of a single downloadable resource as a Kubernetes resource.Quantity (e.g. "2Mi", "512Ki"). "0" disables the limit. |
| manager.cache.deployerDownloadSize | int | `1000` | Maximum size of the deployer download object LRU cache |
| manager.concurrency.component | int | `4` | Number of active component controller workers |
| manager.concurrency.deployer | int | `4` | Number of active workers per enabled deployer controller (Deployer and NamespacedDeployer) |
| manager.concurrency.discovery | int | `4` | Number of active discovery controller workers |
| manager.concurrency.replication | int | `4` | Number of active replication controller workers |
| manager.concurrency.repository | int | `4` | Number of active repository controller workers |
| manager.concurrency.resource | int | `4` | Number of active resource controller workers |
| manager.deployer.enabled | bool | `true` | Run the controller for the cluster-scoped Deployer. It applies with the permissions of the controller itself. Deprecated: Use NamespacedDeployer instead. |
| manager.env | list | `[]` | Environment variables for the controller |
| manager.extraArgs | list | `[]` | Extra arguments to pass to the controller |
| manager.healthProbe.bindAddress | string | `":8081"` | Address the health probe endpoint binds to |
| manager.image.pullPolicy | string | `"IfNotPresent"` | Image pull policy |
| manager.image.repository | string | `"ghcr.io/open-component-model/kubernetes/controller"` | Controller image repository |
| manager.image.tag | string | `"latest"` | Controller image tag |
| manager.imagePullSecrets | list | `[]` | Image pull secrets for the controller |
| manager.leaderElection.enabled | bool | `true` | Enable leader election for controller manager |
| manager.livenessProbe.initialDelaySeconds | int | `15` | Initial delay before starting liveness probes |
| manager.livenessProbe.path | string | `"/healthz"` | Path for the liveness probe |
| manager.livenessProbe.periodSeconds | int | `20` | Period between liveness probes |
| manager.livenessProbe.port | int | `8081` | Port for the liveness probe |
| manager.logging.development | bool | `false` | Enable development mode (console encoder, debug level, warn stacktrace) |
| manager.logging.encoder | string | `"json"` | Log encoding: 'json' or 'console' |
| manager.logging.level | string | `"info"` | Zap log level: 'debug', 'info', 'error', 'panic' or integer > 0 |
| manager.metricsServer.bindAddress | string | `"0"` | Address the metric endpoint binds to, for example ":8443". "0" disables metrics. Required by prometheus.enable |
| manager.metricsServer.enableHttp2 | bool | `false` | Enable HTTP/2 for metrics and webhook servers |
| manager.metricsServer.secure | bool | `false` | Serve the metrics endpoint over TLS with a certificate the manager generates at startup. The ServiceMonitor then scrapes over https without verification |
| manager.namespacedDeployer.enabled | bool | `true` | Run the controller for the NamespacedDeployer and grant the controller permission to impersonate service accounts. A NamespacedDeployer without spec.serviceAccountName impersonates the default service account of its namespace. |
| manager.networkPolicy.egress | list | `[]` | Egress rules replacing the defaults (DNS on 53, TCP 443 and 6443 to any destination). Set this to reach registries on other ports; it replaces all defaults, so include DNS. Leave empty to keep defaults |
| manager.networkPolicy.enabled | bool | `false` | Enable NetworkPolicy for the controller manager |
| manager.networkPolicy.ingress | list | `[]` | Extra ingress rules appended after the default rule, which admits the health-probe port and, if enabled, the metrics and webhook ports |
| manager.nodeSelector | object | `{}` | Node selector for pod scheduling |
| manager.ocmConfig | object | `{}` | OCM configuration for the whole controller. Loaded _once_ at startup. Accepted entries: `oci.cache.config.ocm.software` and, for the client of the Open Delivery Gear service, `odg.client.config.ocm.software` (added by the chart with `odg.enabled`), `credentials.config.ocm.software` and `http.config.ocm.software`. `type` defaults to `generic.config.ocm.software/v1`. Example: `{configurations: [{type: oci.cache.config.ocm.software/v1alpha1, remotePolicy: Always}]}` |
| manager.ocmConfigSecretRef.key | string | `".ocmconfig"` | Key of the Secret that holds the OCM configuration file |
| manager.ocmConfigSecretRef.name | string | `""` | Name of an existing Secret with further OCM configuration for the controller. Empty: none |
| manager.podSecurityContext | object | `{"runAsGroup":65532,"runAsNonRoot":true,"runAsUser":65532,"seccompProfile":{"type":"RuntimeDefault"}}` | Pod-level security context |
| manager.rateLimiter.component.burst | int | `100` | Requeues the Component controller admits at once before qps applies. Must be at least 1. |
| manager.rateLimiter.component.qps | float | `10` | Requeues per second the Component controller admits once its burst is used up. A float greater than 0, e.g. 0.1. |
| manager.rateLimiter.deployer.burst | int | `100` | Requeues the Deployer controller admits at once before qps applies. Must be at least 1. |
| manager.rateLimiter.deployer.qps | float | `10` | Requeues per second the Deployer controller admits once its burst is used up. A float greater than 0, e.g. 0.1. |
| manager.rateLimiter.discovery.burst | int | `100` | Requeues the Discovery controller admits at once before qps applies. Must be at least 1. |
| manager.rateLimiter.discovery.qps | float | `10` | Requeues per second the Discovery controller admits once its burst is used up. A float greater than 0, e.g. 0.1. |
| manager.rateLimiter.namespacedDeployer.burst | int | `100` | Requeues the NamespacedDeployer controller admits at once before qps applies. Must be at least 1. |
| manager.rateLimiter.namespacedDeployer.qps | float | `10` | Requeues per second the NamespacedDeployer controller admits once its burst is used up. A float greater than 0, e.g. 0.1. |
| manager.rateLimiter.replication.burst | int | `100` | Requeues the Replication controller admits at once before qps applies. Must be at least 1. |
| manager.rateLimiter.replication.qps | float | `10` | Requeues per second the Replication controller admits once its burst is used up. A float greater than 0, e.g. 0.1. |
| manager.rateLimiter.repository.burst | int | `100` | Requeues the Repository controller admits at once before qps applies. Must be at least 1. |
| manager.rateLimiter.repository.qps | float | `10` | Requeues per second the Repository controller admits once its burst is used up. A float greater than 0, e.g. 0.1. |
| manager.rateLimiter.resource.burst | int | `100` | Requeues the Resource controller admits at once before qps applies. Must be at least 1. |
| manager.rateLimiter.resource.qps | float | `10` | Requeues per second the Resource controller admits once its burst is used up. A float greater than 0, e.g. 0.1. |
| manager.readinessProbe.initialDelaySeconds | int | `5` | Initial delay before starting readiness probes |
| manager.readinessProbe.path | string | `"/readyz"` | Path for the readiness probe |
| manager.readinessProbe.periodSeconds | int | `10` | Period between readiness probes |
| manager.readinessProbe.port | int | `8081` | Port for the readiness probe |
| manager.replicas | int | `1` | Number of controller manager replicas |
| manager.resources | object | `{"limits":{"cpu":"500m","memory":"512Mi"},"requests":{"cpu":"100m","memory":"256Mi"}}` | Resource limits and requests |
| manager.securityContext | object | `{"allowPrivilegeEscalation":false,"capabilities":{"drop":["ALL"]},"readOnlyRootFilesystem":true}` | Container-level security context |
| manager.tolerations | list | `[]` | Pod tolerations |
| odg.alerts.changeFeedStaleSeconds | int | `900` | ODGChangeFeedStale: time since the change feed of a scanner was last read |
| odg.alerts.expansionLagSeconds | int | `900` | ODGExpansionLagging: how long a scan policy that is due waits for its expansion |
| odg.alerts.maintenanceStaleSeconds | int | `900` | ODGMaintenanceStale: time since a maintenance task last succeeded |
| odg.alerts.operationStuckSeconds | int | `86400` | ODGOperationStuck: age of the oldest running operation |
| odg.alerts.rematchWaveOverdueSeconds | int | `21600` | ODGRematchWaveOverdue: age of a running re-match wave (a scanner database refresh is due every 6h) |
| odg.alerts.scanTaskStuckSeconds | int | `3600` | ODGScanTaskStuck: age of the oldest pending task of a lane |
| odg.alerts.summaryStaleSeconds | int | `300` | ODGSummaryStale: age of the oldest outdated policy summary |
| odg.clientAudience | string | `"odg"` | Audience of the service account token the controller manager presents to the service. With authentication on, the chart mounts a token of this audience into the manager (a projected volume, renewed by the kubelet) and writes the `ODG/v1` credential that names it into its configuration. It must not be an audience of the kube-apiserver (by default the issuer URL of the cluster): the service must never hold a token the kube-apiserver accepts. Name it in `audiences` of the provider that stands for this cluster in `odg.config.auth.oidc`, and nothing else there. Empty: no token is mounted, and the manager needs an `ODG/v1` credential in the Secret of `manager.ocmConfigSecretRef` |
| odg.clusterID | string | `""` | Stable name of this cluster among the clusters of one service: one DNS label (lower-case letters, digits, `-`; no dots). It is part of the id (`<clusterID>.<namespace>.<name>`) and of the tenant (`<clusterID>/<namespace>`) of every scan policy the cluster mirrors, and must never change. Required with `odg.enabled` |
| odg.config | object | `{}` | Body of the `odg.config.ocm.software` entry: `server`, `database`, `auth`, `retention`, `tenants`. `type` and `roles` are set by the chart, `server.bindAddress` defaults to `:8082`. With authentication on, `server.baseURL` must be an `https://` URL (or name `localhost`), and every OIDC provider needs the redirect URI `<server.baseURL>/auth/oidc/callback/<provider name>` registered. `tenants` restricts where the scan policies of a tenant may read from: `[{pattern: "prod/team-a", repositories: [ghcr.io/acme, "*.pkg.dev/acme-prod"]}]`; a tenant no entry matches is not restricted. `retention` says how long history and evidence are kept, `0s` (the default) forever: `{scans: 2160h, events: 8760h, evidence: 2160h}`. `scans` and `events` drop whole months of the scan and event history. `evidence` removes what scanners delivered once it is older and neither a scan that is kept nor the last report about an artifact references it, so it takes effect only together with `scans`; findings, assessments and rescorings are never removed |
| odg.dispatcher.replicas | int | `1` | Replicas of the dispatcher Deployment (role `dispatcher`). Scans in flight per scanner = replicas x the scanner's `concurrency` in `scan.config` |
| odg.dispatcher.resources | object | `{}` | Resource limits and requests of the dispatcher |
| odg.dispatcher.tempVolume.sizeLimit | string | `"20Gi"` | Size limit of the dispatcher's `emptyDir` at `/tmp`, which content passes through on its way to a scanner |
| odg.enabled | bool | `false` | Deploy Open Delivery Gear. Requires `odg.clusterID`, `odg.config.server.baseURL`, `odg.config.database.host`, `odg.config.database.name`, and `odg.config.auth` with an OIDC provider or `disabled: true` |
| odg.extraConfigurations | list | `[]` | Further OCM configuration entries for the service and the dispatcher, each with its `type`: `http.config.ocm.software` (TLS trust, plain-HTTP registries), `resolvers.config.ocm.software`, `versioning.config.ocm.software`, `filesystem.config.ocm.software`, `oci.cache.config.ocm.software` |
| odg.image.pullPolicy | string | `"IfNotPresent"` | Image pull policy of the service |
| odg.image.repository | string | `"ghcr.io/open-component-model/kubernetes/odg"` | Image repository of the service (binary `odg`) |
| odg.image.tag | string | `"latest"` | Image tag of the service |
| odg.legacyImport.enabled | bool | `false` | Import the database of an odg-core installation |
| odg.legacyImport.from | string | `""` | URL of the legacy database without credentials: `postgres://host[:port]/database[?sslmode=...]`. Its login is a `PostgreSQL/v1` credential for that host, port and database |
| odg.legacyImport.ocmConfigSecretRef.key | string | `".ocmconfig"` | Key of that Secret |
| odg.legacyImport.ocmConfigSecretRef.name | string | `""` | Name of an existing Secret with the OCM configuration that holds the login of the legacy database, passed to the import beside the Secret of the service. Empty: the login is in the Secret of `odg.ocmConfigSecretRef` |
| odg.migrationJob.enabled | bool | `true` | Run `odg migrate` as a pre-install and pre-upgrade hook, so that a failed schema migration fails the release before a pod is replaced. Disabled, the first service process that starts migrates |
| odg.ocmConfigSecretRef.key | string | `".ocmconfig"` | Key of the Secret that holds the OCM configuration file |
| odg.ocmConfigSecretRef.name | string | `""` | Name of an existing Secret with the credentials of the service (database login, session keys, OIDC client secrets, registry credentials). Empty: none, and the service does not start without a database login |
| odg.openReports.enabled | bool | `true` | Publish findings as OpenReports objects. The cluster must serve `openreports.io/v1alpha1`: the OpenReports CRDs, or reports-server (recommended beyond small clusters: every open finding is one result, and with the plain CRDs they are stored in etcd) |
| odg.openReports.maxResultsPerReport | int | `500` | Largest number of results in one Report (1 to 1000). A resource with more open findings gets several Report objects |
| odg.replicas | int | `1` | Replicas of the service Deployment (roles `api` and `scheduler`). More than one needs `odg.config.auth.sessionKeys`. Every process opens up to `odg.config.database.maxConns` (16) database connections |
| odg.resources | object | `{}` | Resource limits and requests of the service |
| odg.scan | object | `{}` | Body of the `scan.config.ocm.software` entry: `scanners`, `resolveConcurrency`, `resolveInterval`, `hostRateLimit`, `leaseDuration`, `maxAttempts`. For every scanner enabled under `odg.scanners` that `scanners` does not name, the chart adds the entry itself |
| odg.scanners.bdba.config | object | `{}` | Body of the `bdba.scanner.config.ocm.software` entry: `url` (required when enabled, the base URL of the BDBA server), `group` (required when enabled, the integer id of the BDBA group, at least 1), `maxConcurrentScans` (2), `scanTimeout` (25m), `pollInterval` (30s), `rateLimit: {requestsPerSecond, burst}` (5, 10), `automatedCommentPatterns` (regular expressions). Writing triage decisions back needs `writeback: true` in the scanner's own entry of `odg.scan.scanners` and a `writeback` entry for `bdba` in the triage policy |
| odg.scanners.bdba.enabled | bool | `false` | Deploy the BDBA (Black Duck Binary Analysis) scanner service. Requires `config.url`, `config.group` and `ocmConfigSecretRef.name` |
| odg.scanners.bdba.image.pullPolicy | string | `"IfNotPresent"` | Image pull policy of the BDBA scanner service |
| odg.scanners.bdba.image.repository | string | `"ghcr.io/open-component-model/kubernetes/odg-bdba-scanner"` | Image repository of the BDBA scanner service |
| odg.scanners.bdba.image.tag | string | `"latest"` | Image tag of the BDBA scanner service |
| odg.scanners.bdba.ocmConfigSecretRef.key | string | `".ocmconfig"` | Key of that Secret |
| odg.scanners.bdba.ocmConfigSecretRef.name | string | `""` | Name of an existing Secret with the OCM configuration that holds the API token: a `credentials.config` entry for the identity `{type: BDBA/v1, hostname}` (optionally `scheme`, `port`, `path`) of `config.url` with the property `apiToken`. Required when enabled |
| odg.scanners.bdba.replicas | int | `1` | Replicas of the BDBA scanner service |
| odg.scanners.bdba.resources | object | `{}` | Resource limits and requests of the BDBA scanner service |
| odg.scanners.bdba.sbomFrom | string | `""` | Leave empty. BDBA analyses content and has nothing to analyse in another scanner's SBOMs: with a scanner named here it is never sent content, and every artifact it has not analysed before is skipped |
| odg.scanners.blackduck.config | object | `{"maxConcurrentScans":4}` | Body of the `blackduck.scanner.config.ocm.software` entry: `url` (required, the base URL of the Black Duck server), `projectName` (odg), `maxConcurrentScans`, `scanTimeout` (25m), `pollInterval`, `feedOverlap`, `rateLimit`, `automatedCommentPatterns`, `systemUsers`, `report` (the CycloneDX SBOM report ratings are read from: `CYCLONEDX_16`, `CYCLONEDX_15`, `CYCLONEDX_14` or `none`), `reportTimeout` (5m), `justifications` (by remediation status, the justification sent with a status that is written back; `{NOT_AFFECTED: NOT_CONTROLLED}`). Writing triage decisions back needs `writeback: true` in the scanner's own entry of `odg.scan.scanners` and a `writeback` entry for `blackduck` in the triage policy |
| odg.scanners.blackduck.enabled | bool | `false` | Deploy the Black Duck scanner service. Requires `config.url` and `ocmConfigSecretRef.name` |
| odg.scanners.blackduck.image.pullPolicy | string | `"IfNotPresent"` | Image pull policy of the Black Duck scanner service |
| odg.scanners.blackduck.image.repository | string | `"ghcr.io/open-component-model/kubernetes/odg-blackduck-scanner"` | Image repository of the Black Duck scanner service |
| odg.scanners.blackduck.image.tag | string | `"latest"` | Image tag of the Black Duck scanner service |
| odg.scanners.blackduck.ocmConfigSecretRef.key | string | `".ocmconfig"` | Key of that Secret |
| odg.scanners.blackduck.ocmConfigSecretRef.name | string | `""` | Name of an existing Secret with the OCM configuration that holds the API token: a `credentials.config` entry for the identity `{type: BlackDuck/v1, scheme, hostname}` of `config.url` with the property `apiToken`. Required |
| odg.scanners.blackduck.replicas | int | `1` | Replicas of the Black Duck scanner service |
| odg.scanners.blackduck.resources | object | `{}` | Resource limits and requests of the Black Duck scanner service |
| odg.scanners.blackduck.sbomFrom | string | `"trivy"` | Scanner whose stored SBOMs are imported into Black Duck. It must be enabled or configured |
| odg.scanners.clamav.cache.persistence.enabled | bool | `false` | Keep the signature database in a PersistentVolumeClaim. Requires `replicas: 1`. Disabled: an `emptyDir` with `size` as its limit |
| odg.scanners.clamav.cache.persistence.size | string | `"2Gi"` | Size of the cache volume. During a refresh it holds two generations of the signature database and what freshclam downloads (a generation is about 120 MiB as downloaded and grows with updates) |
| odg.scanners.clamav.config | object | `{"maxConcurrentScans":2}` | Body of the `clamav.scanner.config.ocm.software` entry: `maxConcurrentScans` (every scan is one clamscan process that holds the signatures in about 1 GiB of memory, and so does the check of a new database), `scanTimeout` (30m, for all platforms of an artifact), `dbMirror` (host or URL of a private mirror), `dbRefreshInterval` (6h), `dbDownloadTimeout` (30m), `dbMaxAge` (168h: not ready with older signatures), and the limits beyond which a file is reported as not scanned: `maxFileSize` (2147483647 bytes, the most ClamAV scans), `maxScanSize` (20 GiB), `maxRecursion` (50), `maxFiles` (1000000), `maxFileScanTime` (30m). `cacheDir` is set by the chart. Needs outbound access to `database.clamav.net` (and the name service, which freshclam asks for the current versions) or a `dbMirror` |
| odg.scanners.clamav.enabled | bool | `false` | Deploy the ClamAV scanner service. Malware findings are reported only when the triage policy has a `finding/malware` configuration |
| odg.scanners.clamav.image.pullPolicy | string | `"IfNotPresent"` | Image pull policy of the ClamAV scanner service |
| odg.scanners.clamav.image.repository | string | `"ghcr.io/open-component-model/kubernetes/odg-clamav-scanner"` | Image repository of the ClamAV scanner service |
| odg.scanners.clamav.image.tag | string | `"latest"` | Image tag of the ClamAV scanner service |
| odg.scanners.clamav.replicas | int | `1` | Replicas of the ClamAV scanner service. Each has a signature database of its own |
| odg.scanners.clamav.resources | object | `{}` | Resource limits and requests of the ClamAV scanner service. A memory limit has to leave room for `maxConcurrentScans` + 1 times the signature database (about 1 GiB each) |
| odg.scanners.extra | list | `[]` | Further scanners: anything that implements the scanner contract (`scan/service/openapi.yaml`). Each entry: `name` (DNS label, the datasource of its findings), `image: {repository, tag, pullPolicy}`, `replicas` (1), `port` (8080), `config` (OCM configuration entries, mounted at `/etc/ocm/config.yaml` and passed as `--ocm-config`; empty: no arguments), `scan` (fields of its `scan.config` entry except `name` and `endpoint`: `concurrency`, `timeout`, `sbomFrom`, `resyncInterval`), `resources`. Ready when it answers `GET /v1/capabilities` |
| odg.scanners.grype.cache.persistence.enabled | bool | `false` | Keep the vulnerability database in a PersistentVolumeClaim. Requires `replicas: 1`. Disabled: an `emptyDir` with `size` as its limit |
| odg.scanners.grype.cache.persistence.size | string | `"10Gi"` | Size of the cache volume. During a database swap it holds the old database, the download and the new one (about 7.2 GiB) |
| odg.scanners.grype.config | object | `{"maxConcurrentScans":2}` | Body of the `grype.scanner.config.ocm.software` entry: `maxConcurrentScans`, `scanTimeout` (10m, per run), `dbUpdateURL`, `dbRefreshInterval` (6h), `dbDownloadTimeout`, `dbMaxAge` (120h). `cacheDir` is set by the chart. Needs outbound access to `grype.anchore.io` or a `dbUpdateURL` |
| odg.scanners.grype.enabled | bool | `false` | Deploy the Grype scanner service |
| odg.scanners.grype.fetch.enabled | bool | `false` | Let the Grype scanner pull images from their registries itself instead of being sent them: sets `fetch.enabled` in its configuration, so that it declares that it fetches. The service uses it only when the entry of the scanner in `odg.scan.scanners` is written out with `fetch: reference`. The scanner pods need egress to the registries. `config.fetch.maxBytes` bounds what is pulled for one scan |
| odg.scanners.grype.fetch.networkPolicy.egress | list | `[]` | Egress rules replacing the defaults (DNS on 53, TCP 443 to any destination: registries, their token services and blob storage, and the database downloads of the scanner). Set this for registries on other ports or an OTLP collector; it replaces all defaults, so include DNS. Leave empty to keep defaults |
| odg.scanners.grype.fetch.networkPolicy.enabled | bool | `false` | Render a NetworkPolicy for the egress of the Grype scanner pods. Requires `fetch.enabled`. Where policies are enforced, everything the policy does not name is then closed for these pods |
| odg.scanners.grype.image.pullPolicy | string | `"IfNotPresent"` | Image pull policy of the Grype scanner service |
| odg.scanners.grype.image.repository | string | `"ghcr.io/open-component-model/kubernetes/odg-grype-scanner"` | Image repository of the Grype scanner service |
| odg.scanners.grype.image.tag | string | `"latest"` | Image tag of the Grype scanner service |
| odg.scanners.grype.ocmConfigSecretRef.key | string | `".ocmconfig"` | Key of that Secret |
| odg.scanners.grype.ocmConfigSecretRef.name | string | `""` | Name of an existing Secret with further OCM configuration for the Grype scanner, for a scanner that fetches: an `http.config.ocm.software` entry with the TLS trust or `plainHTTP` of the registries it pulls from. Mounted at `/etc/ocm-secret`. Empty: none, and registries need certificates the image trusts |
| odg.scanners.grype.replicas | int | `1` | Replicas of the Grype scanner service. Each has a database cache of its own |
| odg.scanners.grype.resources | object | `{}` | Resource limits and requests of the Grype scanner service |
| odg.scanners.grype.sbomFrom | string | `""` | Scanner whose stored SBOMs Grype is given instead of content. Empty: Grype scans content itself, which finds what another scanner's SBOM does not carry |
| odg.scanners.license.config | object | `{"maxConcurrentScans":8}` | Body of the `license.scanner.config.ocm.software` entry: `maxConcurrentScans` |
| odg.scanners.license.enabled | bool | `false` | Deploy the licence scanner service |
| odg.scanners.license.image.pullPolicy | string | `"IfNotPresent"` | Image pull policy of the licence scanner service |
| odg.scanners.license.image.repository | string | `"ghcr.io/open-component-model/kubernetes/odg-license-scanner"` | Image repository of the licence scanner service |
| odg.scanners.license.image.tag | string | `"latest"` | Image tag of the licence scanner service |
| odg.scanners.license.replicas | int | `1` | Replicas of the licence scanner service |
| odg.scanners.license.resources | object | `{}` | Resource limits and requests of the licence scanner service |
| odg.scanners.license.sbomFrom | string | `"trivy"` | Scanner whose stored SBOMs the licence scanner is given. It must be enabled or configured |
| odg.scanners.trivy.cache.persistence.enabled | bool | `false` | Keep the vulnerability databases in a PersistentVolumeClaim, so that a new pod is ready without downloading them. Requires `replicas: 1`. Disabled: an `emptyDir` with `size` as its limit |
| odg.scanners.trivy.cache.persistence.size | string | `"10Gi"` | Size of the cache volume. During a refresh it holds two generations of both databases (about 6.6 GiB) |
| odg.scanners.trivy.config | object | `{"maxConcurrentScans":2}` | Body of the `trivy.scanner.config.ocm.software` entry: `maxConcurrentScans`, `scanTimeout` (10m, per platform), `dbRepository`, `javaDBRepository`, `dbRefreshInterval` (6h), `dbDownloadTimeout`, `dbMaxAge` (120h). `cacheDir` is set by the chart. The scanner is ready once both databases are downloaded (about 1.1 GiB) |
| odg.scanners.trivy.enabled | bool | `true` | Deploy the Trivy scanner service |
| odg.scanners.trivy.fetch.enabled | bool | `false` | Let the Trivy scanner pull images from their registries itself instead of being sent them: sets `fetch.enabled` in its configuration, so that it declares that it fetches. The service uses it only when the entry of the scanner in `odg.scan.scanners` is written out with `fetch: reference`. The scanner pods need egress to the registries. Layers it has analysed are not pulled again: `config.layerCacheMaxBytes` (256 MiB per concurrent scan) bounds that cache, `config.fetch.maxBytes` what is pulled for one scan |
| odg.scanners.trivy.fetch.networkPolicy.egress | list | `[]` | Egress rules replacing the defaults (DNS on 53, TCP 443 to any destination: registries, their token services and blob storage, and the database downloads of the scanner). Set this for registries on other ports or an OTLP collector; it replaces all defaults, so include DNS. Leave empty to keep defaults |
| odg.scanners.trivy.fetch.networkPolicy.enabled | bool | `false` | Render a NetworkPolicy for the egress of the Trivy scanner pods. Requires `fetch.enabled`. Where policies are enforced, everything the policy does not name is then closed for these pods |
| odg.scanners.trivy.image.pullPolicy | string | `"IfNotPresent"` | Image pull policy of the Trivy scanner service |
| odg.scanners.trivy.image.repository | string | `"ghcr.io/open-component-model/kubernetes/odg-trivy-scanner"` | Image repository of the Trivy scanner service |
| odg.scanners.trivy.image.tag | string | `"latest"` | Image tag of the Trivy scanner service |
| odg.scanners.trivy.ocmConfigSecretRef.key | string | `".ocmconfig"` | Key of that Secret |
| odg.scanners.trivy.ocmConfigSecretRef.name | string | `""` | Name of an existing Secret with further OCM configuration for the Trivy scanner, for a scanner that fetches: an `http.config.ocm.software` entry with the TLS trust or `plainHTTP` of the registries it pulls from. Mounted at `/etc/ocm-secret`. Empty: none, and registries need certificates the image trusts |
| odg.scanners.trivy.replicas | int | `1` | Replicas of the Trivy scanner service. Each has a database cache of its own |
| odg.scanners.trivy.resources | object | `{}` | Resource limits and requests of the Trivy scanner service |
| odg.service.port | int | `80` | Port of the Service of the API, UI and legacy routes |
| odg.telemetry | object | `{}` | Body of the `telemetry.config.ocm.software` entry of every Open Delivery Gear process, for example `{otlp: {endpoint: "http://otel-collector:4318"}}`. `serviceName` is set per process by the chart |
| odg.tlsSecretName | string | `""` | Name of an existing `kubernetes.io/tls` Secret the service serves HTTPS with. Empty: plain HTTP (and cleartext HTTP/2) inside the cluster. With it the manager calls `https://`, and must be told to trust the certificate with an `http.config.ocm.software` entry |
| odg.triage | object | `{}` | Body of the `triage.config.ocm.software` entry (`findings`, `external_assessments`): the triage policy the service proposes. Empty: the built-in policy. A changed policy takes effect only when it is activated |
| prometheus.enable | bool | `false` | Render a metrics Service and a Prometheus ServiceMonitor (requires prometheus-operator and manager.metricsServer.bindAddress). With `odg.enabled` also a ServiceMonitor per Open Delivery Gear component, the PrometheusRule with its alerts and a Grafana dashboard ConfigMap |
| rbacHelpers.aggregateToDefaultRoles | bool | `true` | Install ClusterRoles that aggregate OCM resource permissions into the built-in `admin`, `edit` and `view` cluster roles |
| rbacHelpers.enable | bool | `false` | Install convenience admin/editor/viewer roles for CRDs |
| webhook.certSecret | string | `""` | Secret name for the webhook TLS certificate. With cert-manager the Certificate writes into it; without cert-manager, create it manually. Empty uses the chart default name. |
| webhook.enable | bool | `false` | Enable conversion webhook for CRD version conversion |

## Development

Run these tasks from the `kubernetes/controller` directory.

### Regenerating CRDs and manager-role

When API types or `//+kubebuilder:rbac` markers change, regenerate the Helm
templates:

```bash
task helm/generate
```

This runs `controller-gen` to produce raw CRDs into `config/crd/bases` and a raw
ClusterRole into `bin/gen/rbac`, then invokes two post-processors:

- `hack/helm.generate.sh` reformats the CRDs and injects Helm template wrappers
  (`crd.enable`, cert-manager CA-injection annotation, conversion webhook block)
  into `chart/templates/crd/`.
- `hack/rbac.generate.sh` reformats the ClusterRole and rewrites `metadata.name`
  to the chart's templated resource name, writing
  `chart/templates/rbac/manager-role.yaml`.

Individual targets `task helm/generate-crds` and `task helm/generate-rbac` are
also available.

> **Note:** Only `manager-role.yaml` is regenerated from Go markers. The
> ClusterRoleBinding, ServiceAccount, leader-election Role/RoleBinding, and
> per-kind editor/viewer aggregation roles under `chart/templates/rbac/` are
> hand-maintained because they are not derivable from `//+kubebuilder:rbac`
> markers. Other templates (`manager.yaml`, `_helpers.tpl`, etc.) are likewise
> hand-maintained.

### Validating changes

Before committing, run validation to ensure all generated files are in sync:

```bash
task helm/validate
```

This checks:
- Chart linting passes
- The [helm-unittest](https://github.com/helm-unittest/helm-unittest) suites in `tests/` pass (`task helm/unittest` runs them alone)
- Templates render successfully
- CRDs, manager-role, schema, the Open Delivery Gear defaults and docs are up to date

### Regenerating artifacts after values.yaml changes

```bash
task helm/schema    # Regenerate values.schema.json
task helm/defaults  # Regenerate files/odg-defaults.yaml
task helm/docs      # Regenerate README.md
```

`files/odg-defaults.yaml` is the `odg` block of `values.yaml` once more, for the templates: a
release upgraded with `helm upgrade --reuse-values` from a chart that did not have a value yet
keeps the values of the old chart, defaults included, and the templates then fall back to this
file. `values.yaml` is where a default is written; the file is generated from it.

### Packaging the chart

Package the chart for distribution:

```bash
task helm/package                                    # Use versions from Chart.yaml
task helm/package VERSION=1.0.0                      # Override chart version
task helm/package APP_VERSION=1.0.0                  # Override app version (image tag)
task helm/package VERSION=1.0.0 APP_VERSION=1.0.0   # Override both
```

The packaged chart is saved to `dist/chart-<version>.tgz`.

A release pins every image the chart runs by digest. `IMAGE_REPOSITORY` and `IMAGE_DIGEST` name and
pin the controller image as `<VERSION>@<digest>`; `ODG_IMAGE_DIGESTS` pins the seven Open Delivery Gear
images the same way and needs a digest for each of them, and `ODG_IMAGE_REPOSITORY_PREFIX` says where
they are (`<prefix>/<image>`):

```bash
task helm/package VERSION=1.0.0 APP_VERSION=1.0.0 \
  IMAGE_REPOSITORY=ghcr.io/open-component-model/kubernetes/controller IMAGE_DIGEST=sha256:... \
  ODG_IMAGE_REPOSITORY_PREFIX=ghcr.io/open-component-model/kubernetes \
  ODG_IMAGE_DIGESTS="odg=sha256:... odg-trivy-scanner=sha256:... odg-grype-scanner=sha256:... odg-license-scanner=sha256:... odg-blackduck-scanner=sha256:... odg-bdba-scanner=sha256:... odg-clamav-scanner=sha256:..."
```

The pins are written into `values.yaml`, and `files/odg-defaults.yaml` is generated again from
it before the chart is packaged: a release that lacks the image values falls back to the pinned
images of the packaged chart, never to a floating tag.

### Other useful tasks

```bash
task helm/template  # Render templates locally
task helm/install   # Install chart to current cluster
task helm/uninstall # Remove chart from cluster
```
