---
title: "What's in This Registry? Listing Components with OCM"
description: "ocm get cv and ocm transfer cv now list the components of an OCI registry through the catalog API, with a choice of how much detail to fetch."
date: 2026-12-01T10:00:00+01:00
contributors: []
tags: ["ocm", "cli", "oci", "registry", "neonephos"]
draft: false
---

*Which components are in this registry?*

The question sounds simple, but until now 3rd party tools were need to answer it for an OCI registry.

## The problem

To read a component version, you must know its name. `ocm get cv ghcr.io/open-component-model//ocm.software/cli` works because you name the component after the `//`. Without a component name, there was nothing to ask the registry.

For a Common Transport Format (CTF) archive, the CLI already had an answer. The archive has an index, so `ocm get cv ./transport-archive` could list all components, but for OCI registries this did not work.

## The catalog API

OCM stores each component in its own OCI repository below `<subPath>/component-descriptors/`. For example, the component `ocm.software/cli` in `ghcr.io/open-component-model` is in the OCI repository `open-component-model/component-descriptors/ocm.software/cli`. If the registry can list its repositories, OCM can find its components.

The [OCI Distribution](https://distribution.github.io/distribution/spec/api/#catalog) API has an endpoint for this: `GET /v2/_catalog`. It returns the names of all repositories in the registry, in lexical order and in pages.

A large registry such as ghcr.io has a very large catalog, so OCM does not read all of it. The catalog is sorted, so the lister starts the scan at the sub-path prefix and stops after the last matching repository. For most registries, this is one or two requests. If 20 pages (about 2000 repositories) contain no match, the scan stops with an error, because the sub-path is probably incorrect.

## Choose how much you want to know

A list of names is fast. A list of versions needs one request per component. A list of descriptors needs one request per version. The new `--detail` flag lets you select the level:

| Level      | What you get                       | Cost                          |
|------------|------------------------------------|-------------------------------|
| `names`    | Component names                    | The catalog scan only         |
| `versions` | Component names and their versions | One request per component     |
| `full`     | Component descriptors              | One request per version       |

If you do not set `--detail`, the CLI uses the lowest level that your other flags need. `--latest` and `--constraint` select `versions`. `--recursive`, `-o tree` and `-o widetree` select `full`.

List the component names (about 1 second for `ghcr.io/open-component-model`):

```console
$ ocm get cv ghcr.io/open-component-model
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
 ocm.software/cli                              │ 0.26.0-rc.1
 ocm.software/demos/capacitor                  │ 0.4.8
 ocm.software/demos/composite-component        │ 1.0.0
 ocm.software/demos/podinfo                    │ 6.8.0
 ...
```

List all versions of one component, without the descriptors:

```console
$ ocm get cv ghcr.io/open-component-model//ocm.software/cli --detail versions
 COMPONENT        │ VERSION
──────────────────┼─────────────
 ocm.software/cli │ 0.26.0-rc.1
                  │ 0.25.0
                  │ 0.25.0-rc.3
 ...
```

Show the descriptors as a tree. The repository is the root:

```console
$ ocm get cv ghcr.io/open-component-model --latest -o tree
 NESTING  COMPONENT                                      VERSION              PROVIDER      IDENTITY
          ghcr.io/open-component-model (OCIRepository)
    ├─    ocm.software/cli                               0.26.0-rc.1          ocm.software  name=ocm.software/cli,version=0.26.0-rc.1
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

- `ocm get cv` skips these components and shows a `skipped N of M` summary. It fails only if it cannot read any component.
- `ocm transfer cv` fails before it copies anything. A mirror with missing components is worse than no mirror.

If you forget the `//`, the catalog scan finds no match. The error then tells you the reference that you probably mean:

```console
$ ocm get cv ghcr.io/open-component-model/ocm.software/cli
Error: could not list components in repository "ghcr.io/open-component-model/ocm.software/cli": catalog scan limit reached: ...; did you mean "ghcr.io/open-component-model//ocm.software/cli"?
```

## Breaking change: names is the new default

The default is now `--detail names` for all repository references, also for CTF archives. Before this change, `ocm get cv ./transport-archive` showed the descriptors of all component versions. To get this output again, add `--detail full`:

```shell
ocm get cv ./transport-archive --detail full -o yaml
```

A reference to one component (`repo//component`) still shows the descriptors by default.

## Registry support

The lister works with all registries that implement `/v2/_catalog`:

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
