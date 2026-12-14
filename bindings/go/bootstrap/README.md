# Bootstrap

`bindings/go/bootstrap` wires the standard OCM runtime in a single call so tools built on `bindings/go` (the `ocm` CLI, TUIs, custom CLIs, and services) share one initialization path without depending on CLI frameworks.

## What It Initializes

`bootstrap.New` performs the same startup sequence as the `ocm` CLI:

- Discovers and merges OCM configuration files from well-known locations (`OCM_CONFIG`, `$XDG_CONFIG_HOME`, `$HOME/.config`, `$HOME`, `$PWD`, and the executable directory), unless overridden with `WithConfig` or `WithConfigFiles`.
- Resolves filesystem, HTTP, checksum-HTTP, OCI cache, and plugin configurations.
- Creates a `manager.PluginManager`, registers all builtin plugins (OCI, CTF, Git, GitHub, Helm, S3, Wget, RSA, GPG, Sigstore/OIDC, TSA, and local inputs), and discovers configured external plugins (unless `WithBuiltinsOnly(true)` is set).
- Builds the credential graph from the merged OCM configuration and registered credential plugins.
- Exposes `ComponentVersionRepositoryResolver` to resolve component repositories honoring configured path-matcher/fallback resolvers and versioning schemes.

## Quick Start

```go
package main

import (
    "context"
    "log/slog"

    "ocm.software/open-component-model/bindings/go/bootstrap"
    "ocm.software/open-component-model/bindings/go/oci/compref"
)

func run(ctx context.Context) error {
    inst, err := bootstrap.New(ctx,
        bootstrap.WithLogger(slog.Default()),
        bootstrap.WithUserAgent("my-ocm-tool/1.0"),
    )
    if err != nil {
        return err
    }
    defer inst.Close(ctx)

    ref, err := compref.Parse("ghcr.io/my-org/ocm//my-org/my-component:1.0.0")
    if err != nil {
        return err
    }

    resolver, err := inst.ComponentVersionRepositoryResolver(ctx, ref)
    if err != nil {
        return err
    }

    repo, err := resolver.GetComponentVersionRepositoryForComponent(ctx, ref.Component, ref.Version)
    if err != nil {
        return err
    }
    _, err = repo.GetComponentVersion(ctx, ref.Component, ref.Version)
    return err
}
```

## Options

- `WithLogger` — logger used for bootstrap diagnostics and builtin plugins (defaults to `slog.Default()`).
- `WithUserAgent` — `User-Agent` header for builtin OCI repository and resource plugins.
- `WithConfig` — supply a pre-loaded `*genericv1.Config`, skipping file discovery.
- `WithConfigFiles` — load and merge explicit configuration file paths in strict mode.
- `WithDiscoveryOptions` — override OS lookups (`Stat`, `Getenv`, `UserHomeDir`, `Getwd`, `Executable`) during config discovery.
- `WithTempFolder` / `WithWorkingDirectory` — override effective filesystem configuration values.
- `WithPluginLocations` / `WithPluginIdleTimeout` — override external plugin discovery directories and idle timeout.
- `WithBuiltinsOnly` — skip external plugin discovery and register only builtin plugins.
