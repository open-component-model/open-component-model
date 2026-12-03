# Open Delivery Gear in Go inside the OCM Monorepo

* **Status**: proposed
* **Deciders**: OCM Maintainer Team
* **Date**: 2026-11-27

**Technical Story**: Open Delivery Gear (ODG) is a Python system (`odg-core`, `odg-ui`) that scans the resources of OCM component versions and keeps findings and their triage. It is rewritten in Go inside this repository so that scanning and triage become OCM libraries, a CLI command and a service that share one implementation.

## Context and Problem Statement

ODG today consists of `odg-core` (an aiohttp API, one generic `artefact_metadata` PostgreSQL table, an artefact-enumerator CronJob that creates `BacklogItem` custom resources, and extension pods scaled by a backlog controller) and the React application `odg-ui`.

That design has four problems:

* The work queue and the scheduling state are Kubernetes objects. One object per scan does not scale with the inventory and ties the system to a cluster.
* Findings are stored per component version and resource, so the same image used by many component versions is scanned and stored many times.
* The scan and triage logic is only reachable through the running service. A developer or a CI job cannot scan a component version locally with the same rules.
* It is a second language, a second build and a second configuration and credential model beside OCM.

The rewrite has to keep the assessment data (findings, rescorings, discovery dates), the legacy HTTP surface used by `odg-ui`, `odg-client` and the Python extensions, and it must not weaken the layering of `bindings/go`.

## Decision Drivers

* One implementation of "resolve, scan, triage" for the CLI and the service.
* Scale with the number of distinct artifacts, not with the number of usages or Kubernetes objects.
* Assessment data is kept: nothing a person decided or a scanner reported is deleted by default.
* Reuse the OCM subsystems (typed configuration, credential graph, HTTP client, resolvers, plugin manager) instead of ODG-specific mechanisms.
* A scanner is replaceable and can be written in any language.
* Performance is measured, with budgets, from the first package on.

## Considered Options

* Option 1: Keep the Python system and its Kubernetes-based job model.
* Option 2: Go rewrite with a Kubernetes-free service as the central API, scan and triage as libraries (chosen).
* Option 3: Go rewrite as a Kubernetes operator with custom resources as the source of truth.

## Decision Outcome

Chosen [Option 2](#option-2-service-central-go-rewrite): "Go rewrite with a Kubernetes-free service as the central API, scan and triage as libraries".

Justification:

* The libraries make `ocm scan` possible without a service or a database, and the service is the same pipeline plus persistence, scheduling and history.
* A queue in PostgreSQL and goroutine workers remove every per-scan Kubernetes object.
* The artifact digest as the scan unit removes duplicate scans and duplicate findings.

### Option 2: Service-central Go rewrite

#### Description

* **The service is the central API.** A Kubernetes-free ODG service (REST API, UI, PostgreSQL, scheduler, dispatcher) owns inventory, queue, findings, triage and retention. The UI, CI, `ocm scan` (later), pushing scanners and the OCM Kubernetes controller are clients of its OpenAPI contract. Custom resources are one way to drive the service and never its source of truth; deleting them never deletes assessment data.
* **Coarse intent, fine data.** What to scan is a `ScanPolicy` (an API object, optionally mirrored from a `ScanPolicy` custom resource). The service expands a policy into inventory rows. Per-resource detail lives in PostgreSQL and the API; the custom resource status carries only counts and worst severities.
* **Content-addressed scanning, every platform.** The scan unit is the artifact digest. Findings belong to the artifact, triage belongs to the usage (a resource in a component version). A multi-arch image is always scanned on all its platforms; no platform can be selected anywhere. The first scan stores one SBOM per platform; later re-checks match the stored SBOMs when a scanner's vulnerability database refreshes, without touching the registry.
* **Two libraries without "odg" in the path.** `bindings/go/scan` (resolve to target, scanner contract, drivers) and `bindings/go/triage` (categorisation, rescoring precedence, due dates). Neither may import `kubernetes/controller`, a database driver or the generated service API; depguard rules enforce it.
* **`ocm scan` runs locally**, like the Trivy CLI: it resolves, scans and triages in one process with the CLI's OCM configuration. It reads from and writes to no ODG service.
* **Any scanner plugs in the same way.** A scanner is a driver behind one contract plus a few lines of binary. It declares its finding types, inputs and refresh signal. Trivy, Black Duck, Grype and a licence scanner are built that way; a scanner in another language implements the OpenAPI contract.
* **Black Duck and BDBA are external triage sources.** The triage state such a source keeps itself (a remediation in Black Duck, a triage in BDBA) is kept as an external assessment beside ODG's own rescorings, never converted into one, and interpreted through the versioned triage policy. Own rescorings always win. Triage decisions made in ODG are written back to such a source only where that is asked for; it is off by default. A write needs `writeback: true` for the scanner in `scan.config`, a scanner that declares it, and a `writeback` mapping for the source in the triage policy in force. The state written is a decision only when every usage of the artifact, of every tenant, has the finding rescored to the same status of the source (the unanimity rule); in every other case it is the source's undecided state. What ODG writes carries the marker `[ODG]` in its comment and is read back as an automated state, never as the decision of a person. Only a change of ODG's own desired state is written: what a person sets at the source afterwards stays until then.
* **Assessments are kept.** Findings are append-only with resolution history, every change is an event, the triage policy is versioned, due dates are stored at assessment time and discovery dates live in a lineage table that is never collected. Garbage collection removes only queue rows, expired login state and temporary files. Retention of scan and event history, and of the evidence of scans, is an explicit configuration that defaults to keeping everything; evidence is removed by that retention only (`retention.evidence`), and only a document that is older than the setting and that no scan refers to any more.
* **No job scheduling model.** No CronJob, `BacklogItem`, backlog controller or operator. The queue is in PostgreSQL; workers are goroutines in dispatcher processes that stream content to scanner services over plain HTTP. Kubernetes Jobs exist only for one-shot administration (schema migration hook, optional legacy import).
* **Configuration is OCM configuration.** Typed entries of `generic.config.ocm.software`, secrets through the credential graph, outbound HTTP through `bindings/go/http`. No ODG flags or environment variables.
* **Observability is built in.** OpenTelemetry traces and metrics over OTLP/HTTP, the same metrics scrapeable by Prometheus, shipped alerts, and long-running work as `operations` rows with progress and resume.
* **OpenReports is the Kubernetes reporting format.** The controller manager publishes what the service found as `openreports.io/v1alpha1` objects through the Kubernetes API: one or more `Report` per scanned resource of a `ScanPolicy`, in its namespace and owned by it, with one result per open finding (at most 500 per object; a result stays in the object it was written to, so one changed finding writes one object), and one `ClusterReport` with the health of the scanners. Where they are stored is the cluster's choice: etcd with the plain custom resource definitions, or reports-server, an aggregated API server with a database of its own. ODG serves no API group itself: an APIService owns a whole group, and other producers of reports in the cluster must be able to write theirs. The queue of scan tasks and the operations of the service are visible through its API and dashboard only.
* **Legacy surface and UI.** The `odg-core` HTTP surface stays available; `odg-ui` is ported 1:1 onto it and embedded. Login is OIDC only.
* **Triage policy changes are explicit.** A changed configuration only proposes a policy; activation is a separate, resumable operation that re-assesses.
* **Tenancy** is a string on policies and rescorings with regex-scoped role bindings.
* **Rescoring precedence** is "most specific scope, then newest" (legacy: newest). The importer records the legacy effective state as events so earlier reports stay reproducible.

Dropped legacy features: search DSL and Query tab, diff, DORA, sprints, special components, tests, upgrade PRs, legacy SBOM download and blob store, runtime-artefact routes, issue-replicator trigger, GitHub OAuth and App login, custom RBAC secrets, profiles.

#### Scope: a headless compliance core and a reference implementation

What this ADR adds to OCM is an unopinionated ("headless") compliance core. It has no opinion on how findings are shown, replicated into issue trackers or reported; it offers the building blocks:

| Building block | Where |
|---|---|
| Scanners and the scanner contract; `ocm scan` | `bindings/go/scan`, `bindings/go/cli/cmd/scan` |
| Triage (categorisation, rescoring, due dates, VEX justification) | `bindings/go/triage` |
| Scan orchestration (policies, queue, scheduling, re-match waves) | the `odg` service: scheduler and dispatcher |
| Evidence store (what scanners delivered) and derived findings | the `odg` service: PostgreSQL |
| API for inventory, findings, assessments and component access | `/api/v2` |
| Kubernetes integration (`ScanPolicy`, findings as OpenReports objects) | controller manager |

The **reference implementation** that SAP runs ("ODG") sits on top of the core: the dashboard, the `odg-core` HTTP surface for existing clients, the legacy importer, and integrations that are specific to one organisation (for example issue replication). These parts are separate packages behind existing boundaries today (the dashboard behind a build tag; the legacy routes and the importer each registered by one file) and are meant to move into the Open Delivery Gear repository in a follow-up. No code is moved by this change. A feature a stakeholder needs back goes into the reference implementation and keeps the core clean.

Two terms are kept apart from here on. A **scanner** is invoked by the service or the CLI: Trivy, Grype, the licence scanner, Black Duck, BDBA, ClamAV. An **integration** is a system the service synchronises with: write-back of triage to Black Duck and BDBA today, GitHub Advanced Security and CodeQL later.

#### Explicit decisions from the review of 2026-12-03

* **Backwards compatibility with Gardener conventions is not a goal.** Soft references, image-vector overwrites and Gardener-specific SBOM attachment are not read. Two resource labels are read because they carry scan intent, not Gardener structure: `odg.ocm.software/binary-scan-policy` (skip a resource) and the risk profile `security.ocm.software/risk-profile` with its alias `gardener.cloud/cve-categorisation`.
* **SBOMs are the pipeline's job; the service does not depend on them.** A team that produces SBOMs for its component versions gets them used through the modes `sbom` and `sbom_with_binary_fallback`, when they provably cover every platform. The default mode stays `binary` (scan the content): measured on the same image, an attached producer SBOM lost 54 to 82 % of the findings a content scan gives. The SBOM a scanner derives from a content scan is stored and is what every later re-check matches.
* **How a scanner gets its data.** Two ways, chosen per scanner: the content is streamed to it (the default: the scanner sees no repository and no credential; deduplicated by digest), or it is handed a reference by digest with a short-lived, pull-scoped credential and fetches itself (so Trivy can reuse layers it already scanned, and BDBA can fetch instead of receiving an upload). A long-lived secret never reaches a scanner; a registry that only knows static credentials falls back to streaming.
* **Access control stays the tenant model.** A usage and a rescoring belong to a tenant; roles are bound to subjects with tenant patterns; a rescoring without tenant is service-wide and needs a binding for every tenant. "A team's triage must not affect other teams" holds when each team's components are scanned under the team's own tenant (with the controller: `<cluster>/<namespace>`); a compliance team is bound to all tenants. Rules finer than tenants (by component, label or action) are an extension point: a pluggable authoriser evaluated after the role and tenant checks. No policy engine is added now.
* **Standard formats are the exchange formats.** Findings and assessments are exported as CycloneDX (with VEX `analysis`), OpenVEX and SARIF; VEX documents are imported as rescorings and SARIF as findings; sources that offer CycloneDX are read through it (BDBA's export is the source of its findings; Black Duck's report enriches them, because it leaves out states the proprietary list has). A rescoring carries the VEX justification code. The internal model is not replaced by a standard format: none of them carries scopes, tenants, due dates and history.
* **Data model terms.** *Evidence* is what a scanner delivered: its report as received, addressed by content, and the SBOMs. *Findings* are derived from evidence. An *advisory* (the description of a vulnerability) is stored once per content and referenced by the findings it applies to. An *assessment* is the verdict on a finding for a usage. *Generic data* can still be attached to components (the legacy metadata table).
* **Recorded as follow-ups, not built:** verdict rules as policy code (Rego or CEL over evidence, findings and assessments); an entity for agentic triage recommendations with their proof (the rescoring proposal endpoint is the starting point); a webhook-based integration with GitHub Advanced Security and CodeQL (SARIF import is the path it will use).

#### Service Landscape

```mermaid
flowchart LR
    subgraph clients [Clients of /api/v2]
        UI[Dashboard, embedded in the service]
        CTRL[OCM controller manager: ScanPolicy reconciler, poller, report writer]
        CI[CI, scripts, legacy Python clients]
        PUSH[scanners pushing reports]
    end
    KUBE[Kubernetes API: openreports.io Report and ClusterReport]
    STORE[(etcd with the OpenReports CRDs, or reports-server with its database)]
    KUBECTL[kubectl, Policy Reporter, other consumers of OpenReports] -->|get, list, watch| KUBE
    CTRL -->|write the reports of changed policies| KUBE
    KUBE --> STORE
    subgraph odg [odg binary - links no Kubernetes package]
        API[role api: /api/v2, legacy routes, auth, dashboard]
        SCHED[role scheduler: expansion, re-match waves, change feeds, summaries, maintenance]
        DISP[role dispatcher: worker goroutines per scanner]
        PG[(PostgreSQL)]
    end
    IDP[OIDC providers, incl. the cluster's service-account issuer]
    REG[(OCM repositories and registries)]
    subgraph scanners [Scanner services - one Deployment each]
        TRIVY[trivy-scanner]
        GRYPE[grype-scanner]
        LIC[license-scanner]
        BD[blackduck-scanner]
    end
    BDS[Black Duck server]
    UI --> API
    CTRL -->|PUT policy, poll summary revisions, read findings| API
    CI --> API
    PUSH -->|POST scan-reports| API
    API -->|verify tokens| IDP
    API --> PG
    SCHED --> PG
    DISP --> PG
    SCHED -->|versions, descriptors| REG
    DISP -->|content, first scan per digest only| REG
    DISP -->|POST /v1/scans, HTTP/1.1| scanners
    SCHED -->|GET /v1/capabilities, /v1/changes| scanners
    BD --> BDS
```

The same pipeline runs without the service: `ocm scan` composes the `scan` and `triage` libraries in one process.

#### Data Model

```mermaid
erDiagram
    scan_policies ||--o{ policy_resources : selects
    resources ||--o{ policy_resources : "is selected by"
    artifacts ||--o{ resources : "is used by"
    artifacts ||--o{ artifact_sboms : "one per source and platform"
    artifacts ||--o{ artifact_scans : "state per scanner"
    artifacts ||--o{ scan_tasks : "queued work"
    artifacts ||--o{ scans : "history, monthly partitions"
    artifacts ||--o{ findings : has
    findings ||--o| external_assessments : "the source's own triage"
    resources ||--o{ assessments : "effective state"
    findings ||--o{ assessments : "assessed per usage"
    resources ||--o{ resource_summaries : "counts per type and scanner"
    rescorings ||--o{ assessments : decides
    triage_policies ||--o{ assessments : "assessed under"
    scan_policies {
        text id PK
        text tenant
        jsonb spec
        bigint generation
        bigint expanded_generation
        bigint summary_revision
    }
    resources {
        bigint id PK
        text tenant
        text component_name
        text component_version
        text name
        bigint artifact_id FK
        text link_error
    }
    artifacts {
        bigint id PK
        text digest UK
    }
    findings {
        bigint id PK
        bigint artifact_id FK
        text type
        text datasource
        text key
        timestamptz resolved_at
    }
    assessments {
        bigint resource_id PK
        bigint finding_id PK
        text effective_severity
        date due_date
        uuid rescoring_id
        text triage_policy
    }
    rescorings {
        uuid id PK
        text tenant
        text scope
        text severity
        timestamptz revoked_at
    }
```

* **Artifact** (content, by digest): findings, SBOMs, scans and tasks hang here and are shared by everyone who uses the artifact.
* **Usage** (`resources`): one resource of one component version of one tenant. Assessments, summaries and history hang here.
* Further tables: `events` (append-only history, monthly partitions), `operations` (long-running work with progress and resume), `finding_lineage` (first discovery, never collected), `settings`, `users`, `refresh_tokens`, `oidc_flows`, `rate_limits`, `legacy_metadata`, `summary_marks`.
* Application code deletes only from `scan_tasks`, `oidc_flows` and `refresh_tokens`, and from `evidence` by retention only: with `retention.evidence` set, a document older than the setting that no row of `scans` and no scan state (`artifact_scans`) references.

#### Contract

* Two OpenAPI 3.0.3 documents are the source of truth: `bindings/go/scan/service/openapi.yaml` (scanner contract) and `bindings/go/kubernetes/controller/api/odg/v2/openapi.yaml` (`/api/v2`). Go code is generated with `oapi-codegen` into `zz_generated.oapi.go`.
* Transport is HTTP/1.1 and HTTP/2 with JSON bodies and multipart uploads.
* Typed OCM configuration: `odg.config`, `odg.client.config`, `scan.config`, `triage.config`, `telemetry.config` and one `<name>.scanner.config` per scanner, all `…ocm.software/v1alpha1`. Credential consumer identities: `PostgreSQL/v1`, `OIDCClient/v1`, `ODG/v1`, `BlackDuck/v1`.
* One custom resource kind `ScanPolicy` in `delivery.ocm.software/v1alpha1`. Findings are written as `Report` and `ClusterReport` objects of `openreports.io/v1alpha1` (types from `github.com/openreports/reports-api`); the chart ships neither their custom resource definitions nor reports-server.
* Dependency layering: the `scan` and `triage` depguard rules in `golangci.yml`.

## Pros and Cons of the Options

### [Option 1] Keep the Python system

Pros:

* No migration.

Cons:

* The problems of the context section stay: one Kubernetes object per scan, duplicate scans, no local scanning, a second configuration and credential model.

### [Option 2] Service-central Go rewrite

Pros:

* One pipeline for CLI and service; scanning scales with distinct digests.
* The service runs and is tested without Kubernetes.
* Assessment history survives the removal of any client, including the cluster.

Cons:

* A large rewrite with a data migration.
* New dependencies (pgx, the OpenTelemetry SDK, `oapi-codegen`, the OpenReports API types) and new public surface (a CRD kind, config types, a CLI command).
* PostgreSQL becomes a required component of a deployment.

### [Option 3] Operator with custom resources as the source of truth

Pros:

* Familiar Kubernetes model; `kubectl` shows everything, without a service API beside the cluster's.

Cons:

* Inventory and findings in etcd do not scale to the row counts involved, and status writes per finding or rescoring load the API server.
* Deleting a custom resource or a cluster would delete assessment data.
* `ocm scan`, CI and non-cluster clients would need a second path.

### Rejected alternatives inside Option 2

* **Per-task Kubernetes Jobs or custom resources** (the legacy `BacklogItem` model): one object per scan, claimed and scaled through the API server. Rejected for a PostgreSQL queue with `FOR UPDATE SKIP LOCKED` and goroutine workers. The 202 path of the scanner contract still allows a Job-backed scanner later without core changes.
* **An own aggregated API server for a read-only `kubectl` view** (built and removed again, see the decision log): one more Deployment, 80 MB of `k8s.io/apiserver` with the etcd client and CEL linked unused, an APIService whose unavailability degrades API discovery for the whole cluster, no watch, and a format no other tool reads. Rejected for OpenReports objects written by the controller manager, which every consumer of that format reads. Serving the group `openreports.io` from an aggregated API of ODG was rejected as well: the group belongs to the cluster, and to reports-server where that is installed.
* **`kubectl` plugin**: needs installation on every workstation, its own authentication against the service and cannot use Kubernetes RBAC. Rejected.
* **gRPC, protobuf or Connect contracts**: a second toolchain and no benefit for a contract whose large payloads are streamed file uploads. Rejected for OpenAPI over plain HTTP, which also keeps scanners in other languages trivial.
* **Valkey (or another broker) for the queue, rate limits or notifications**: a second stateful component with weaker transactional guarantees than the database the findings are committed to. Rejected; queue, token buckets and coordination records live in PostgreSQL, workers poll, and `LISTEN/NOTIFY` is not used.
* **sqlc, an ORM, a migration tool, a router, a CycloneDX library, `kin-openapi`**: rejected for hand-written pgx SQL, a small own migrator, `http.ServeMux` and minimal own CycloneDX structs.
* **Platform selection for multi-arch images**: rejected; a finding records the platforms it was seen on.
* **Converting Black Duck remediation states into ODG rescorings**: rejected; they stay external assessments so their origin, automation and history remain visible.
* **Per-namespace registry credentials forwarded from the `ScanPolicy`**: not built; repository access belongs to the service.

## Discovery and Distribution

* The work is done in ordered packages (P0 spike to P18 verification), one commit each. Every package re-aligns on this architecture before it writes code. A boundary that exists on `main`, a frozen contract, a package move or a new dependency changes only after confirmation.
* Libraries: `bindings/go/scan`, `bindings/go/triage`. CLI: `ocm scan component-version`. Service and scanner binaries and the reconciler live under `bindings/go/kubernetes/controller`; the chart deploys them when `odg.enabled` is set.
* Benchmarks with explicit budgets run in every package (`task bindings/go/kubernetes/controller:bench/odg`). A missed budget or a regression becomes a design change chosen from measured alternatives and is recorded in the decision log below.
* Existing data is migrated with `odg import-legacy`.

## Conclusion

ODG becomes a set of OCM libraries, a CLI command and a Kubernetes-free service that share one scan and triage implementation. Scans are content-addressed, assessment data is permanent, and every client, the Kubernetes controller included, uses the same OpenAPI contract.

## Decision log

One entry per design change accepted during execution, oldest first. Format: `- YYYY-MM-DD P<n>: <decision>. Why: <evidence>.`

- 2026-11-27 P0: Generated scanner-contract code lives in its own package `bindings/go/scan/service/v1` (`servicev1`); hand-written handler, client and remote adapter stay in package `service`. Why: the generated `Client`, `NewClient` and `Error` collide with the hand-written identifiers.
- 2026-11-27 P0: Generated routes are mounted with `HandlerWithOptions`, not `HandlerFromMux`, and handlers validate required fields, enums, ranges and defaults themselves. Why: `HandlerFromMux` cannot set the error handler (the default answers `text/plain`), and `oapi-codegen` v2.9.0 generates no validation.
- 2026-11-27 P0: A Go dependency is added by the package that first imports it, with `go get <module>@<version>` before `task tidy`; the scaffolding package adds none. Why: `go mod tidy` drops requirements no package imports, and tidy alone resolves the OpenTelemetry exporters to stale versions from the module graph.
- 2026-11-27 P0: The metric attribute `job` of `maintenance_last_success_timestamp` is named `task`. Why: a scraped label `job` collides with the Prometheus target label.
- 2026-11-27 P0: OpenTelemetry server spans are created by wrapping handlers registered inside a mux pattern; the Prometheus reader runs without scope and target info; otelhttp metrics drop `server.address` and `server.port`; histograms set explicit second-shaped buckets. Why: otelhttp v0.72.0 names spans `<METHOD> <r.Pattern>`, the Host header gives unbounded label cardinality, and the default buckets are millisecond-shaped.
- 2026-11-27 P0: The scanner client is HTTP/1.1 only; scanner servers still serve HTTP/2 to other clients. Why: under HTTP/2 with `DisableKeepAlives`, overlapping streamed requests fail sporadically with `net/http: cannot rewind body after connection loss` (go 1.27.4).
- 2026-11-27 P0: The scanner client has no retry layer; retries are the dispatcher's. Why: the default `bindings/go/http` client retries GETs five times on 429 and 503, longer than the 5 s capability timeout.
- 2026-11-27 P0: `store.Open` sets `RequireAuth = "!md5,!password"`; there is no md5 exemption. Why: a server requesting md5 makes pgx v5.13.0 panic in a pool goroutine under `fips140=only`; scram-sha-256 works in that mode.
- 2026-11-27 P0: ODG resolves credentials with unversioned identity types (`PostgreSQL`, `OIDCClient`, `ODG`, `BlackDuck`) once at startup; the session key identity is spelled `RSA/v1` exactly. Why: the credential graph canonicalises registered identity types to the unversioned form, logs a warning on every `Credentials/v1` result, and RSA has no registered identity scheme.
- 2026-11-27 P0: SBOMs are not portable between scanners. Grype scans content itself and re-matches its own stored SBOM (`sbomFrom: ""`); `sbomFrom: trivy` stays for the licence scanner and Black Duck; a driver's content scan and the re-match of the SBOM it returned must give the same findings (asserted by `scantest`). Why: Trivy finds 136 vulnerabilities in an image's content and in its own SBOM, 76 in Grype's SBOM and 62 in the image's buildkit SPDX attestation; Grype finds 249 in content and 62 in Trivy's SBOM.
- 2026-11-27 P0: The default scan mode is `binary`; `sbom` and `sbom_with_binary_fallback` stay as explicit opt-ins (user decision). Why: a producer SBOM attestation gives Trivy 62 findings where the content gives 136.
- 2026-11-27 P0: gRPC code linked through the official OTLP/HTTP exporters is accepted; no hand-written exporter is built, and ODG's own contracts stay plain HTTP and OpenAPI (user decision). Why: the exporters bring `google.golang.org/grpc` into `go.mod` as an indirect module and link about 66 unused gRPC packages (about 0.5 MB) into every binary importing `internal/odg/telemetry`; the manager and the CLI never import that package.
- 2026-11-27 P0: Vulnerabilities without a CVSS score are reported, categorised by the scanner's severity literal (user decision). Why: 5 of 220 vulnerabilities in real Trivy output (new CVEs, `GO-…` ids) carry only a severity; the legacy behaviour dropped them.
- 2026-11-27 P0: Black Duck uses one project (`projectName`, default `odg`) with one project version per artifact digest, and the per-platform SBOMs of a digest are merged into one document before upload (user decision). Why: licences may cap the number of projects, Black Duck attributes nothing to platforms, and several scans per version can be unmapped by Scan Auto-Unmapping.
- 2026-11-27 P0: Black Duck readiness is checked per scan (`bom-status/<scanId>`); a remediation counts as automated when its comment matches `automatedCommentPatterns`, it was never edited, or its last editor is one of `systemUsers`; remediation edits by people reach ODG only with the resync; the Vulnerability Update report is not built. Why: vendor documentation and samples show that version-level `bom-status` is not a safe signal and that notifications announce only added or removed vulnerabilities; no server was reachable, so the opt-in real-server test must confirm it.
- 2026-11-27 P0: Trivy's database refresh downloads into a staging directory and renames into place; every invocation passes `--skip-db-update`, `--skip-java-db-update`, `--skip-version-check`, `--disable-telemetry` and an explicit `--timeout`; platform and manifest digest come from the index descriptor. Why: `--download-db-only` on the live cache directory does nothing until 24 h after the database build, Trivy's own timeout defaults to 5 min, and neither Trivy nor Grype reports a platform.
- 2026-11-27 P0: The aggregated API registers the same Go types under the external and the internal group version and builds the OpenAPI definition namer from a second, external-only scheme. Why: the prototype on `k8s.io/apiserver` v0.37.2 works without conversion code, but a shared scheme publishes `__internal` in the spec.
- 2026-11-27 P1: `tools:oapi-codegen/generate` skips a contract directory without `oapi-codegen.yaml` and does not use a task `dir:`. Why: the contracts arrive in later packages, and Task creates a missing task directory.
- 2026-11-27 P2: The resource download extracted from the deployer (`internal/download`) sends an access type that is not repository-local to the resource plugin (user decision). Why: on `main` every remote access failed with `unsupported type` and the plugin branch was unreachable, although the code documents that remote accesses go through the plugin manager; ODG downloads OCI images through this function.
- 2026-11-27 P2: `download.Resource` and `download.ResolveCredentials` take a `credentials.Resolver` instead of the generic config; a nil resolver or `credentials.ErrNotFound` means anonymous access. Why: the service holds one credential graph for the process and downloads on a hot path, and the CLI and the controller already treat a missing credential as anonymous.
- 2026-11-27 P2: `repository.ErrSBOMNotFound` is added and matched by every discovery error that means "nothing attached", with unchanged messages; the discoverer interfaces document it (user decision). Why: the not-found sentinels live in an internal package, so no caller could tell an unattested image from a registry failure, and the fallback mode would fail on plain images.
- 2026-11-27 P2: With complete coverage requested, discovery has three outcomes: every platform covered, partial coverage (`IncompleteSBOMCoverageError`), or nothing attached (`ErrSBOMNotFound`). Why: provenance-only attestations, the buildx default, are "no SBOM", not "incomplete coverage".
- 2026-11-27 P2: `setup.LoadConfigFiles` concatenates the entries of the files in order instead of calling `genericv1.MergeConfigs`. Why: `MergeConfigs` drops nested generic configurations with a warning, which would change the behaviour of a single `--ocm-config`.
- 2026-11-30 P3: A vulnerability's CVSS score is a nullable value and the CycloneDX parser returns the number of entries it skipped. Why: an unscored finding must not read as a score of 0.0; 4 of 5 unscored vulnerabilities in real Trivy output have no rating at all and can only be counted.
- 2026-11-30 P3: For an SBOM target a scanner returns one result per part, or exactly one result without a platform. Why: Black Duck keeps one bill of materials per digest and attributes nothing to platforms.
- 2026-11-30 P3: The scanner client decodes answers from the stream and keeps finding data, SBOM documents and source payloads as raw JSON. Why: on a 50 MiB report that takes 72 ms and 107 MiB against 432 ms and 441 MiB with maps (benchmark B6).
- 2026-11-30 P3: The scanner client distinguishes an HTTP answer (`*service.Error`), no answer (`service.ErrNoAnswer`), the caller giving up, and a failing content source (`service.ErrContent`). Why: the dispatcher repeats a scan without counting the attempt only when no answer arrived; a timeout or a broken download must count.
- 2026-11-30 P3: The scanner handler releases its slot and removes the upload before it writes the answer. Why: a sequential caller otherwise receives 429 for its next scan while the handler is still cleaning up.
- 2026-11-30 P3: OCI layout root selection follows the oci binding (`oci/tar.TopLevelArtifacts`). Why: layouts written by OCM list the root index together with every manifest below it.
- 2026-11-30 P3: Uploaded content and archive extraction have no default size limit; `ocilayout.WithMaxBytes` exists as an opt-in. Why: the plan names no limit and a default would reject legitimate large images; the scanner's temporary volume is the bound.
- 2026-11-30 P4: A resource carries its artefact kind (`resource`, `source`, `runtime`); filters and rescoring scopes of scope artefact and single honour it. Why: the legacy configuration restricts finding types such as CodeQL to sources and Diki to runtime artefacts, which would otherwise never be assessed for uploaded or imported findings.
- 2026-11-30 P4: A stored triage policy is hashed over its canonical document and read back unchanged; built-in defaults are added only when a policy is created. Why: a later library version must not change the hash of an unchanged stored policy.
- 2026-11-30 P4: Allowed processing times are stored as `"<seconds>s"` and emitted to the UI as a number of seconds; a bare number read from configuration means days. Why: the legacy configuration and the legacy `/features` route use these two forms.
- 2026-11-30 P4: Rescoring scope `single` also binds the component version, and `severity` stays in stored finding data. Why: both are the legacy rules; categorisation of every non-vulnerability finding reads the severity.
- 2026-11-30 P4: No rescoring index is built; `Assess` takes the candidate list. Why: 1 000 candidates cost 5 µs, 13 µs when all apply, against a budget of 20 µs.
- 2026-11-30 P5: Configuration file loading and filtering live in the Kubernetes-free package `internal/ocmconfig`. Why: importing `internal/setup` for two functions linked 375 Kubernetes packages into the scanner binary (85 MB against 31 MB).
- 2026-11-30 P5: The Trivy scanner adopts databases found in its cache directory and refreshes them when due; a refresh downloads into a staging directory and swaps per database. Why: a restarting pod would otherwise download about 1.1 GiB each time, and an in-place update is a no-op for 24 hours.
- 2026-11-30 P5: Platforms of one artifact are scanned one after the other; no `platformConcurrency` setting is added. Why: two at a time is 1.7 to 2.0 times faster but needs 2.0 times the memory, above the limit of 1.5 (benchmark B13); the slowest full scan took 1.7 s.
- 2026-11-30 P5B: The Grype driver scans content in two runs: one for the inventory, which becomes the stored SBOM, and one that matches that inventory and gives the reported findings. Why: Grype's match of its own SBOM is a superset of its content scan (323 against 262 findings on one image), and a content scan and the later re-match must agree.
- 2026-11-30 P5B: Scanner driver configurations share one `server` section type (`scan/spec/server/v1alpha1`). Why: four drivers would otherwise repeat the type and its validation.
- 2026-11-30 P5B: The licence scanner splits every licence string as an expression and drops placeholders such as `NOASSERTION`. Why: real SBOMs carry compound strings in name fields, and a policy on `GPL-.*` must see `GPL-2.0-or-later` inside them.
- 2026-11-30 P5B: Every path the driver kit hands to a tool is absolute. Why: Grype given a relative directory under a symlinked path read files outside it.
- 2026-11-30 P6: A local `ocm scan` with Trivy requires only the vulnerability database; a scan that needs the Java index database fails with a message naming `--java-db` (user decision). Why: the Java database is a 1 GiB download most local scans never need.
- 2026-11-30 P6: The scanner contract requires scanners to ignore request members they do not know, and handler and client validate a report with one shared function. Why: rejecting unknown members would let any later optional member break deployed third-party scanners; a report shape checked only by the conformance suite let a non-conforming scanner put findings on the wrong platforms.
- 2026-11-30 P6: The exported API of `bindings/go/scan` and `bindings/go/triage`, their configuration field names and `scan/service/openapi.yaml` are frozen after the hardening that followed an audit against the remaining consumers. Why: later packages build on them; a change now needs reconfirmation.
- 2026-11-30 P6: The Trivy driver stops being ready when its vulnerability database is older than `dbMaxAge` (120 h, the limit Grype applies itself). Why: a service whose refreshes keep failing must not answer with a stale database indefinitely.
- 2026-12-01 P6: The scanner handler reads an upload to the end of the request body before it scans. Why: the HTTP server cancels a request's context when the caller goes away only once the body is read to its end; without that a scan ran on, holding its slot, for a caller that had given up (found as an intermittent test hang under load).
- 2026-12-01 P7: Every store method exists once and runs on the pool or inside a caller's transaction (`InTx`); no method takes a transaction argument. Why: the planned mix hid which invariants were atomic.
- 2026-12-01 P7: A policy expansion is claimed with a lease, not a row lock held for its duration. Why: the lock would block every scan commit and every update of that policy and deadlock with one transaction per version.
- 2026-12-01 P7: A request for a task that is running is remembered (`rerun`) and the task runs again when it finishes. Why: a content scan in flight when a re-match wave is enqueued would otherwise miss that wave.
- 2026-12-01 P7: Storing a policy that equals the stored one changes nothing, and summary revisions are assigned in commit order. Why: the controller puts its policy on every reconcile, and a poller reading "since revision n" must not miss a revision committed late.
- 2026-12-02 P7: Writing paths of the store follow one documented lock order (policy, resources, artifacts, triage lock, lineage, assessments, tasks, operations, revision lock, summary marks), and a transaction is retried up to three times on a deadlock. Why: the first order allowed three deadlock cycles between scan commits, finding deletion, uploads and enqueues, each of which would have lost a report.
- 2026-12-02 P7: Summary dirty marks live in their own table with a sequence; the summariser claims by lease, computes without holding locks and clears a mark only if it is unchanged. Why: a summariser holding policy row locks stalled every scan commit behind it.
- 2026-12-02 P7: Every path that ends or changes a task marks the affected policy summaries dirty, also for an unchanged report. Why: a summary otherwise kept `pending > 0` after a re-match wave drained; cost 0.27 ms per unchanged commit (1.53 ms to 1.80 ms, budget 3 ms).
- 2026-12-02 P7: Re-match waves and the staleness count use an artifact's last successful scan, not its last status. Why: an artifact whose latest scan failed would never be matched against new vulnerabilities again.
- 2026-12-02 P7: Events are visible by what they are about: through the resource, through a visible usage of the artifact, or through their tenant. Why: filtering on the event's tenant alone exposed every tenant's finding history to principals that may see tenant-less uploads and hid a tenant's own.
- 2026-12-02 P7: Triage policy activation keeps batches of 5 000 pairs. Why: the missed budget (18 000 pairs per second) came from an enumeration that rescanned and a sequential lineage lookup; fixing both gives 45 000, more than the larger batch alternative (34 000).
- 2026-12-02 P8: The parts of the service are components registered with the shared runtime (`server.Registration`), each contributing routes, a loop or a readiness check; a configured role without a component fails `odg serve` at start. Why: scheduler, dispatcher, API, auth, legacy routes and UI land in separate packages and must not change the runtime.
- 2026-12-02 P8: The scanner client ignores the overall `timeout` and `responseHeaderTimeout` of `http.config`. Why: a scan cut by a transport timeout looks like "no answer" and would be repeated without counting an attempt, forever; the dispatcher bounds a scan with its own deadline.
- 2026-12-02 P8: The service binary links no Kubernetes package (user decision): plugin-manager construction, blob cache and credential graph live in `internal/ocmplugins`, component traversal in `internal/discovery/componentgraph`; `internal/setup` keeps its functions and adds the Helm digest processor for the controller. Why: the service uses no Kubernetes client but linked 489 Kubernetes packages (136 MB against 68 MB); the manager registers the same plugins as before.
- 2026-12-02 PB: The Black Duck driver refuses SPDX parts, keeps Black Duck's vulnerability name as the finding id with the related id as alias, treats a remediation without an update date as automated and follows links only on the configured host. Why: the merge is CycloneDX only; the key must not change when a CVE is linked later; a state that cannot be told to be a person's decision is not accepted as one; the bearer token must not reach another host. Verified against a fake server only.
- 2026-12-02 P10: Summary counts (`scanned`, `pending`, `failed`) are counts of resources, and pushed scan reports are accepted only for scanner names configured in `scan.config`. Why: a task of a shared artifact would otherwise be counted once per usage; a complete report under an unknown name would resolve every finding of that datasource.
- 2026-12-02 Tenancy (user decision): A usage (one resource of one component version) belongs to exactly one tenant; the same resource selected by two tenants is two usages with their own assessments, summaries and history. Findings, SBOMs, scans and tasks stay with the artifact and are shared. A rescoring applies to the usages of its tenant; one without tenant applies to all. Why: an API review showed that with one shared assessment a tenant's triage decision changed what another tenant saw, and its comments were readable there. Writes on shared things (pushed reports, queue changes) need a role that covers every tenant concerned.
- 2026-12-02 P10c: Per-usage summaries are kept in a table (`resource_summaries`) recomputed inside every transaction that assesses, instead of being aggregated at read time. Why: listing resource reports for 50 concurrent readers took 348 ms at the 95th percentile against a budget of 150 ms; it takes 97 ms now, at 0-5 % cost on the write paths.
- 2026-12-02 P9: A scanner that only reads SBOMs waits while its source scanner still has an open task for the digest, and is skipped otherwise. Why: the planned rule ("no scan row yet") never ends when the source scanner is not selected for the artifact, and skipped too early after one failed attempt.
- 2026-12-02 P11: Roles are matched against the configuration on every request, not taken from the session token. Why: a removed role binding must not live on in tokens already issued.
- 2026-12-02 P13: The ScanPolicy reconciler sets conditions itself and emits an event only when the Ready reason changes; the shared status helpers emit one per call. The repository specification of the referenced object is rewritten to the type names the service accepts.
- 2026-12-02 P15: The importer reads the legacy table in three keyset passes (rescorings, scan information, everything else). Why: it keeps the store's lock order inside each batch and makes the first assessment of an imported finding the final one. Legacy metadata ids are SHA-256 of the odg-core key (BLAKE2s is not an approved algorithm here).
- 2026-12-02 Reviews (user decisions): (1) `ScanPolicy` is not part of the aggregated `edit` role and the service gets an allow-list of registries per tenant (default: everything). Why: the service downloads with its own credentials, so whoever may create a policy can read the package inventory of anything the service can pull. (2) In `ScanPolicy`, `interval` is how often versions are resolved, as on `Component` and `Repository`; scanning again is `rescanInterval`. (3) A browser session ends 24 hours after its OIDC login (`auth.sessionMaxAge`); a replayed refresh token or a logout ends all sessions of the user. Why: with a refresh token renewed at every use a session never ended, also for a user disabled at the identity provider.
- 2026-12-02 Reviews (orchestrator): every OIDC provider has its own callback address `/auth/oidc/callback/<provider>` (a hostile configured provider could otherwise obtain codes of another); a policy's origin carries the cluster's UID and a put from another cluster with the same cluster id is refused.
- 2026-12-02 PT-B/PT-C: A policy's id, tenant and origin are tied (tenant empty, one label, or `<cluster>/<namespace>`; the id starts with the tenant), so no id can belong to two tenants. The registry allow-list is checked per usage before the usage is linked to an artifact, and a usage whose tenant loses the permission later is unlinked at the next expansion. Why: linking is what gives a tenant the findings and SBOM of an artifact; a check at download time alone would hand them over as soon as another tenant had the same digest scanned. A refusal by the allow-list answers 422, a missing role 403, so a client can tell what will never succeed from what an administrator can grant.
- 2026-12-02 PT-B3: A scanner that reads the SBOMs of another reads them once more before it concludes that none are coming. Why: "is an SBOM stored" and "is the source's task still open" were two statements, and the source's commit between them made the dependent scanner give up (a test hung on it once under load; the new test reproduced it three times out of three).
- 2026-12-02 PT-B5: The OIDC login flow is kept in a sealed cookie instead of a database row. Why: an unauthenticated request to the login address could otherwise grow the database without bound. One login per flow is still enforced by a record written in the login transaction.
- 2026-12-02 PT-C: `ScanPolicy` (API) carries `expanded_generation` and `summary_generation`; the custom resource is Ready only when both reached its generation. Why: after a spec change the service answered with the summary of the old spec, and the object showed Ready for results it did not have yet.
- 2026-12-02 P16: The aggregated API reads the reports of namespace N by tenant `<clusterID>/N`, never shows a report of another cluster, and answers an upstream authorisation failure as an internal error naming the cause (not Forbidden, which would send the reader looking for a missing Kubernetes role).
- 2026-12-02 P17/LF-K: A Kubernetes cluster's service-account issuer is accepted as a provider that issues tokens only (its discovery document has no login endpoints), and the manager presents a projected token with its own audience (`odg.clientAudience`). Why: the token mounted by default has the kube-apiserver as audience, so the service would have received tokens the kube-apiserver accepts.
- 2026-12-02 LF-R: Scanners are selected by what they last declared, kept in the database; a first or changed declaration makes every policy due. Why: a scanner that answered seconds after a policy was expanded got no task until the next expansion, and a memory of one scheduler process would not survive its restart.
- 2026-12-02 P18: The Black Duck change feed's cursor is the later of the read time and the newest notification. Why: with the notification time alone the newest notification stayed inside the overlap window for good and its artifact was read again at every feed round (601 re-reads in 601 rounds, 11 after the change). The overlap must exceed the clock difference to the server.
- 2026-12-03 WB (user decision): Triage decisions made in ODG are written back to the source of a scanner that keeps a triage state of its own (Black Duck, BDBA); this reverses "ODG never writes remediation states back". A finding's state at the source is a decision only when every usage of its artifact, of every tenant, has the finding rescored to the same status under the triage policy in force (its `writeback` section, part of the policy hash), and the source's undecided state otherwise; only a change of that desired state is written, never a difference a person made at the source; nothing is written unless `scan.config` enables it for the scanner, the scanner declares it and the policy maps the source. The dispatcher works the write-backs off in a queue lane of their own, one worker per scanner and process, with the retries of the queue, and reads the artifact again after a write. Why: a source holds one state per artifact and finding for everybody, so anything short of unanimity would carry one tenant's decision to another tenant through the source; writing on change only keeps the service from fighting the people who edit there; a lane of its own keeps a write from waiting behind, or being merged with, a scan of the same artifact.
- 2026-12-03 BDBA (user decision): Black Duck Binary Analysis is a fifth scanner behind the scanner contract (`bdba`, off by default): it analyses the content of every platform, keeps one BDBA product per artifact digest and platform so that a digest it already holds is read and not uploaded again, reports vulnerabilities and licences with BDBA's own triages as external assessments, and hands back a minimal SBOM per result so that a later re-read is a `match` task without a download. Component corrections at BDBA (changing a package's version or licence) are not built. Why: content-addressed like every other scanner, it needs no change to the contract, the store or the API; its REST calls are taken from the legacy client and verified against a fake server only.
- 2026-12-03 OpenReports (user decision): OpenReports is the Kubernetes reporting format, and the aggregated API server (`odg-apiserver`, `scan.delivery.ocm.software/v1alpha1`) is removed with its image, chart objects, `openapi-gen` tooling and the `k8s.io/apiserver` dependency; this supersedes the entries of P0 and P16 about it. The controller manager writes `openreports.io/v1alpha1` `Report` objects per scanned resource and one `ClusterReport` about the scanners, in the reconciliation that sees a new summary revision; it reads the findings through `/api/v2` and nothing from the database. Why: reports in the format Kyverno, Trivy Operator and Falco write are read by the tools that exist for it, and their storage (etcd or reports-server) is the cluster's choice; an own read-only group was one more Deployment and an APIService the availability of the cluster's API discovery depended on. Measured in the test environment for a resource with 1200 findings: a change of one finding reads the findings in three pages of 500 and writes one of three report objects; an unchanged summary revision reads and writes nothing.
- 2026-12-03 Evidence store (user decision on the ADR review): What a scanner delivered is kept as the evidence of its scan: the report in the form of the scanner contract, in its canonical form (the bytes a scanner service of this module answers with), compressed and addressed by its SHA-256; the SBOM documents a report carries are documents of their own that the stored report names by digest. Evidence is stored when a report says something else about the findings than the one before it; a scan whose report says the same references the evidence of the scan that last changed something and writes nothing more. `GET /api/v2/scans/{id}/evidence` returns the document with its digest, `Scan.evidence_digest` names it. `retention.evidence` (default: keep forever) removes evidence that is older and that neither a scan of the history that is kept nor the last report about an artifact references: `evidence` is the fourth table application code deletes from, after `scan_tasks`, `oidc_flows` and `refresh_tokens`, and only maintenance deletes from it. Why: findings are derived data and must be checkable against what was delivered; a re-match wave delivers the same findings with other times for every tracked artifact every few hours, so storing per report would store every report again and again, while the comparison the commit already makes costs nothing more (an unchanged commit of 200 findings stays at about 2 ms and writes no evidence row; a report of 200 findings is 98 kB, 4.5 kB stored, and costs the commit that stores it about 1.5 ms of 29 ms).
- 2026-12-03 Standard formats in the service (user decision on the ADR review): An export (`exportScanPolicy`, `format=cyclonedx|openvex|sarif`) is always of one scan policy, optionally one resource of it: triage is per usage and VEX per product, so only the usages of one policy of one tenant give a document that does not contradict itself. It is read in one database snapshot and built by `triage/exchange`; the libraries build and encode a document as a whole, so an export is bounded (50000 findings, 2 at a time; measured 2.3 kB input, 1.2 to 2.0 kB document and 1.1 to 3.8 kB text per finding). VEX documents are imported per scan policy (`importVEX`): statements are matched to stored findings by `triage/vex`, the rescorings belong to the tenant of the policy with the scope the caller gives (default `single`), carry the origin `vex` and the caller as author, and one that is in force and says the same is not created again. SARIF logs of external tools are pushed with an operation of their own (`ingestSARIF`) and committed like a pushed report under a configured scanner name; `scan.config` entries without endpoint name scanners that only push (never asked, never dispatched, listed with `push_only`), and the built-in triage policy gains `finding/sarif` (a new default policy hash, to be put in force explicitly). The evidence of such a scan is the report the log was turned into, not the log.
- 2026-12-03 Justification and report revision: A rescoring carries an optional VEX justification, accepted only with a severity of value 0 and answered with the finding it decides. A resource report carries a `revision` that changes with everything a reader of the resource and its findings can see and with nothing else (not with a scan that reports what the one before it reported): a hash over counters the store keeps where the change happens (assessment runs per usage in `resource_summaries.revision`, the last changed scan per scanner, changes of findings without a report in `artifacts.revision`) and the failed tasks. It replaces the summary revision as the signal for republishing a resource, which did not move for a rescoring that changed neither a count nor the worst severity.
- 2026-12-03 Fetch by reference (user decision on the ADR review): A scanner that declares the target kind `reference` and whose entry in `scan.config` says `fetch: reference` is told where content is instead of being sent it: an OCI reference by digest or an HTTPS URL with the digest of its content, and where the content is not public a bearer token; it fetches by digest and fails on a mismatch. A reference is handed out only when the digest to fetch by is the digest the artifact is identified by, the tenant may read the location, and the scanner would authenticate with nothing or with a token the registry's own token service issued whose claims allow pulling that one repository and nothing else and that expires within an hour; in every other case (a registry that only knows static credentials, an opaque or wider token, content stored with its component version) the content is sent as before, with the reason in the details of the scan and on a counter, and a login never reaches a scanner. Trivy does not pull the image itself: Trivy 0.76.2 scanned a layer whose bytes did not match the digest in the manifest without an error, so the scanner kit fetches and verifies every blob (and every layer's diff id, by which Trivy keys its cache) and Trivy reads the layers it does not know yet from the fetched layout and the others from its layer cache. Why: sending a 100 MB image again for every new version that changes one layer was the regression the review named; fetched by reference a second image that shares its layers took 0.12 s and 12 kB instead of 1.2 s and 103 MB. BDBA does not fetch: what its fetch call does with a token is not documented publicly.
- 2026-12-04 Report trigger: A scan policy's `summary_revision` follows the revisions of the resources it selects: the summariser stores a digest over `(resource id, revision)` of the selected usages (`scan_policies.summary_resources`) and a different digest gives a new revision even when the summary itself is equal. Why: the controller publishes OpenReports reports when the summary revision moves, and a rescoring that changes neither a count nor the worst severity (another severity among several, a due date, a justification) left the published result stale until some other change. An unchanged re-match does not change the digest, so the controller looks and reads no finding. Cost: one set-based read per save (17.5 ms for a policy of 5 000 usages), nothing on the poller's request.
- 2026-12-03 Reports that are gone: What a `ScanPolicy` says about its reports (`ReportsPublished`, `status.reportsRevision`) is believed only together with what the running controller manager has seen for itself. A manager compares the reports of every object with the resources of its scan policy when it starts, when the cluster answers for the OpenReports API again after it did not, and when the reports changed their store; and every 10 minutes it lists the metadata of all its reports once and counts them against what it published, which bounds how long a report somebody deleted stays missing: 10 minutes and one poll. Chunk 0 of a resource names the number of its reports (annotation `reports.delivery.ocm.software/reports`), so that every missing report shows in metadata: the comparison costs one metadata list and one page of resource reports per policy, reads no finding and writes nothing while every report is in place, and reads and writes only the resources whose reports are missing otherwise. While reports are known to be missing, and while they are due for comparison and the service cannot be asked, the condition is `Unknown` with the new reason `Unverified`. Why: after a restart of the node, reports-server came back with an empty database (the PostgreSQL chart it bundles mounts no volume at its data directory when persistence is off) and the restarted manager took the status of the objects for the state of the store, so that no report was published again until a revision moved; a change of store was only noticed by a manager that had seen the store before. Rejected: an informer on reports (it caches every report and does not start without the API) and a requeue timer per object (a put and two reads per policy and interval, where one list serves all policies).
- 2026-12-04 B16 `queryFindingsOfTenant` (budget miss at tier l, 149 to 155 ms against 150 ms): Measured on the seeded databases, statement at saturation (16 connections, m / l): base 29.1 / 29.4 ms; the listed alternatives do not help: justification by a join on `assessments.rescoring_id` 29.9 / 33.5 ms, justification stored on the assessment row 28.8 / 29.1 ms, the advisory by a join 30.1 / 30.3 ms (the justification subquery is one probe with a NULL key for almost every row and costs about 1 %). What dominated: the text of the advisory the database sent with every finding of a page (about 15 %), one probe of the usage per assessment the page walk looks at to decide the tenant (about 10 %, the tenant reader only), planning per call (about 7 %). Adopted, both inside the store: (1) a list of assessments by scan policy decides visibility once, on the policy row, because a policy references usages of its own tenant only (`SetPolicyResources` refuses others with `ErrOtherTenant`, the tenants of policies and usages never change); a list without a policy probes every usage as before. Alone it gave 0.95 (m) and 0.92 (l) of the base p95 in alternating API runs, which is not safely below 140 ms at l. (2) The lists of assessments return the reference to the advisory of each finding and read the advisory rows, which are written once and never changed, through a cache per store bounded by entries and bytes (65 536 entries, 64 MiB), read by id from the database where it does not hold them and never used or filled by a transaction that writes. Both together: 0.79 to 0.83 (m) and 0.75 (l) of the base p95 for the tenant reader, 0.82 to 0.87 for `queryFindings`, on a machine that was not quiet; to be measured again at the gate. Not built, next levers if needed: reading the tenants of rescorings off their index in `ListTenants` (1.2 ms per request of a non-admin principal at l), and planning the detail part of the list once.
- 2026-12-04 Rescorings are in force once: `createRescorings` and the VEX import create a rescoring only when none is in force that says the same (same tenant, origin, finding type, subject, scope and what it binds, severity, comment, justification, allowed processing time and due date); the look and the creation happen under the exclusive triage lock every creation takes first, so of two requests at the same time one creates. `createRescorings` keeps its one successful answer, 201, and names the ids of the entries that were in force already in the new member `existing`. Why: the dashboard creates through `/api/v2` since it sends justifications, and a button pressed twice or a request repeated left two rescorings; the legacy route had skipped such a one. An import of history (`CreateRescoring`) still stores every decision.
