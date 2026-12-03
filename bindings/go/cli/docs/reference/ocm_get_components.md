---
title: ocm get components
description: Get the component names of an OCM repository.
suppressTitle: true
toc: true
sidebar:
  collapsed: true
---

## ocm get components

Get the component names of an OCM repository

### Synopsis

Get the component names of an OCM repository.

This lists the component names of a repository from the registry catalog (for an OCI registry) or from the
index (for a CTF archive). The catalog scan is usually one or two requests; a registry that pages its catalog
can need more. It lists no versions and fetches no component descriptors, so it is the fastest way to answer
"which components are in this repository".

The argument is a repository reference, for example a registry (with an optional sub-path) or a CTF archive.
A component reference (repo//component) is rejected: use "ocm get cv <reference>" instead.

To list the versions of the components, use "ocm get cv <repository>". To list the versions of one
component, use "ocm get cv <repository>//<component>".

The aliases "component", "comp", "comps" and "c" moved here from "ocm get cv". They now list
component names; the versions of a component are still "ocm get cv".


```
ocm get components {reference} [flags]
```

### Examples

```
# List the component names of an OCI registry
get components ghcr.io/open-component-model

# List the component names below a sub-path
get components ghcr.io/open-component-model/sub/path

# List the component names of a CTF archive
get components ./path/to/ctf

# As a JSON list of objects
get components ghcr.io/open-component-model -o json
```

### Options

```
  -h, --help[=true|false]   help for components
  -o, --output enum         output format:
                              table (default): a single COMPONENT column
                              json, yaml, ndjson: a list of {"component": "<name>"} objects
                            (must be one of [json ndjson table yaml]) (default table)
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

