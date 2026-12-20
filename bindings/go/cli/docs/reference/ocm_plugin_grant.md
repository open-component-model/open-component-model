---
title: ocm plugin grant
description: Emit a plugin-privileges configuration granting privileges to a plugin.
suppressTitle: true
toc: true
sidebar:
  collapsed: true
---

## ocm plugin grant

Emit a plugin-privileges configuration granting privileges to a plugin.

### Synopsis

Emit a plugin-privileges configuration document that grants one or more privileges to a portable plugin.

The command prints an OCM configuration document (type plugin.privileges.config.ocm.software)
to standard output, or to the file given by --output. It does NOT modify your OCM configuration;
supply the emitted document to a later command with --config, or merge it into your own config.

Each --grant is either a bare privilege type (a broad grant that matches any resource of that type)
or "type=identity", where identity is a runtime identity string ("key=value,key2=value2") that scopes
the grant to a specific resource.

```
ocm plugin grant <plugin-id> [flags]
```

### Examples

```
  # Grant a portable plugin a broad outbound-connection privilege, printing the config to stdout.
  ocm plugin grant my-plugin --grant OutboundConnection

  # Grant two privileges, one scoped to a specific host, writing the config to a file.
  ocm plugin grant my-plugin --grant fs:temp --grant 'OutboundConnection=hostname=example.com,port=443' --output grants.yaml

  # Use the emitted grants with a later command.
  ocm --config grants.yaml --portable-plugin-directory ./plugins add component-version ...
```

### Options

```
      --grant stringArray   a privilege to grant: "type" (broad) or "type=identity" (scoped); repeatable
  -h, --help[=true|false]   help for grant
      --output string       file to write the configuration document to (default: standard output)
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

* [ocm plugin]({{< relref "ocm_plugin.md" >}})	 - Manage OCM plugins

