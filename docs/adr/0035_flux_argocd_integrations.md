# OCM integrations for Flux and Argo CD

* **Status**: proposed
* **Deciders**: OCM Maintainer Team
* **Date**: 2026-12-02

Technical Story: OCM needs a simple entry point for delivery. This ADR defines OCM-backed `HelmRelease`,
`Kustomization`, and `Application` resources with their engine's native fields and an inline OCM source.
One controller resolves and verifies the component version, localizes its images, and renders the native
Flux or Argo CD objects. The GitOps engine remains responsible for deploying workloads. Part of
[ocm-project#1349](https://github.com/open-component-model/ocm-project/issues/1349).

## Context and Problem Statement

Deploying a Helm chart or kustomization from an OCM component today needs an orchestration layer (a
Kro `ResourceGraphDefinition` or a Crossplane Composition) that wires `Resource` objects to Flux's
`OCIRepository` and `HelmRelease`/`Kustomization`, or to an Argo CD `Application`, plus localization and
configuration. A definition is reused by small instances, but someone has to write one per chart or component
shape: the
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

1. **Status quo**: `Repository`, `Component`, and `Resource`, wired to Flux or Argo CD by a Kro or Crossplane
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
* The OCM value-add runs in one reconcile loop on library calls (resolution and verification),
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

Each CR keeps its native kind, but its resource names carry the engine as a prefix: `fluxhelmreleases`,
`fluxkustomizations`, and `argocdapplications` (singular without the `s`), so its CRD is, for example,
`fluxhelmreleases.flux.delivery.ocm.software`. `kubectl` resolves a name like `helmreleases` by resource name,
not by API group, and an OCM CRD has the same API priority as the native one: with the default names,
`kubectl get helmreleases` could return the OCM resources instead of Flux's for every user of the cluster. An
integration for another engine with the same native kind uses that engine's prefix.

Apart from the source (below), every field of `HelmReleaseSpec` or `KustomizationSpec` is part of the CR's
spec, with Flux's own Go types, and is copied to the rendered object unchanged; the controller only merges
localization into `values` (Helm) or `images` (Kustomize). Because these are Flux's types, admission validates
them and `kubectl explain` documents them. A unit test fails when the vendored Flux API has a field the mirror
lacks. The vendored API is the supported floor (Flux 2.10.0); a field from a newer Flux release is unknown to
the CRD until OCM bumps the dependency.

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

The source's `spec.interval`, defaulting to the CR's `spec.interval` as Flux does for a chart template, is
also the interval at which the controller looks for new component versions.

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

The rendered source is `repoURL: oci://...` and `targetRevision: sha256:...`, the manifest digest described
under [Source](#source); only a chart that is not pinned gets its tag. Argo fetches the artifact and renders
it. No native root `operation` is managed: manual sync and auto-sync remain native Argo concerns.

The generated Application references an existing AppProject through `spec.project` (default `default`).
Neither an AppProject nor repository credentials are created by the OCM integration.
The supported Argo API floor is 3.6.3. A mirror test detects changes to the native specification; newer
fields need a dependency bump and regenerated CRDs before they become part of the OCM API.

### Source

The controller renders as few objects as the engine allows and leaves the source to the engine wherever it
can:

* **`HelmRelease`**: only the native `HelmRelease`. Since Flux 2.10, helm-controller generates an
  `OCIRepository` from the chart template in `spec.chart`, so Flux owns the source's name and lifecycle, and
  the rendered object is the one a user would write.
* **`Kustomization`**: the `OCIRepository` and the `Kustomization`. A `Kustomization` has no source template
  and can only reference an existing source, whose location is known only after OCM resolution.
* **Argo CD `Application`**: only the `Application`. Argo has no separate source object and pulls the artifact
  itself.

All three integrations deploy only from an OCI artifact: Flux through an `OCIRepository`, Argo CD through an
`oci://` repository. This covers resources that are stored as OCI artifacts in a registry, whether they were
added by reference or transferred there by OCM. Other Flux sources (`GitRepository`, `Bucket`,
`HelmRepository`) are out of scope and can be added when there is a need.

| CR | Deploy resource access | The controller renders | The engine creates | Pinned to the verified content |
| --- | --- | --- | --- | --- |
| `HelmRelease` | `OCIImage/v1`, `Helm/v1` with `oci://`, `LocalBlob` stored as an OCI manifest | `HelmRelease` with `spec.chart.spec.url` and `ref.digest` (an unverified `Helm/v1` chart without a manifest digest: `ref.tag`) | `OCIRepository` | by manifest digest; an unverified `Helm/v1` chart without one only by tag (`NotPinned`) |
| `Kustomization` | `OCIImage/v1`, `LocalBlob` stored as an OCI manifest | `OCIRepository`, `Kustomization` | nothing | by manifest digest |
| Argo CD `Application` | as `HelmRelease` for `source.helm`, as `Kustomization` for `source.kustomize` | `Application` with `source.repoURL: oci://...` and the digest in `targetRevision` (an unverified chart without a manifest digest: its tag) | nothing; Argo pulls the artifact | as for the Flux CR of the same generator |

* Only content the selected engine can pull as an OCI artifact is deployed. HTTP Helm repositories, Git,
  S3, and plain local blobs are rejected with `UnsupportedConfiguration`.
* The rendered source names the manifest OCM verified by digest (`ref.digest` for Flux, `targetRevision` for
  Argo CD), so the engine pulls that content even if a tag moves. This is what "pinned" means for a source:
  * If the descriptor digest is an OCI manifest digest, the source is pinned to it.
  * The descriptor digest of a `Helm/v1` chart can cover the chart archive instead. OCM then resolves the
    chart's version tag to a manifest, downloads the chart by that manifest digest, and checks the archive
    against the descriptor. The source is pinned to that manifest digest.
  * A resource without a digest in the descriptor has nothing to be verified against. The integrations handle
    it, and a descriptor that is not safely digestible, as the `Resource` controller does. Today a `Helm/v1`
    chart is then pinned to the manifest its tag resolves to at reconcile time, although the descriptor does
    not cover its content. Whether `verificationPolicy: Always` should reject it instead is decided for all
    controllers in [ocm-project#1460](https://github.com/open-component-model/ocm-project/issues/1460).
  * With `verificationPolicy: Never`, OCM resolves and verifies nothing. A `Helm/v1` chart whose descriptor
    has no manifest digest is then pulled by its version tag, which can move. This is an integrity opt-out:
    `SourceVerified=False` with reason `NotPinned` and an Event; `Ready` is not affected.
* A `LocalBlob` can be pulled only if OCM stored it as its own OCI artifact:
  * An OCI artifact added by value (an OCI layout, such as a chart or image copied into the component) is
    stored as its own manifest next to the component version. Its access records an OCI manifest or index
    media type and the manifest digest. The engine pulls it from the component's repository by that digest,
    which also binds the source if `globalAccess` names a mutable tag; conflicting digests are rejected.
  * A plain blob, such as the default `dir` input tar, is stored as a layer of the component version and is
    not an artifact an engine can pull. It is rejected with `UnsupportedConfiguration`.
  * The component version must therefore be in an OCI registry, not in a CTF archive, and the engine's
    credentials must cover the component's repository. Without `globalAccess`, the address uses the repository
    selected for the holding component, including resolver overrides; the inline repository remains the
    fallback entry point.
* The deploy resource is a Helm chart if its access is `Helm/v1`, its media type is a Helm chart type, or
  its type is `helmChart`. A chart for `Kustomization`, or a kustomization for `HelmRelease`, is
  rejected with `UnsupportedConfiguration`.
* The Argo generator must match the selected deploy resource: `source.helm` accepts charts and
  `source.kustomize` accepts manifest artifacts. Its `status.source` names the generated Application.

Each consumer authenticates on its own: OCM through the inline source's `ocmConfig`, Flux through its
source fields (`secretRef`, `provider`), Argo through its native repository credentials, and workloads
through image pull secrets. OCM configuration is not copied into Argo repository credentials.

Deriving the engine's credentials from `ocmConfig` is left out for now, because the controller would have to
write Secrets, for Argo CD in Argo's own namespace. It can be added when there is a need: the controller
would write a pull Secret from the credentials OCM resolved for the source's repository and reference it in
the rendered source.

### Localization

Images are localized from labels in the signed component version. Each label records which image a resource
is, by its reference before transfer. At deploy time, the controller looks up each labelled image's location
after transfer and writes it where the deployment sets the image:

* Kustomize needs nothing more: its `images` transformer rewrites an image by name wherever the manifests use
  it.
* Helm charts set images in their values, at paths and under keys that differ from chart to chart. For Helm,
  `ocm add cv --localize-hints` also records at build time where each chart sets each image (`helmValues`),
  and the controller writes to exactly those places. It never reads the chart.

Localizing at deploy time, not during transfer, follows [ADR 0026](0026_localization_at_transfer.md), which
rejected rewriting charts ([ADR 0004](0004_localization_at_transfer_time.md)) and wrapper charts. The options
above differ in who says which image goes where: the user by hand (options 1 and 2) or labels in the component
(options 4 and 5). Letting the controller find the places by reading the chart at deploy time was dropped:
every reconcile would download and parse the chart, and the result would not be signed.

#### The localization label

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
    - chart: {name: chart}       # a chart resource in the same component version, version ignored
      path: image                # values path of the image block, or of a reference string
      keys:                      # coordinate role to key name under path; absent for a reference string
        repository: repository
        tag: tag
```

* `matchKey` is the reference that the chart or the manifests use for the image. For an image added by
  reference, this is its reference before transfer: transfer rewrites the resource's `access`, which is not
  signed, and the label keeps the original coordinates. An image added by value has no such reference, so the
  user writes the name the chart or the manifests use. `repository` is required; `registry`, `tag`, and
  `digest` are optional.
* `helmValues` lists where the image is set in the Helm charts of the same component version. Each entry names
  the `chart` by `name` and any `extraIdentity` (matched like the deploy resource, ignoring `version`), a
  values `path`, and the `keys` under it. Absent, `null`, or empty means the image is set in no Helm chart.
  * `path` uses dot-separated keys, `[n]` for a list index, and `["key"]` (a quoted string) for a key that
    does not start with a letter or `_` or contains characters other than letters, digits, `_`, and `-`:
    `image`, `postgresql.image`, `workers[0]`, `["my.key"].image`. An empty path is the values root. This is
    the form `appliedLocalizations[].path` reports.
  * `keys` maps the coordinate roles `registry`, `repository`, `tag`, and `digest` to key names under `path`,
    for example `{repository: image, tag: tag}` for a block that names its repository `image`. Without `keys`,
    `path` holds a reference string. The roles are recorded because without the chart the controller cannot
    tell these shapes apart.

Every label must set `signing: true`, so that a verified component signature covers it. Omitted or false
markers and unknown label versions are rejected with `UnsupportedConfiguration`. Unsigned component versions
remain deployable when the configured verification permits them.

The CLI writes the label on every resource of type `ociImage`, from its image reference. Users can also write
labels in the constructor. The CLI does not change a label that is already there. The label has no field that
says whether the CLI or a user wrote it, and the controller treats both the same. Hand-written labels cover
the special cases, such as an image added by value: it is stored as a `LocalBlob` without a reference, so the
CLI does not know the name that the manifests or the chart use for it.

At deploy time, the labels of the component version that holds the deploy resource apply. An image's location
after transfer is the image resource's current access in that descriptor and its digest, falling back to
`matchKey.digest`; access and descriptor digests that disagree are rejected.

#### Kustomize

The controller turns every label into one `images` entry: `name` is the label's registry and repository, and
`newName`, `newTag`, and `digest` are the image's location after transfer. It does not read the manifests, and
Kustomize matches names literally, so a Docker Hub image gets one entry per common spelling (`nginx`,
`library/nginx`, `docker.io/nginx`, `docker.io/library/nginx`); entries that match nothing are no-ops. Where
the entries go and how they interact with patches is in Merge order. The CLI writes only the label for
Kustomize. Checking that every image in the manifests has a label would mean rendering the kustomization at
build time (`kustomize build`, possibly with remote bases); this ADR leaves that out.

#### Helm at build time

`ocm add cv --localize-hints` walks the default values of every Helm chart of the component version. A
resource counts as a chart by the rule in Source: its access is `Helm/v1`, its media type is a Helm media
type, or its type is `helmChart`. A chart added by reference is fetched with the build's credentials. Each
image reference found is matched to the image resource whose label has the same registry and repository in
`matchKey` (Docker Hub short names normalized), so a different default tag in the chart still matches. If
several resources match, the one whose tag (and digest, if the reference has one) equals the reference's wins.
The CLI adds a `helmValues` entry to that resource's label, recording only keys that the chart's values
declare. Hand-written labels are not changed, but checked.

The walk includes every vendored subchart, recursively. A subchart's effective defaults are its own
`values.yaml` overlaid with the parent's section under the subchart's alias (or name), as Helm computes them.
An image found there is recorded under that path (`postgresql.image`, nested `a.b.image`), which Helm hands to
the subchart. Helm's `import-values` processing adds parent image paths before the walk, respecting conditions
and tags evaluated from the chart's defaults. Paths of subcharts disabled by default are still recorded, so
enabling one in `spec.values` localizes it, but their exports are never imported into parent paths. A declared
`digest: null` slot is recorded under the `digest` role. An image reference is a map with `repository`/`image`
and optional `registry`, `tag`, `digest`, or a scalar OCI string that names a registry or namespace (contains
`/`) or is the value of an `image` key. A bare word or a `host:port` value elsewhere, such as
`username: postgres` or `redisHost: redis:6379`, would otherwise read as a Docker Hub image.

The build fails if:

* a chart added by reference cannot be fetched, because its images would otherwise silently stay unlocalized;
  an offline build omits the flag or writes the labels by hand;
* a hand-written entry's `chart` names no Helm chart of the component version.

It warns about:

* a chart image reference that matches no image resource, or several without one exact match (it is then
  recorded in none);
* a place a chart sets that the image's hand-written label does not list;
* a hand-written entry whose `path` is not in the chart's default values, whose `keys` name keys that are not
  there, whose shape (map or string) does not fit, or whose value does not match the label's `matchKey`. A
  path that only deploy-time values create can still be valid.

Without `--localize-hints`, the CLI writes no labels, fetches no charts, and checks nothing.

Entries describe the chart as built. Generated entries follow a changed values layout when the component is
rebuilt; hand-written entries must be updated by hand. A path that only deploy-time values create, such as an
`import-values` export of a subchart that `spec.values` enables, cannot be recorded; such an image is set in
`spec.values`.

The CLI reads `values.yaml`, not `values.schema.json`:

* Matching needs the image reference the chart deploys by default. Helm takes default values only from
  `values.yaml` and uses the schema only to validate the merged values, so a schema holds no reference to
  match; a `default` in it is never deployed.
* A schema marks no value as an image, and it states which values the chart accepts, not which values its
  templates read. A `digest` key that only the schema declares could be accepted and ignored, and the image
  reported as pinned while it is not.
* A chart need not have a schema, so `values.yaml` has to be read anyway.

#### Helm at deploy time

The controller takes the `helmValues` entries whose `chart` matches the deployed chart and writes the image's
location under `path`, into the keys that `keys` names and no others:

| Role in `keys` | Value written |
| --- | --- |
| `registry` | The registry host; the repository key then gets the repository without the host. |
| `repository` (or the key it names, such as `image`) | The repository with its host, unless `registry` is set; with `:tag` appended if `keys` has no `tag`. |
| `tag` | The tag, or `null` if the location has none. |
| `digest` | The digest, or `null` if none is known. |
| no `keys` | The reference string `repository:tag@digest`. |

The result is merged below the user's `spec.values` (see Merge order) and written to the native object. Helm
then overlays the chart's defaults itself, so keys the controller does not write, such as `pullPolicy`, keep
their defaults.

An image block whose `keys` have no `digest` gets the tag, a warning Event, and
`appliedLocalizations[].digestPinned: false`; a reference string gets tag and digest. An image whose location
has only a digest cannot be written to an entry without a `digest` role: `Ready=False`,
`UnsupportedConfiguration`. If entries of several labels name the same chart and path and relocate to
different locations, the controller cannot choose: `Ready=False`, `UnsupportedConfiguration`, unless the
user's spec replaces that image.

The controller cannot check an entry: a path or key the chart does not use has no effect, or fails the chart's
schema validation. Because only declared keys are written, a schema rejects no unknown key, but it can still
reject a relocated value, for example through a `pattern` on `repository`.

For the label above, after transfer the image's access is
`registry.example.com/mirror/stefanprodan/podinfo:6.9.1`. For the `HelmRelease` from the API example, the
native `HelmRelease` gets these values, and the OCM `HelmRelease` reports the localization:

```yaml
# native HelmRelease
spec:
  values:
    replicaCount: 2           # from the CR's spec.values
    image:                    # from the label's helmValues entry
      repository: registry.example.com/mirror/stefanprodan/podinfo
      tag: 6.9.1
---
# OCM HelmRelease
status:
  appliedLocalizations:
  - path: image
    matchKey: ghcr.io/stefanprodan/podinfo
    applied: registry.example.com/mirror/stefanprodan/podinfo:6.9.1
    digestPinned: false       # the chart's image block has no digest key; a warning Event says so
```

#### Relation to ocm-kit

[ocm-kit](https://github.com/opendefensecloud/ocm-kit) solves the same problem: the component states where
its images go, and the deployer fills in their locations after transfer. ocm-kit ships a Go template per
chart as a resource (labelled `opendefense.cloud/helm/values-for`) that refers to images by resource name
and is rendered with their current access. `helmValues` keeps that mapping as data in the image's signed
label, matched by the image's original coordinates, generated from the chart by the CLI and still writable
by hand, and applied by the controller. A template can compose values freely, for example a `global.*`
registry string; `helmValues` writes only image coordinates, so such values are set in `spec.values`.

### Merge order

* **Helm**: the localized coordinates go into `spec.values` below the user's `spec.values`; chart defaults are
  not copied into inline values. Maps deep-merge, arrays replace. The coordinates of a localized image block
  are atomic at every path, including the root: user values that set the key of the `repository` role replace
  them all (the escape hatch for a wrong match), clearing stale coordinates and localization status, while
  values that set only the keys of the `registry`, `tag`, or `digest` roles are rejected with
  `UnsupportedConfiguration`, because they cannot apply coherently to a relocated image. Other keys, such as
  `pullPolicy`, merge normally. Flux merges `valuesFrom` below `spec.values` (except entries with
  `targetPath`), so an image set through `valuesFrom` is overridden by the localization; overrides of
  localized images belong in `spec.values`.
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
source, content, and external-configuration failures are `NotReady` and rechecked at the source
interval or Argo CR `interval`. Native readiness is polled while awaiting the engine.

1. Load the OCM configuration from the inline source; a reference outside the CR's namespace is an
   invalid specification.
2. Select the newest component version matching its semver constraint, fetch the descriptor, and verify
   it against the signatures configured in `ocmConfig`. Follow `referencePath`, checking each referenced
   descriptor against its reference digest.
3. Select the deploy resource by identity and, with `verificationPolicy: Always`, verify its content
   digest. For a `Helm/v1` chart, this also yields the manifest digest the source is pinned to.
4. Helm: take the `helmValues` entries that name the chart. Kustomize: collect all labelled images.
5. Merge localization into the engine's values or images.
6. Render the engine object and any separately managed source, and apply them with server-side apply.
7. Roll native readiness and applied-source identity into `Ready`.

Unlike the `Repository`, `Component`, and `Resource` controllers, nothing is cached in intermediate
objects: every reconcile resolves the descriptor again.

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
source artifact revision's digest when the source is pinned by tag). A component upgrade can change only
the source, not the engine object's spec, so a status left from the previous generation must not count.
The `HelmRelease` check relies on helm-controller's digest tracking, which its
`DisableChartDigestTracking` feature gate turns off. An engine object that never becomes ready is not
terminal; the CR requeues.

Argo `Ready` requires `Healthy` and `Synced`, complete current source/destination/ignore-differences
comparison, and the expected digest in `status.sync.revision` (or a resolved OCI digest for an explicit
tag opt-out). A queued operation or incomplete operation state blocks readiness. Argo does not expose
`observedGeneration`, so a stale comparison or revision cannot be accepted simply because the Application
is healthy. Without auto-sync, the OCM object waits for native manual sync rather than initiating it.

### Consequences

* The integrations are an additional, simpler entry point. `Repository`, `Component`, and `Resource` and their
  wiring through Kro or Crossplane remain supported for what the integrations do not cover: sources other than
  OCI, several resources in one deployment, and custom wiring.
* The controller module depends on the Flux API modules and on the Argo CD module
  (`github.com/argoproj/argo-cd/v3`, which is not an API-only module), and follows their releases.
* A cluster needs the CRDs of each enabled engine: Flux 2.10 or newer, Argo CD 3.6.3 or newer. The controller
  needs RBAC to manage the native objects in the namespaces of its CRs.
* `ocm add cv` gains `--localize-hints`, which reads charts and may fetch them at build time. Components must
  be built with it, or carry hand-written labels, for their images to be localized.
* This ADR describes the target behavior. The sections above name fields, conditions, and reasons as currently
  designed; the implementation may refine them, and the controller documentation is then the reference.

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
* Pro: the controller never parses charts; image paths come from the signed descriptor.
* Con: a field from a newer engine API needs an OCM dependency bump and CRD regeneration.
* Con: one CR deploys one resource; a component with several charts needs one CR per chart, each
  resolving and verifying the component version on its own.
* Con: OCM does not automatically resolve and merge separate component resources as configuration.
  Users supply configuration through the CR or native engine mechanisms: Flux's `valuesFrom`, or
  files inside the selected Argo artifact (`helm.valueFiles`, `helm.fileParameters`, and supported
  Kustomize file patches), subject to the localization rules above.
* Con: images are localized only where the component says so. Helm images need `helmValues`, generated by
  `--localize-hints` or written by hand and kept in step with the chart; a component built without them gets
  no Helm localization. Images hard-coded in templates, composed from other values (for example a `global.*`
  registry that a template prefers over the image block), or set on paths that only deploy-time values create,
  are not localized.
* Con: only pullable OCI sources are deployed; no HTTP Helm repositories, Git, S3, plain local blobs,
  multi-source Applications or custom Argo generators are supported.
* Con: `Kustomization` still renders its `OCIRepository`, since a `Kustomization` has no source template.
