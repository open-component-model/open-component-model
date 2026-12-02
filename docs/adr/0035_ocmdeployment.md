# OCM integrations for Flux and Argo CD

* **Status**: proposed
* **Deciders**: OCM Technical Steering Committee
* **Date**: 2026-12-02

Technical Story: OCM needs a simple entry point for delivery. This ADR defines OCM-backed `HelmRelease`,
`Kustomization`, and `Application` resources with their engine's native fields and an inline OCM source.
One controller resolves and verifies the component version, localizes its images, and renders the native
Flux or Argo CD objects. The GitOps engine remains responsible for deploying workloads.

## Context and Problem Statement

Deploying a Helm chart or kustomization from an OCM component today needs an orchestration layer (a
Kro `ResourceGraphDefinition` or a Crossplane Composition) that wires `Resource`, `OCIRepository`, and
`HelmRelease`/`Kustomization` objects plus localization and configuration. A definition is reused by
small instances, but someone has to write one per chart or component shape: the
[`helm-configuration-localization`](../../bindings/go/kubernetes/controller/examples/helm-configuration-localization/rgd.yaml)
example needs about 120 lines for one chart and one image, and every further image adds a `Resource` and a
hand-written mapping onto the chart's values paths. The platform also has to run Kro or Crossplane.

## Decision Drivers

* Deploying a chart or kustomization from a component takes one object, without a hand-written
  definition per chart or an extra orchestration layer.
* Users write the engine fields they already know, validated at admission.
* OCM owns only component resolution and verification, and localization. Flux and Argo CD own fetching
  and deploying.
* A deployment creates only the native objects a hand-written setup has; no intermediate OCM objects
  with their own status and readiness.
* Images are localized after transfer from data in the signed component version, without hand-written
  mappings, and pinned to their digests where the chart allows it.

## Considered Options

1. **Status quo**: `Repository`, `Component`, and `Resource`, wired to Flux by a Kro or Crossplane
   definition (optionally shipped in the component and deployed through a `NamespacedDeployer`).
2. **CEL-chained single CR**: one resource whose spec chains CEL functions that create child CRs.
3. **Typed engine-neutral CR**: one versioned spec exposing a curated subset of Flux and Argo CD fields.
4. **Thin wrappers over generated OCM CRs**: one CR per engine object that generates `Repository`,
   `Component`, and one `Resource` per deploy, configuration, and image resource, and passes the engine
   spec through as untyped JSON (`template`, `sourceTemplate`).
5. **Engine-shaped CRs with an integrated reconcile loop**: one CR per native engine object, typed with
   the engine's Go types, whose source carries the OCM coordinates; one reconcile loop resolves,
   verifies, localizes, and renders the native objects.

## Decision Outcome

Chosen option 5, engine-shaped CRs with an integrated reconcile loop.

Justification:

* The CR reads like the engine object the user would write, with an inline OCM source. Native delivery
  fields remain typed and validated at admission, unlike option 4's `template`; there is no separate
  engine-neutral vocabulary for them as in option 3.
* The OCM value-add runs in one reconcile loop on library calls (resolution, verification, download),
  so one deployment has one status. Option 4 spread it over N child CRs, each with its own readiness that
  the deployment had to aggregate.
* One CR replaces a hand-written definition per chart (option 1), with plain Kubernetes types instead of
  the CEL dialect of option 2.

The integration controllers are part of the OCM controller manager. Flux and Argo CD are independently
enabled through manager flags; enabling one does not require the other's native CRDs.

### API

Three namespaced CRs, distinguished from each other and the native objects by their API group:

| OCM API group (`v1alpha1`) | Kind | Renders | Source difference |
| --- | --- | --- | --- |
| `flux.delivery.ocm.software` | `HelmRelease` | `helm.toolkit.fluxcd.io/v2` `HelmRelease`; helm-controller generates its `OCIRepository` | Flux chart template with OCM `url` and `ref`; no `chartRef` |
| `flux.delivery.ocm.software` | `Kustomization` | `kustomize.toolkit.fluxcd.io/v1` `Kustomization` and `source.toolkit.fluxcd.io/v1` `OCIRepository` | Inline `source` instead of `sourceRef` |
| `argocd.delivery.ocm.software` | `Application` | `argoproj.io/v1alpha1` `Application` | OCM coordinates in `source.repoURL` and semver selection in `source.targetRevision` |

Every other field of `HelmReleaseSpec` or `KustomizationSpec` is part of the CR's spec, with Flux's own Go
types, and is copied to the rendered object unchanged; the controller only merges localization into
`values` (Helm) or `images` (Kustomize).

`HelmRelease.chart` mirrors Flux's `HelmChartTemplate` (Flux 2.10) with `kind: OCIRepository`, from which
helm-controller itself generates the chart's `OCIRepository`:

| Field | Meaning |
| --- | --- |
| `kind` | `OCIRepository`, the only supported kind. Required; Flux's default `HelmChart` is not applied. |
| `metadata` | Labels and annotations for the generated source, as in Flux. |
| `spec.url` | The OCM source, replacing Flux's string `url`: `repositorySpec`, `component`, `resource` (a `ResourceID` as in `Resource.spec.resource`, so an identity plus an optional `referencePath`; default `{byReference: {resource: {name: chart}}}`, applied only when `resource` is unset), `verificationPolicy` (`Always` by default, as in `Resource`), and `ocmConfig` (credentials and signature verification, from objects in the CR's own namespace only). |
| `spec.ref` | Replaces Flux's OCI `ref`: `semver` (an exact version or a range) and an optional `semverFilter`, selecting the component version. The newest match wins; there is no downgrade protection, as with Flux's own `ref.semver`. |
| `spec.*` | The other `OCIRepositorySpec` fields of Flux's `HelmChartTemplateSpec` (`interval`, `secretRef`, `insecure`, `provider`, `verify`, `layerSelector`, ...). The `HelmChart`-only fields (`chart`, `version`, `sourceRef`, `valuesFiles`, `reconcileStrategy`) do not exist. |

`Kustomization.source` has the same shape: `kind` (only `OCIRepository`) and a `spec` of the same type as
`chart.spec`, with the default resource `kustomization`.

The source's `spec.interval` is also the interval at which the controller looks for new component versions.

```yaml
apiVersion: flux.delivery.ocm.software/v1alpha1
kind: HelmRelease
metadata:
  name: podinfo
  namespace: team-a
spec:
  chart:
    kind: OCIRepository
    spec:
      url:
        repositorySpec: {type: OCIRegistry, baseUrl: registry.example.com/ocm}
        component: ocm.software/podinfo
        # resource defaults to {byReference: {resource: {name: chart}}}
        ocmConfig:
        - kind: Secret
          name: ocm-credentials
      ref:
        semver: ">=6.9.0"
      interval: 10m
      secretRef: {name: registry-pull}
  interval: 10m
  releaseName: podinfo
  install: {remediation: {retries: 3}}
  values:
    replicaCount: 2
```

Typing:

* **Top level: Flux Go types.** The spec mirrors Flux's `HelmReleaseSpec` or `KustomizationSpec` field by
  field, with Flux's types, so admission validates them and `kubectl explain` documents them. A unit test
  fails when the vendored Flux API has a field the mirror lacks. The vendored Flux API is the supported
  floor (Flux 2.10.0); a field from a newer Flux release is unknown to the CRD until OCM bumps the
  dependency.
* **The source spec: Flux Go types** as well. Both CRs share one type that mirrors `OCIRepositorySpec`, with
  the OCM `url` and `ref` in place of Flux's.

Status carries the `Ready` and `SourceVerified` conditions plus `observedGeneration`, the resolved
component version, the deploy resource (identity, digest), the rendered source (kind,
name, pin), `effectiveOCMConfig`, and `appliedLocalizations[]`.

#### Argo CD Application

The Argo API mirrors the native `ApplicationSpec`, excluding multi-source `sources` and `sourceHydrator`.
It keeps `destination`, `project`, `syncPolicy`, `ignoreDifferences`, `info`, and `revisionHistoryLimit`.
It adds a positive `interval` for OCM version polling and typed `applicationMetadata` for labels,
annotations, and finalizers on the generated Application. Its name and namespace remain controller-owned.

`source.repoURL` has the same OCM coordinates as Flux's `url`; `source.targetRevision` has the same
component semver selection as Flux's `ref`. Exactly one of native `source.helm` or `source.kustomize`
must be set, even as an empty object. This selects the generator and defaults the OCM resource to
`chart` or `kustomization`. Only OCI sources are supported: `chart`, `directory`, `plugin`, `ref`,
`name`, and `tagPrefix` are not exposed. Helm uses `path: .`; Kustomize may select a subpath.

The rendered source is `repoURL: oci://...` and `targetRevision: sha256:...` when a manifest digest is
available, otherwise the supported OCI chart tag. Argo fetches the artifact and renders it. No native
root `operation` is managed: manual sync and auto-sync remain native Argo concerns.

The generated Application references an existing AppProject through `spec.project` (default `default`).
Neither an AppProject nor repository credentials are created by the OCM integration.
The supported Argo API floor is 3.6.3. A mirror test detects changes to the native specification; newer
fields need a dependency bump and regenerated CRDs before they become part of the OCM API.

### Source

The controller leaves source creation to Flux wherever Flux can do it. Since Flux 2.10, helm-controller
generates an `OCIRepository` from a `HelmRelease`'s `spec.chart`, so `HelmRelease` renders only the
`HelmRelease`. Its other ways to a chart need a source that already exists (a `HelmChart` needs a
`HelmRepository`, `GitRepository`, or `Bucket` as its `sourceRef`; `chartRef` names an existing object); the
controller would have to render it, so they are not supported. A `Kustomization` has no template and always
references an existing source, so for `Kustomization` the controller renders the `OCIRepository`, whose
location is known only after OCM resolution. Both CRs support only `OCIRepository`:

| CR and `kind` | Deploy resource access | The controller renders | Flux creates | Pinned to the verified content |
| --- | --- | --- | --- | --- |
| `HelmRelease`, `OCIRepository` | `OCIImage/v1`, `Helm/v1` with `oci://`, `LocalBlob` stored as an OCI manifest | `HelmRelease` with `spec.chart.spec.url` and `ref.digest` (a `Helm/v1` chart without a manifest digest: `ref.tag`) | `OCIRepository` | yes, by manifest digest |
| `Kustomization`, `OCIRepository` | `OCIImage/v1`, `LocalBlob` stored as an OCI manifest | `OCIRepository`, `Kustomization` | nothing | yes, by manifest digest |

* Only content the selected engine can pull as an OCI artifact is deployed. HTTP Helm repositories, Git,
  S3, and plain local blobs are rejected with `UnsupportedConfiguration`.
* A source pinned by tag because no manifest digest is available is an accepted integrity opt-out:
  `SourceVerified=False` with reason `NotPinned` and an Event; `Ready` is not affected.
* An engine can pull a `LocalBlob` through `OCIRepository` only if OCM stored it as an OCI manifest (an
  OCI-layout blob) in an OCI registry. Its local manifest digest binds the source even if global access
  names a mutable tag; conflicting digests are rejected. A plain blob, such as the default `dir` input
  tar, is not pullable.
  Without `globalAccess`, LocalBlob addresses use the repository selected for the holding component,
  including resolver overrides; the inline repository remains the fallback entry point.
* The deploy resource is a Helm chart if its access is `Helm/v1`, its media type is a Helm chart type, or
  its type is `helmChart`. A chart for `Kustomization`, or a kustomization for `HelmRelease`, is
  rejected with `UnsupportedConfiguration`.
* The Argo generator must also match the selected deploy resource: `source.helm` accepts charts and
  `source.kustomize` accepts manifest artifacts. Its `status.source` names the generated Application,
  since Argo has no separate Kubernetes source object.

Each consumer authenticates on its own: OCM through the inline source's `ocmConfig`, Flux through its
source fields (`secretRef`, `provider`), Argo through its native repository credentials, and workloads
through image pull secrets. OCM configuration is not copied into Argo repository credentials.

### Localization

#### The localization label

`ocm add cv --localize-hints` writes an `ocm.software/localization` label on every resource of type
`ociImage`, taken from its image reference; hand-written labels always win. An image added by value, such
as an OCI layout added through an input, has no such reference: it is stored as a `LocalBlob` whose access
records only its digest and media type, not the name the chart uses for it. Neither the CLI nor the
controller can then tell which values entry it belongs to, so the CLI warns and the label has to be written
by hand. The label records *which* image a resource is, as its pre-transfer coordinates, and optionally
*where* it is set in the component's Helm charts (`helmValues`). Transfer rewrites `access`, which is not
signed; the label keeps the original coordinates.

```yaml
labels:
- name: ocm.software/localization
  version: v1
  signing: true
  value:
    type: ociImage
    matchKey:
      registry: ghcr.io
      repository: stefanprodan/podinfo
      tag: 6.9.1
      digest: sha256:262578...   # omitted with --skip-reference-digest-processing
    helmValues:                  # optional: where the image is set in the component's charts
    - chart: {name: chart}       # identity of a chart resource in the same component version
      path: image                # values path of the image block, or of a reference string
      keys:                      # coordinate role to key name under path; absent for a reference string
        repository: repository
        tag: tag
```

A hand-written label and one the CLI writes are the same label; nothing records which it was. Its value
stays minimal: `type`, `matchKey`, and the optional `helmValues`. `helmValues` is additive within label
version `v1`; a controller that does not know it ignores it and walks the chart. Both must set
`signing: true`, so localization metadata participates in signing normalization; omitted or false markers
are rejected with `UnsupportedConfiguration`, as are unknown label versions. The marker does not require a
component signature: unsigned component versions remain deployable when the configured verification
permits them. When a signature is verified, the localization label is part of the authenticated descriptor.

Labelled images are searched in the component version that holds the deploy resource. A label matches an
image reference on registry and repository only (Docker Hub short names normalized), so a chart-side tag
bump still matches. The substitute is the image resource's current access in that descriptor (the
post-transfer location) and its digest, falling back to `matchKey.digest`; access and descriptor digests
that disagree are rejected.

#### Where images are set in Helm charts

Each `helmValues` entry names a chart resource by identity, a values `path`, and the `keys` that hold the
image's coordinates under that path:

* `path` uses dot-separated keys, `[n]` for a list index, and `["key"]` (a quoted string) for a key that
  does not start with a letter or `_` or contains characters other than letters, digits, `_`, and `-`:
  `image`, `postgresql.image`, `workers[0]`, `["my.key"].image`. An empty path is the values root. This is
  the form `appliedLocalizations[].path` reports.
* `keys` maps the coordinate roles `registry`, `repository`, `tag`, and `digest` to the key names under
  `path`, for example `{repository: image, tag: tag}` for a block that names its repository `image`.
  Without `keys`, `path` holds a reference string.

`ocm add cv --localize-hints` walks every Helm chart of the component version (detected as in Source) with
the Helm walk below; a chart added by reference is fetched with the credentials of the build. It records
each image reference it finds in the label of the image resource with the same registry and repository. It
writes `helmValues` on every label it creates, an empty list for an image no chart sets, and only if it
walked every Helm chart; if it cannot fetch one, for example offline, it writes `helmValues` on none. It
does not change hand-written labels.

A label with `helmValues`, including an empty list, states where its image is set in every chart of the
component version; a label without it (or with `null`) states nothing. Signing normalization keeps an empty
list distinct from a missing field, so the statement is signed. If every localization label in the
component version carries `helmValues`, the controller writes the post-transfer locations to exactly the
entries that name the deployed chart, without downloading the chart. If any label lacks it, such as a
hand-written label, one from another tool, or one written before `helmValues` existed, the controller
downloads the chart (digest-cached, size-capped by a controller flag) and walks it. Deciding over all
labels together, not per label, keeps a single label without `helmValues` from hiding an image that only
the walk would find. A hand-written `helmValues` is taken as complete: a place it omits is not localized.

The keys are recorded because without the chart the controller cannot tell an image block's shape (a
separate `registry`, `image` instead of `repository`, a declared digest slot) from a reference string.
Recorded entries describe the chart as built: they change when the chart's values layout changes, they are
signed with the label, and they cannot contain a path that only deploy-time values create, such as an
`import-values` export of a subchart that `spec.values` enables. Such an image is set in `spec.values`.

#### Helm walk

The CLI at construction and the controller at deploy time walk the default values of the chart and of
every vendored subchart, recursively. A subchart's effective defaults are its own `values.yaml` overlaid
with the parent's section under the subchart's alias (or name), as Helm computes them. An image found there
is localized under that path (`postgresql.image`, nested `a.b.image`), which Helm hands to the subchart.
Helm's `import-values` processing adds parent image paths before discovery, respecting conditions and
tags evaluated from `spec.values` (at construction, from the chart's defaults). Disabled subchart paths
remain discoverable, but their exports are never imported into parent paths. A declared `digest: null`
slot remains available for a digest-only localization. An image reference is a map with
`repository`/`image` and optional `registry`, `tag`, `digest`, or a scalar OCI string that names a registry
or namespace (contains `/`) or is the value of an `image` key. A bare word or a `host:port` value
elsewhere, such as `username: postgres` or `redisHost: redis:6379`, would otherwise read as a Docker Hub
image.

A reference whose chart value has no place for a digest gets the tag, a warning Event, and
`appliedLocalizations[].digestPinned: false`. If several labels match one reference and relocate to
different locations, the controller cannot choose: `Ready=False`, `UnsupportedConfiguration`, unless the
user's spec replaces that image.

#### Kustomize

One `images` entry per labelled image (`name` to `newName` plus `newTag` and `digest`). The controller does
not read the manifests and Kustomize matches names literally, so a Docker Hub image gets one entry per
common spelling (`nginx`, `library/nginx`, `docker.io/nginx`, `docker.io/library/nginx`); entries that match
nothing are no-ops. `helmValues` does not apply.

#### Relation to ocm-kit

[ocm-kit](https://github.com/opendefensecloud/ocm-kit) solves the same problem: the component states where
its images go, and the deployer fills in their locations after transfer. ocm-kit ships a Go template per
chart as a resource (labelled `opendefense.cloud/helm/values-for`) that refers to images by resource name
and is rendered with their current access. `helmValues` keeps that mapping as data in the image's signed
label, matched by the image's original coordinates, generated from the chart by the CLI and still writable
by hand, and applied by the controller, which falls back to walking the chart. A template can compose
values freely, for example a `global.*` registry string; `helmValues` writes only image coordinates, so such
values are set in `spec.values`.

### Merge order

* **Helm**: the localized coordinates go into `spec.values` below the user's `spec.values`; chart
  defaults are used for discovery, not copied into inline values. Maps deep-merge, arrays replace. The
  coordinates of a localized image block are atomic at every path, including the root: user values that
  set `repository` or `image` replace them all (the escape hatch for a wrong match), clearing stale
  coordinates and localization status, while values that set only `registry`, `tag`, or `digest` are
  rejected with `UnsupportedConfiguration`, because they cannot apply coherently to a relocated image.
  Other keys, such as `pullPolicy`, merge normally. Flux merges `valuesFrom` below `spec.values` (except
  entries with `targetPath`), so an image set through `valuesFrom` is overridden by the localization;
  overrides of localized images belong in `spec.values`.
* **Kustomize**: localization goes into `spec.images`. A user `images` entry with the same `name`
  replaces the localized entry; it is the only way to change a localized image. Kustomize runs its
  `images` transformer after all patches, so localization would silently rewrite a patched image: a
  `spec.patches` entry that sets or may set an image that localization matches is rejected with
  `UnsupportedConfiguration`.

For Argo Helm, the same localization merge is written to `source.helm.valuesObject`, starting with its
explicit object or, when absent, inline `values` YAML. Argo's native `parameters`, `fileParameters`, and
`valueFiles` retain their precedence and evaluation. Localization records describe what OCM emitted,
not a guarantee that subsequent native Helm overrides cannot replace it. An explicitly empty
`valuesObject` remains empty and does not reactivate lower-priority `values` YAML.

For Argo Kustomize, localization is converted to native `source.kustomize.images` shorthand. Inline
patches use the same conflict guard; file-based patches are rejected only while active image
localizations remain, because the controller cannot inspect their contents without downloading manifests.

### Reconcile flow

Every reconcile runs all steps. Invalid-specification failures stall until the CR changes;
source, content, and external-configuration failures are `NotReady` and rechecked at the configured
positive Flux source interval or Argo CR `interval`. Native readiness is polled while awaiting the engine.

1. Load the OCM configuration from the inline source.
2. Select the newest component version matching its semver constraint, fetch the descriptor, and verify
   it against the signatures configured in `ocmConfig`. Follow `referencePath`, checking each referenced
   descriptor against its reference digest.
3. Select the deploy resource by identity and, with `verificationPolicy: Always`, verify its content
   digest.
4. Helm: if every localization label carries `helmValues`, take the entries that name the chart;
   otherwise download the chart and discover image references. Kustomize: collect all labelled images.
5. Merge localization into the engine's values or images.
6. Render the engine object and any separately managed source, and apply them with server-side apply.
7. Roll native readiness and applied-source identity into `Ready`.

Unlike the `Repository`, `Component`, and `Resource` controllers, nothing is cached in intermediate
objects: every reconcile resolves the descriptor again. A chart download, needed only when a label lacks
`helmValues`, is cached by digest.

### Identity, deletion, and status

The native engine object takes the OCM CR's name and namespace. The source rendered for the OCM-backed
Flux `Kustomization` is `<name>-ks-source`. Rendered objects are controlled by the OCM CR through owner
references. The `OCIRepository` helm-controller generates belongs to the native `HelmRelease`; its name
comes from that object's `status.helmChart`. Argo renders only an Application, not a separate source.
The controller overwrites changes to the objects it controls and never adopts an existing object with a
generated name it does not control: the CR reports `Ready=False` with reason `GeneratedObjectConflict`
and names the object; removing the object is enough, the CR retries.

The controller applies fixed native kinds under its own identity, in the OCM CR's namespace, without
impersonation. Flux's `serviceAccountName` and multi-tenancy lockdown apply unchanged. Argo's AppProject
source/destination restrictions and native permissions remain authoritative. The Application's namespace
is not its workload destination: `spec.destination` is passed to Argo unchanged.

The inline source's `ocmConfig` may reference Secrets, ConfigMaps, and OCM objects only in the CR's own
namespace; a reference to another namespace is rejected as an invalid specification. The controller can
read configuration in every namespace, so a cross-namespace reference would let anyone who may create an
integration CR use another tenant's credentials and verification settings. The core `Repository`,
`Component`, and `Resource` resources keep their cross-namespace references.

For Applications outside Argo's control-plane namespace, administrators must configure Argo's allowed
application namespaces and the AppProject's `sourceNamespaces`. The OCM controller does not grant these
permissions. Creating an OCM integration object grants the ability to create its native counterpart;
editor roles aggregate into the Kubernetes `edit` and `admin` roles accordingly.

Deleting the OCM CR deletes its rendered objects through owner-reference garbage collection. Workload
deletion follows the native engine's policy:

* **`Kustomization`**: its own `spec.deletionPolicy`. The default `MirrorPrune` deletes the workload when
  `spec.prune` is `true`; `Orphan` keeps it.
* **`HelmRelease`**: deletion runs a Helm uninstall unless the object is suspended.
* **Argo `Application`**: workloads are deleted only when its native
  `resources-finalizer.argocd.argoproj.io` (or `/background` variant) is configured through
  `applicationMetadata.finalizers`; otherwise they remain. There is no OCM deletion policy or finalizer.

`Ready` is `True` when Flux reports the rendered state as applied: the source `Ready=True` with
`status.observedGeneration` equal to `metadata.generation`, the engine object likewise, and the required
content reported as applied (`Kustomization` `status.lastAppliedRevision`; `HelmRelease`
`status.history[0]` with `status: deployed` and `ociDigest` equal to the desired pin, or to the current
source artifact revision's digest when the source is version-pinned). A component upgrade can change only
the source, not the engine object's spec, so a status left from the previous generation must not count.
The `HelmRelease` check relies on helm-controller's digest tracking, which its
`DisableChartDigestTracking` feature gate turns off. An engine object that never becomes ready is not
terminal; the CR requeues.

Argo `Ready` requires `Healthy` and `Synced`, complete current source/destination/ignore-differences
comparison, and the expected digest in `status.sync.revision` (or a resolved OCI digest for an explicit
tag opt-out). A queued operation or incomplete operation state blocks readiness. Argo does not expose
`observedGeneration`, so a stale comparison or revision cannot be accepted simply because the Application
is healthy. Without auto-sync, the OCM object waits for native manual sync rather than initiating it.

## Pros and Cons of the Options

### Option 1: Status quo

* Pro: works today; any wiring is possible; deployments are small instances of a reusable definition,
  and one definition can deploy several charts from one `Component`.
* Con: a definition per chart or component shape, with every image mapped by hand onto the chart's
  values paths; needs Kro or Crossplane.

### Option 2: CEL-chained single CR

* Pro: one resource, no orchestration layer.
* Con: rejected after user feedback
  ([ocm-project#1010](https://github.com/open-component-model/ocm-project/issues/1010)): the CEL dialect
  is undiscoverable from the Kubernetes API, embeds registry URLs at definition time, and still leaves
  localization and configuration to the user.

### Option 3: Typed engine-neutral CR

* Pro: one CR for all engines; every field is validated at admission.
* Con: the curated field set is incomplete by design, so users needing an unmodelled field are stuck;
  full coverage re-declares each engine's API and needs an OCM release for every engine change.

### Option 4: Thin wrappers over generated OCM CRs

* Pro: reuses the existing `Repository`, `Component`, and `Resource` controllers unchanged; engine fields
  added in a later engine release pass through without an OCM release.
* Con: one deployment generates up to N+2 OCM objects (one `Resource` per labelled image), each with its
  own status that the deployment has to aggregate, including generation freshness.
* Con: `template` is untyped JSON, so errors surface after apply, not at admission, and reserved keys need
  controller-side checks.

### Option 5: Engine-shaped CRs with an integrated reconcile loop (chosen)

* Pro: native engine fields are typed and validated at admission, with the OCM source inline.
* Pro: one status per deployment; no intermediate OCM objects.
* Pro: the OCM-backed `HelmRelease` manages only the native `HelmRelease`; Flux owns its chart source.
* Pro: Argo's native project, synchronization and deletion behavior is preserved.
* Con: a field from a newer engine API needs an OCM dependency bump and CRD regeneration.
* Con: one CR deploys one resource; a component with several charts needs one CR per chart, each
  resolving and verifying the component version on its own.
* Con: OCM does not automatically resolve and merge separate component resources as configuration.
  Users supply configuration through the CR or native engine mechanisms: Flux's `valuesFrom`, or
  files inside the selected Argo artifact (`helm.valueFiles`, `helm.fileParameters`, and supported
  Kustomize file patches), subject to the localization rules above.
* Con: only images exposed in chart values or as labels for Kustomize are localized. Images hard-coded in
  templates, or composed from values the walker does not resolve (for example a `global.*` registry that
  a template prefers over the image block), are not.
* Con: only pullable OCI sources are deployed; no HTTP Helm repositories, Git, S3, plain local blobs,
  multi-source Applications or custom Argo generators are supported.
* Con: `Kustomization` still renders its `OCIRepository`, since a `Kustomization` has no source template.
* Con: image paths are found two ways, recorded by the CLI or walked by the controller, and both must
  apply the same rules; recorded `helmValues` miss images that only deploy-time values bring into play.
* Con: recorded `helmValues` must be regenerated (`--localize-hints`) when a chart's values layout changes.
