---
title: "Trace a Transfer with OpenTelemetry"
description: "Follow one ocm transfer cv run in Jaeger: start a collector, turn tracing on, and read the spans to find slow or failing steps."
icon: "🔭"
weight: 112
toc: true
hasMermaid: true
---

A transfer reads descriptors, resolves references, and moves blobs between
repositories. When it is slow or fails, a trace shows which step is the cause.
In this tutorial you send the trace of one transfer to a local Jaeger instance
and read it.

{{< callout context="caution" title="Experimental" >}}
Tracing is experimental. Span names, attributes, and defaults may change in a
future release.
{{< /callout >}}

## What You'll Learn

By the end of this tutorial, you will:

- Turn tracing on for the OCM CLI with the standard OpenTelemetry variables
- Read the spans of a transfer and find a component and its HTTP requests
- Connect a log record to its trace

## How It Works

```mermaid
flowchart LR
    A[CTF archive] -- "ocm transfer cv" --> B[(Local registry)]
    A -. "spans over OTLP/HTTP" .-> C[Jaeger]
```

The CLI transfers a component version from a CTF archive to a registry. While
it runs, it sends spans to Jaeger over OTLP/HTTP.

**Estimated time:** ~15 minutes

## Prerequisites

- [OCM CLI]({{< relref "docs/getting-started/ocm-cli-installation.md" >}}) installed
- Docker
- [jq](https://jqlang.org/) for the last step

## Scenario

- **Component:** `github.com/acme.org/traced:1.0.0`
- **Source:** `./transport-archive`
- **Target:** a local registry at `localhost:5001`
- **Collector:** Jaeger at `localhost:4318`, UI at <http://localhost:16686>
- **Working directory:** `/tmp/ocm-tracing`

## Tutorial Steps

{{< steps >}}
{{< step >}}

### Start Jaeger and a registry

Jaeger receives the spans, and the registry is the target of the transfer:

```bash
docker run -d --rm --name jaeger -p 16686:16686 -p 4318:4318 jaegertracing/jaeger:latest
docker run -d --rm --name registry -p 5001:5000 registry:2
```

Open <http://localhost:16686>. You should see the Jaeger UI with no traces yet.

{{< /step >}}

{{< step >}}

### Create a component version

Create the working directory, a resource, and a constructor file:

```bash
mkdir -p /tmp/ocm-tracing && cd /tmp/ocm-tracing
echo "hello tracing" > my-resource.txt
```

```yaml
cat > component-constructor.yaml << 'EOF'
components:
- name: github.com/acme.org/traced
  version: 1.0.0
  provider:
    name: acme.org
  resources:
    - name: mylocalfile
      type: blob
      input:
        type: File/v1
        path: ./my-resource.txt
EOF
```

Build the CTF archive:

```bash
ocm add cv
```

You should see `github.com/acme.org/traced` with version `1.0.0` in the output.

{{< /step >}}

{{< step >}}

### Allow plain HTTP for the local registry

The local registry has no TLS. Allow plain HTTP for this host only:

```yaml
cat > .ocmconfig << 'EOF'
type: generic.config.ocm.software/v1
configurations:
  - type: http.config.ocm.software/v1alpha1
    hosts:
      "localhost:5001":
        plainHTTP: true
EOF
```

The CLI merges `.ocmconfig` from the current directory with your other OCM
configuration.

{{< /step >}}

{{< step >}}

### Turn tracing on

Tracing is off until an OTLP endpoint is set. Point the CLI at Jaeger and keep
every trace:

```bash
export OTEL_EXPORTER_OTLP_ENDPOINT=http://localhost:4318
export OTEL_TRACES_SAMPLER=always_on
```

Without the second line the CLI keeps only 10% of the traces, so most runs
would not show up.

{{< /step >}}

{{< step >}}

### Run the transfer

Write the logs as JSON to a file. You need them in the last step:

```bash
ocm transfer cv --logformat json --loglevel debug \
  ./transport-archive//github.com/acme.org/traced:1.0.0 \
  localhost:5001 2> transfer.log
```

The CLI sends the last spans before it exits.

{{< /step >}}

{{< step >}}

### Read the trace

In the Jaeger UI, select the service `ocm-cli` and click **Find Traces**. Open
the trace named `Transfer.ComponentVersion`.

You should see these spans, from the top down:

- `Transfer.ComponentVersion`: the whole command, with `ocm.transfer.source`
  and `ocm.transfer.target`
- `Transfer.LoadSpec`, `Transfer.ResolveComponentVersions`,
  `Transfer.BuildGraph`, `Transfer.ProcessGraph`: the phases of the transfer
- `Transformation.Process`: one span per node of the transfer graph
- `Transformer.*` and `Repository.*`: the steps that read from the archive and
  write to the registry
- `HTTP` spans: the requests to `localhost:5001`

The width of a span is its duration. The widest spans show where the transfer
spends its time.

{{< /step >}}

{{< step >}}

### Find the spans of one component

Go back to the search page and enter this in **Tags**:

```text
ocm.component.name=github.com/acme.org/traced
```

Click **Find Traces**. The trace matches, and its HTTP spans carry the tag too:
child spans inherit the component and resource attributes of their parent.

{{< /step >}}

{{< step >}}

### Connect logs to the trace

Copy the trace ID from the Jaeger URL of your trace and filter the log file:

```bash
jq 'select(.trace_id == "<trace id>")' transfer.log
```

You should see the log records of this run. Each one carries `trace_id`,
`span_id`, and `trace_flags`.

{{< /step >}}
{{< /steps >}}

## What you've learned

- The CLI traces when `OTEL_EXPORTER_OTLP_ENDPOINT` is set, with no flag and no OCM config
- The default sampler keeps 10% of the traces, and `always_on` keeps all
- `Transfer.ComponentVersion` is the root span of a transfer, with phases, graph nodes, and HTTP requests below it
- A search by `ocm.component.name` also finds the HTTP requests of that component
- Log records carry the trace ID while tracing is on

## Check your understanding

- [ ] Why can a run be missing in Jaeger although the endpoint is correct?
- [ ] Which span would you open first when one resource uploads slowly?
- [ ] How do you turn tracing off again?

{{< details "Answers & Explanations">}}

- **Question 1:** The default sampler keeps 10% of the traces. Set `OTEL_TRACES_SAMPLER=always_on`.
- **Question 2:** The `Transformation.Process` span of that resource, then its `Transformer.*` and HTTP children.
- **Question 3:** Unset `OTEL_EXPORTER_OTLP_ENDPOINT` and `OTEL_EXPORTER_OTLP_TRACES_ENDPOINT`. To turn it off for the CLI only where the endpoint is set for every program, set `OTEL_SDK_DISABLED=true`.

{{< /details >}}

## Troubleshooting

### Problem: Jaeger shows no service `ocm-cli`

**Cause:** The variables are not set in the shell that ran the transfer, or the
sampler dropped the trace.

**Fix:**

```bash
export OTEL_EXPORTER_OTLP_ENDPOINT=http://localhost:4318
export OTEL_TRACES_SAMPLER=always_on
```

### Problem: the log shows `traces export: ... connection refused`

**Cause:** Jaeger is not reachable on port `4318`. The transfer itself is not affected.

**Fix:**

```bash
docker ps --filter name=jaeger
```

## Cleanup

```bash
docker stop jaeger registry
unset OTEL_EXPORTER_OTLP_ENDPOINT OTEL_TRACES_SAMPLER
rm -rf /tmp/ocm-tracing
```

{{< callout context="caution" >}}
This deletes the CTF archive and the traces in Jaeger.
{{< /callout >}}

## Next steps

- [Transfer Component Versions]({{< relref "docs/guides/transfer/transfer-component-versions.md" >}})
- [Configure HTTP Behaviour]({{< relref "docs/guides/transfer/configure-http.md" >}})

## Related documentation

- [OpenTelemetry environment variables](https://opentelemetry.io/docs/specs/otel/configuration/sdk-environment-variables/)
- [Concept: Transfer]({{< relref "docs/concepts/transfer-concept.md" >}})
