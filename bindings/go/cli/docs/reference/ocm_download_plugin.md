---
title: ocm download plugin
description: Download plugin binaries from a component version.
suppressTitle: true
toc: true
sidebar:
  collapsed: true
---

## ocm download plugin

Download plugin binaries from a component version.

### Synopsis

Download a plugin binary from a component version located in a component version.

This command fetches a specific plugin resource from the given OCM component version and stores it at the specified output location.
The plugin binary can be identified by resource name and version, with optional extra identity parameters for platform-specific binaries.

Resources can be accessed either locally or via a plugin that supports remote fetching, with optional credential resolution.

A reference can pin the component version with a digest: "{component}[:{version}]@sha256:<hex>" (OCI digest
of the artifact the component version is stored as, which local resources are then read from) or
"{component}:{version}@jsonNormalisation.v4alpha3+sha256:<hex>" (normalized: the digest signatures sign).
See "ocm get cv --help" for when to use which. The plugin binary is then verified against its digest in the pinned descriptor.

```
ocm download plugin [flags]
```

### Examples

```
 # Download a plugin binary with resource name '<my-plugin-component>' and version '<version>'
  ocm download plugin <oci-repository>//<my-plugin-component>:<version>

  # Download a platform-specific plugin binary with extra identity parameters with specified output location.
  ocm download plugin <oci-repository>//<my-plugin-component>:<version> --extra-identity os=linux,arch=amd64 --output ./plugins/ocm-plugin-linux-amd64
```

### Options

```
      --extra-identity strings         extra identity parameters for resource matching (e.g., os=linux,arch=amd64)
  -h, --help[=true|false]              help for plugin
      --output string                  output folder to download the plugin binary to (default $HOME/.config/ocm/plugins)
  -f, --output-format enum             output format of the plugin information, defaults to table
                                       (must be one of [json table yaml]) (default table)
      --plugin-type string             type of the plugin resource in the component version containing the plugin binary (default "ocmPlugin")
      --resource-version string        version of the plugin resource to download (optional, defaults to component version)
      --skip-validation[=true|false]   skip validation of the downloaded plugin binary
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
      --portable-idle-timeout duration     idle execution timeout for portable (WebAssembly) plugin calls; 0 (default) means no timeout
      --portable-plugin-directory string   directory path for portable (WebAssembly) ocm plugins.
      --temp-folder string                 Specify a custom temporary folder path for filesystem operations.
      --working-directory string           Specify a custom working directory path to load resources from.
```

### SEE ALSO

* [ocm download]({{< relref "ocm_download.md" >}})	 - Download anything from OCM

