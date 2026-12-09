---
title: "What's in This Registry? Listing Components with OCM"
description: "ocm get cv and ocm transfer cv now list the components of an OCI registry through the catalog API, and ocm get components is new."
date: 2026-12-01T10:00:00+01:00
contributors: []
tags: ["ocm", "cli", "oci", "registry", "neonephos"]
draft: false
---

*Which components are in this registry?*

The question sounds simple, but until now 3rd party tools were needed to answer it for an OCI registry.

## The problem

To read a component version, you must know its name. `ocm get cv ghcr.io/open-component-model//ocm.software/cli` works because you name the component after the `//`. Without a component name, there was nothing to ask the registry.

For a Common Transport Format (CTF) archive, the CLI already had an answer. The archive has an index, so `ocm get cv ./transport-archive` could list all components, but for OCI registries this did not work.

## The catalog API

OCM stores each component in its own OCI repository below `<subPath>/component-descriptors/`. For example, the component `ocm.software/cli` in `ghcr.io/open-component-model` is in the OCI repository `open-component-model/component-descriptors/ocm.software/cli`. If the registry can list its repositories, OCM can find its components.

The [Distribution registry API](https://distribution.github.io/distribution/spec/api/#catalog) has an endpoint for this: `GET /v2/_catalog`. It returns the names of all repositories in the registry, in lexical order and in pages. The endpoint is not part of the OCI Distribution Specification, so not every OCI registry supports it.

A large registry such as ghcr.io has a very large catalog, so OCM does not read all of it. The catalog is sorted, so the lister starts the scan at the sub-path prefix and stops after the last matching repository. For most registries, this is one or two requests. If 20 pages contain no match (the registry decides how many repositories go on one page), the scan stops with an error, because the sub-path is probably incorrect.

## Choose how much you want to know

A list of names is the fastest answer. A list of versions reads the tags. A list of descriptors reads each descriptor. Two commands and the `ocm get cv` output format decide how much the CLI fetches:

| Command and format                                         | What you get                       | Cost                                                                                     |
|------------------------------------------------------------|------------------------------------|------------------------------------------------------------------------------------------|
| `ocm get components`                                       | Component names                    | The catalog scan (usually one or two requests)                                           |
| `ocm get cv` table (default)                               | Component names and their versions | The catalog scan, then the tags of each component and one manifest request for each tag  |
| `ocm get cv -o yaml`, `json`, `ndjson`, `tree`, `widetree` | Component descriptors              | In addition, the descriptor of each selected version                                     |

`ocm get components` is the fastest listing. The `ocm get cv` table reads the tags of each component and checks each tag for the OCM annotation, so it does more than `ocm get components` but still fetches no descriptor. The descriptor formats and `--recursive` fetch the descriptor of each selected version. `--latest` and `--constraint` select which versions the table and the descriptor formats show.

List the component names (about 1 second for `ghcr.io/open-component-model`):

```console
$ ocm get components ghcr.io/open-component-model
 COMPONENT
───────────────────────────────────────────────
 ocm.software/cli
 ocm.software/demos/capacitor
 ocm.software/demos/composite-component
 ocm.software/demos/podinfo
 ...
```

Show the newest version of each component:

```console
$ ocm get cv ghcr.io/open-component-model --latest
 COMPONENT                                     │ VERSION
───────────────────────────────────────────────┼─────────────────────
 ocm.software/cli                              │ 0.27.0-rc.1
 ocm.software/demos/capacitor                  │ 0.4.8
 ocm.software/demos/composite-component        │ 1.0.0
 ocm.software/demos/podinfo                    │ 6.8.0
 ...
```

List all versions of one component, without the descriptors:

```console
$ ocm get cv ghcr.io/open-component-model//ocm.software/cli
 COMPONENT        │ VERSION
──────────────────┼─────────────
 ocm.software/cli │ 0.27.0-rc.1
                  │ 0.26.0
                  │ 0.26.0-rc.1
 ...
```

Show the descriptors as a tree. The repository is the root:

```console
$ ocm get cv ghcr.io/open-component-model --latest -o tree
 NESTING  COMPONENT                                      VERSION              PROVIDER      IDENTITY
          ghcr.io/open-component-model (OCIRepository)
    ├─    ocm.software/cli                               0.27.0-rc.1          ocm.software  name=ocm.software/cli,version=0.27.0-rc.1
    ├─    ocm.software/demos/capacitor                   0.4.8                ocm.software  name=ocm.software/demos/capacitor,version=0.4.8
    ├─    ocm.software/demos/composite-component         1.0.0                ocm.software  name=ocm.software/demos/composite-component,version=1.0.0
    └─    ...
```

With cold caches, this takes about a minute. With warm caches, it takes about 12 seconds (at the time of writing).

## Mirror a complete repository

`ocm transfer cv` uses the same lister. If the source is a repository reference, OCM transfers all component versions in it:

```shell
ocm transfer cv ghcr.io/source-org/ocm ghcr.io/target-org/ocm
```

`--latest` and `--constraint` apply to each component.

## When a component cannot be read

A repository can contain components that you cannot read. For example, you do not have pull permission, or the descriptor uses a schema that the CLI does not support. The two commands handle this differently:

- `ocm get cv` skips these components and shows a `skipped N of M` summary. It fails only if it cannot read any component. The default table reads only the version tags and their manifests, so it skips a component that it cannot list. It does not see an unsupported descriptor schema. The descriptor formats (`-o yaml`, `-o json`, `-o tree`) also skip a component whose descriptors cannot be read. If only some versions of a component cannot be read, the CLI logs and leaves out these versions, but it does not count the component in the summary. So the summary does not show missing versions.
- `ocm transfer cv` fails before it copies anything. A mirror with missing components is worse than no mirror.

If you forget the `//`, the catalog scan finds no match. The error then tells you the reference that you probably mean:

```console
$ ocm get cv ghcr.io/open-component-model/ocm.software/cli
Error: could not list components in repository "ghcr.io/open-component-model/ocm.software/cli": catalog scan limit reached: ...; did you mean "ghcr.io/open-component-model//ocm.software/cli"?
```

## Breaking change: the default lists names and versions

The default output is now a `COMPONENT` and `VERSION` table for every repository reference, also for CTF archives. Before this change, `ocm get cv ./transport-archive` printed the descriptors of all component versions. The table no longer has a `PROVIDER` column, and it no longer fetches descriptors: it reads the tags and their manifests only. To get the descriptors again, choose a descriptor format:

```shell
ocm get cv ./transport-archive -o yaml
```

The new `ocm get components` prints the component names only, from a catalog scan (usually one or two requests). `ocm get cv -o yaml`, `-o json`, `-o ndjson`, `-o tree` and `-o widetree` fetch the descriptors as before. An unpinned component reference (`repo//component`) lists its versions as a table too; a pinned reference (`repo//component:version`) still shows the tree, as before.

The aliases `component`, `components`, `comp`, `comps` and `c` now mean `ocm get components`, not `ocm get cv`. A script that ran `ocm get component <repo>//<name>:<version>` for one component version must use `ocm get cv` instead.

## Registry support

The lister works with all registries that implement `/v2/_catalog` and return the catalog in lexical order, as the Distribution API requires:

- **Tested:** ghcr.io, Zot, and the Distribution `registry:2` image.
- **Expected to work:** Harbor, GitLab, Nexus, Azure Container Registry, and Google Artifact Registry.
- **Partial:** Artifactory has a catalog only for each Docker repository.
- **Not supported:** Docker Hub and Amazon ECR do not have the catalog endpoint.

The lister gets credentials from the OCM credential graph, the same as all other OCI operations. Some registries require specific permissions to access the catalog endpoint. For example, ghcr.io needs credentials for it.

## What comes next

- Opt-in discovery of OCM repositories below a path, so you do not have to know the exact sub-path.
- A configurable page limit for the catalog scan.

The pull request is [open-component-model#4392](https://github.com/open-component-model/open-component-model/pull/4392).

If your favorite registry is not on the list above, or if it behaves differently, tell us how we might support it: the [community page]({{< relref "community/_index.md" >}}) shows how to reach us.
