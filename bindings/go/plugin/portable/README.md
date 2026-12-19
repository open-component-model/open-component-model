# Portable plugins (WebAssembly)

Implementation of the **portable** (WebAssembly) plugin kind from
[ADR-0036](../../../docs/adr/0036_plugin_sandboxing_and_portability.md).

It provides the host↔portable-plugin transport and runs a zero-privilege
portable plugin end to end. This is work in progress: it is not yet wired into
the plugin manager, and the privilege model is not yet implemented.

## What is here

- `abi.go` — the transport and dispatch contract: the four descriptor stream
  names (`input`/`output`/`error`/`log`), the export-name constants and the
  `Contract` type (which codifies the digestprocessor contract as the set of
  WebAssembly exports a plugin must provide), and the CBOR
  `Request`/`Response`/`Error` types.
- `runner.go` — the host side. `Runner.Load` compiles a module and **verifies it
  exports every method the contract requires**, rejecting a plugin that claims a
  contract but omits a method — the host, not the guest, enforces completeness,
  at load time. `Plugin.Invoke` calls a method **by its export name** (dispatch
  is per export, the analog of a native plugin's HTTP-route mux). It realizes the
  ADR's four descriptors as files in a single preopened directory (the guest's
  whole world): it writes the CBOR request to `input`, instantiates the module as
  a reactor, calls the export, then reads the response from `output`, a structured
  `Error` from `error`, and diagnostics from `log`. `Invoke` returns a `Result`
  that keeps a plugin's structured failure (`Result.Err`) distinct from a
  successful `Response` and from log output; the Go `error` return is reserved for
  host/transport failures. The guest gets no ambient authority (only that one
  directory — no network, no host functions).
- `internal/digestguest/main.go` — an example portable plugin, a reactor built
  `GOOS=wasip1 GOARCH=wasm -buildmode=c-shared`, used by the runner's test. It is
  a heavily modified copy of the digestprocessor test plugin
  (`../internal/testplugin-digester`). **Each contract method is a distinct
  `//go:wasmexport` function**, not a branch of a method switch: the author
  expresses "I implement this method" by exporting it and "I do not" by omitting
  it — there is no hand-written method selector or "unknown method" path. It
  needs **no privileges** — pure compute.
- `internal/partialguest/main.go` — a second example reactor that exports only
  one of the two contract methods, so the test can show the host rejecting it at
  `Load`.
- `runner_test.go` — builds the reactors at test time and exercises the happy
  path, host rejection of a missing export at load, and the structured
  runtime-error path.

Kind-aware discovery and the separate per-kind directory invariants live next to
the real discovery code in `../manager/discovery.go` (`DiscoverPortablePlugins`), with
tests in `../manager/discovery_test.go`.

## Run

```sh
# from bindings/go
go test ./plugin/portable/...
go test ./plugin/manager/ -run TestDiscoverPortablePlugins
```

## Not yet implemented

- Privilege host functions + casbin per-call enforcement and the startup gate.
- Download + grant commands and wiring into the plugin manager.
- Bulk-blob passing by `types.Location` (preopened per-blob paths); the current
  prototype only exchanges the small CBOR request/response over the descriptors.
