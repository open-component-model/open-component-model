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
severity of findings. The file is one of:

- rescorings in the form an Open Delivery Gear service has them, each with its scope. One
  that says why a finding does not count ("justification", one of the status justifications
  of VEX) must be to a severity of value 0.
- a VEX document: OpenVEX 0.2.0, or a CycloneDX document whose vulnerabilities carry an
  analysis. A statement that says "not_affected" or "fixed" rescores the findings it is
  about to the severity of value 0 and keeps its justification; any other statement changes
  nothing. A statement about a product applies to the resource whose artifact the product
  is, by digest; one about a package alone applies wherever the package is found. How far
  such a rescoring reaches is given by --rescoring-scope; in one run that only matters for
  what the output says.

There is no history: every finding counts as discovered today, and due dates are relative
to today.

Beside the table and its JSON and YAML form, the output can be a document other tools read
(-o):

- "cyclonedx": one CycloneDX 1.6 BOM about the component version, with a component per
  resource, the packages findings were reported for nested in it, and the vulnerabilities
  with their analysis (state, justification, detail). Licences are licences of their
  package. A resource that was skipped or failed is a component whose properties say so.
- "openvex": an OpenVEX 0.2.0 document with a statement per vulnerability, the artifact of
  the resource as product and the package as subcomponent. Skipped and failed resources
  have no statements.
- "sarif": a SARIF 2.1.0 log with a result per finding, whose level follows the effective
  severity; a finding that was rescored to need no attention is suppressed. Skipped and
  failed resources are notifications of the run.

What a format has no member for (effective severity, due date, scope of the rescoring,
platforms, triage policy) is written as properties named "ocm.software:odg:<name>", in
OpenVEX as text in the status notes. Findings that are no vulnerabilities have a place only
in SARIF and, for licences, in CycloneDX.

The command fails when a resource could not be scanned, and with --fail-on when a finding
is at or above the given severity after rescoring, whatever the output format.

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

Writing what was found and decided as documents other tools read, and applying a VEX
document of the supplier of an image:

scan cv ghcr.io/open-component-model//ocm.software/cli:0.17.0 -o cyclonedx > cli.cdx.json
scan cv ghcr.io/open-component-model//ocm.software/cli:0.17.0 -o sarif > cli.sarif
scan cv ghcr.io/open-component-model//ocm.software/cli:0.17.0 --rescorings supplier.openvex.json --rescoring-scope single -o openvex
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
                                        table, json, yaml: the findings as the command has them
                                        cyclonedx: a CycloneDX 1.6 BOM with vulnerabilities and their analysis (VEX)
                                        openvex: an OpenVEX 0.2.0 document
                                        sarif: a SARIF 2.1.0 log
                                      (must be one of [cyclonedx json openvex sarif table yaml]) (default table)
      --recursive[=true|false]        also scan the component versions referenced, directly or indirectly
      --rescoring-scope enum          how far a rescoring reaches that is read from a VEX document
                                        artefact: every version of the resource
                                        single: this version of the resource
                                        component: every resource of the component
                                        global: every resource
                                      (must be one of [artefact component global single]) (default artefact)
      --rescorings string             file with rescorings to apply: rescorings in YAML or JSON (a list, or an object with the member "rescorings"), or a VEX document (OpenVEX, or CycloneDX with analyses)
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

