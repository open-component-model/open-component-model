---
title: ocm scan component-version
description: Scan the resources of a component version for compliance findings.
suppressTitle: true
toc: true
sidebar:
  collapsed: true
---

## ocm scan component-version

Scan the resources of a component version for compliance findings

### Synopsis

Scan the resources of a component version for compliance findings, such as known
vulnerabilities, and assess what is found.

Everything happens in this process, with the configuration and the credentials of the CLI:
the component version is resolved, its resources are downloaded and handed to a scanner, and
the findings are categorised by the triage policy. No service and no database is involved,
and nothing is stored.

The format of a component reference is:

	[type::]{repository}/[valid-prefix]/{component}[:version][@digest]

For valid prefixes {component-descriptors|none} are available. If <none> is used, it defaults to "component-descriptors".
For known types, currently only {OCIRepository|CommonTransportFormat} are supported, which can be shortened to {OCI|oci|CTF|ctf}
respectively. Without a version the latest version of the component is scanned. See
"ocm get cv --help" for how a digest pins the component version.

The scanner is chosen with --scanner:

- "trivy" runs the trivy command, which must be on PATH, and reports vulnerabilities. Its
  vulnerability database is downloaded on the first run and updated when it is due. Its
  Java index database (about 1 GiB) is not: a resource that holds Java archives fails to
  scan until the command is run with --java-db, which downloads it as well.
- "grype" runs the grype command, which must be on PATH, and reports vulnerabilities.
- "license" reads the licences of the packages from SBOMs, without any tool.
- Any other name is a scanner service configured under that name in a
  "scan.config.ocm.software" entry of the OCM configuration. Such an entry also takes
  precedence over the local scanner of the same name.

The local scanners are configured by "trivy.scanner.config.ocm.software" and
"grype.scanner.config.ocm.software" entries of the OCM configuration (binary, cacheDir,
database repositories, timeouts).

A scanner that only reads SBOMs (license) needs a second scanner that takes the inventory of
content: --sbom-from, by default what the scan configuration names for the scanner (sbomFrom),
else trivy. Its SBOMs are scanned, its findings are not reported.

An artifact with several platforms, such as a multi-arch image, is always scanned on every
platform; a finding lists the platforms it was found on. With --mode the scan can be told to
use SBOMs attached to a resource instead of its content: "sbom" fails for a resource unless
an SBOM covers every one of its platforms, "sbom_with_binary_fallback" scans the content
then. Producer SBOMs usually yield fewer findings than the content.

Findings are categorised by the triage policy of a "triage.config.ocm.software" entry of the
OCM configuration, or the built-in policy. Rescorings (--rescorings) change the effective
severity of findings; the file has the form of the rescorings of an Open Delivery Gear
service. There is no history: every finding counts as discovered today, and due dates are
relative to today.

The command fails when a resource could not be scanned, and with --fail-on when a finding
is at or above the given severity after rescoring.

```
ocm scan component-version {reference} [flags]
```

### Examples

```
Scanning every resource of a component version with a local trivy:

scan component-version ghcr.io/open-component-model//ocm.software/cli:0.17.0
scan cv ./path/to/ctf//ocm.software/cli:0.17.0 -o json

Scanning one resource, and failing on effective findings of severity HIGH or worse:

scan cv ghcr.io/open-component-model//ocm.software/cli:0.17.0 --identity name=image --fail-on HIGH

Scanning referenced component versions as well, applying rescorings:

scan cv ghcr.io/open-component-model//ocm.software/cli:0.17.0 --recursive --rescorings rescorings.yaml

Listing the licences of the packages in the resources:

scan cv ghcr.io/open-component-model//ocm.software/cli:0.17.0 --scanner license
```

### Options

```
      --concurrency int               number of resources scanned at the same time (default 2)
      --fail-on string                fail when a finding is at or above this severity after rescoring: the id of a categorisation of the triage policy, for example HIGH. A finding is compared with the value the categorisation has for findings of its own type; where its type has no categorisation of that id, with the value of the first finding type of the policy that has one
  -h, --help[=true|false]             help for component-version
      --identity stringArray          identity of a resource to scan, for example "name=image,architecture=amd64"; can be given more than once. Without it every resource is scanned
      --java-db[=true|false]          local trivy only: also download the Java index database (about 1 GiB), which scanning Java archives needs
      --mode enum                     what is scanned
                                        binary: the content of the resource
                                        sbom: the SBOMs attached to the resource; fails without an SBOM for every platform
                                        sbom_with_binary_fallback: the SBOMs attached to the resource when they cover every platform, else its content
                                      (must be one of [binary sbom sbom_with_binary_fallback]) (default binary)
  -o, --output enum                   output format of the findings
                                      (must be one of [json table yaml]) (default table)
      --recursive[=true|false]        also scan the component versions referenced, directly or indirectly
      --rescorings string             file with rescorings to apply, in YAML or JSON: a list, or an object with the member "rescorings"
      --sbom-from string              name of the scanner that takes the inventory of content for a --scanner that only reads SBOMs. Without the flag, the sbomFrom of the scanner in the scan configuration is used when it has one (default "trivy")
      --scanner string                name of the scanner: a scanner service of the scan configuration, or one of the local scanners trivy, grype, license (default "trivy")
      --skip-db-update[=true|false]   do not download or update the vulnerability database of a local scanner; fails when there is none. A local trivy then scans with the database that is there whatever its age, where it otherwise replaces one that is older than the dbMaxAge of its configuration (120h)
      --type stringArray              scan only resources of this type; can be given more than once. Without it the resources of the types the scanner supports are scanned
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

* [ocm scan]({{< relref "ocm_scan.md" >}})	 - Scan component versions for compliance findings

