---
title: ocm get component-version
description: Get component version(s) from an OCM repository.
suppressTitle: true
toc: true
sidebar:
  collapsed: true
---

## ocm get component-version

Get component version(s) from an OCM repository

### Synopsis

Get component version(s) from an OCM repository.

The format of a component reference is:

	[type::]{repository}/[valid-prefix]/{component}[:version][@digest]

For valid prefixes {component-descriptors|none} are available. If <none> is used, it defaults to "component-descriptors". This is because by default,
OCM components are stored within a specific sub-repository.

For known types, currently only {OCIRepository|CommonTransportFormat} are supported, which can be shortened to {OCI|oci|CTF|ctf} respectively for convenience.

A digest pins the component version: the command fails unless the component version matches it.
Two forms are accepted, each with sha256 or sha512:

- "@sha256:<hex>" (OCI digest) is the digest of the OCI image index or manifest the component version is
  stored as, the digest its version tag resolves to (for example "oras resolve
  {repository}/component-descriptors/{component}:{version}"). The component version is then read from that
  artifact instead of through the tag, like an OCI image pinned by digest. The digest covers the descriptor
  and all local blobs, so the version may be omitted; if given, the artifact must hold it. Only OCI
  registries and CTF archives support it, and it changes when the version is transferred or signed.
- "@jsonNormalisation.v4alpha3+sha256:<hex>" (normalized) is the hash of the descriptor normalised with
  jsonNormalisation/v4alpha3, the digest "ocm sign" signs and logs. It stays the same across transfer and
  signing, but does not cover access information or labels that are excluded from signing. A reference
  pinned to it must name the version.

If no type is given, the repository path is interpreted based on introspection and heuristics.

When the reference is a repository (no component), every component in the repository is listed. Components
that cannot be read (for example missing pull permission or an unsupported descriptor schema) are reported
and skipped; the command still succeeds unless no component can be read.

The output format decides how much is fetched:
  table: the COMPONENT and VERSION columns, read from the tags only. For each component it lists
    the tags and checks each tag for the OCM annotation with one manifest request; --latest checks every
    tag. No descriptor is fetched. The table has no PROVIDER column.
  yaml, json, ndjson, tree, widetree: in addition fetch the descriptor of every selected version, as before.
--recursive also fetches descriptors and walks the component references.

To list only the component names of a repository (no versions), use "ocm get components <repository>".

Without -o, the default depends on the reference: a listing (a repository reference, or repo//component
without a version) uses the table, while a pinned reference (repo//component:version or @digest) and
--recursive show the tree, because the descriptors are fetched anyway. An explicit -o always wins.

A pinned reference always fetches the descriptor, because that is how it checks the version exists and
verifies the digest.


```
ocm get component-version {reference} [flags]
```

### Examples

```
Getting a single component version:

get component-version ghcr.io/open-component-model//ocm.software/cli:0.12.0
get cv ./path/to/ctf//ocm.software/cli:0.12.0
get cv ./path/to/ctf/component-descriptors/ocm.software/cli:0.12.0
get cv ghcr.io/open-component-model//ocm.software/cli@sha256:<oci-digest>
get cv ghcr.io/open-component-model//ocm.software/cli:0.12.0@jsonNormalisation.v4alpha3+sha256:<signed-digest>

Listing components of a repository (no component in the reference):

get components ghcr.io/open-component-model                  # component names only (fastest, one catalog request)
get cvs ghcr.io/open-component-model                         # COMPONENT and VERSION table (from the tags)
get cvs ghcr.io/open-component-model --latest
get cvs ghcr.io/open-component-model -o yaml                 # descriptors
get cv ghcr.io/open-component-model//ocm.software/cli        # versions of one component

Listing many component versions:

get component-versions ghcr.io/open-component-model//ocm.software/cli
get cvs ghcr.io/open-component-model//ocm.software/cli --output json
get cvs ghcr.io/open-component-model//ocm.software/cli -oyaml

Showing the resources of each component version in the tree output:

get cv ./path/to/ctf//ocm.software/cli:0.12.0 -o widetree
get cvs ghcr.io/open-component-model//ocm.software/cli -o widetree --recursive

Specifying types and schemes:

get cv ctf::github.com/locally-checked-out-repo//ocm.software/cli:0.12.0
get cvs oci::localhost:8080//ocm.software/cli

A registry without TLS needs plainHTTP in the HTTP client configuration; an http:// prefix on the
repository is deprecated and fails without it (see https://ocm.software/docs/changelog/migrate-from-http-prefixes/).
```

### Options

```
      --constraint string     version constraint restricting which versions to output, evaluated by each version's configured scheme; versions with no applicable scheme are retained (default "> 0.0.0-0")
      --display-mode enum     display mode can be used in combination with --recursive
                                static: print the output once the complete component graph is discovered
                                live (experimental): continuously updates the output to represent the current discovery state of the component graph
                              (must be one of [live static]) (default static)
  -h, --help[=true|false]     help for component-version
      --latest[=true|false]   if set, only the latest version of the component is returned
  -o, --output enum           output format:
                                table: COMPONENT and VERSION, read from the tags; no descriptor fetch
                                yaml, json, ndjson, tree, widetree: fetch the descriptor of every selected version
                              Without -o, a listing (a repository reference, or repo//component without a version) uses table, while a
                              pinned reference (repo//component:version or @digest) and --recursive use tree. An explicit -o always wins.
                              To list only the component names, use "ocm get components <repository>".
                              (must be one of [json ndjson table tree widetree yaml]) (default table)
      --recursive int[=-1]    depth of recursion for resolving referenced component versions (0=none, -1=unlimited, >0=levels (not implemented yet))
```

### Options inherited from parent commands

```
      --config stringArray                 supply configuration by a given configuration file.
                                           By default (without specifying custom locations with this flag), the file will be read from one of the well known locations:
                                           1. The path specified in the OCM_CONFIG environment variable
                                           2. The XDG_CONFIG_HOME directory (if set), or the default XDG home ($HOME/.config), or the user's home directory
                                           - $XDG_CONFIG_HOME/ocm/config
                                           - $XDG_CONFIG_HOME/.ocmconfig
                                           - $HOME/.config/ocm/config
                                           - $HOME/.config/.ocmconfig
                                           - $HOME/.ocm/config
                                           - $HOME/.ocmconfig
                                           3. The current working directory:
                                           - $PWD/.ocm/config
                                           - $PWD/.ocmconfig
                                           4. The directory of the current executable:
                                           - $EXE_DIR/.ocm/config
                                           - $EXE_DIR/.ocmconfig
                                           If multiple configuration files are found, they will be merged in the order they are discovered.
                                           Later entries have higher priority.
                                           Using the option, the specified configuration file(s) will be used instead of the lookup above.
                                           Use "-" to read configuration documents from stdin. It is an entry like any other: on its own it
                                           replaces the lookup above, so add --config <file> to keep a file, and a repeated "-" is ignored.
                                           Other documents on stdin stay there for commands that read it, such as transfer with --transfer-spec -.
      --logformat enum                     set the log output format that is used to print individual logs
                                              json: Output logs in JSON format, suitable for machine processing
                                              text: Output logs in human-readable text format, suitable for console output
                                              the interactive progress display needs a terminal and the text format; any other format prints its records in full instead
                                           (must be one of [json text]) (default text)
      --loglevel enum                      sets the logging level
                                              debug: Show all logs including detailed debugging information
                                              info:  Show informational messages and above
                                              warn:  Show warnings and errors only (default)
                                              error: Show errors only
                                           (must be one of [debug error info warn]) (default info)
      --logoutput enum                     set the log output destination
                                              stdout: Write logs to standard output
                                              stderr: Write logs to standard error, useful for separating logs from normal output
                                           (must be one of [stderr stdout]) (default stderr)
      --plugin-directory string            default directory path for ocm plugins. (default "$HOME/.config/ocm/plugins")
      --plugin-shutdown-timeout duration   Timeout for plugin shutdown. If a plugin does not shut down within this time, it is forcefully killed (default 10s)
      --temp-folder string                 Specify a custom temporary folder path for filesystem operations.
      --working-directory string           Specify a custom working directory path to load resources from.
```

### SEE ALSO

* [ocm get]({{< relref "ocm_get.md" >}})	 - Get anything from OCM

