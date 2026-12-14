package portable_test

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"os"
	"os/exec"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/require"

	"ocm.software/open-component-model/bindings/go/plugin/portable"
)

// buildReactor compiles a wasip1 reactor module from the given package (relative
// to this directory) and returns the module bytes. Building at test time avoids
// committing a binary artifact and keeps the test hermetic. A reactor
// (-buildmode=c-shared) exports its //go:wasmexport functions and does not run
// main on instantiation.
func buildReactor(t *testing.T, pkg string) []byte {
	t.Helper()
	out := filepath.Join(t.TempDir(), "guest.wasm")
	cmd := exec.CommandContext(t.Context(), "go", "build", "-buildmode=c-shared", "-o", out, pkg)
	cmd.Env = append(os.Environ(), "GOOS=wasip1", "GOARCH=wasm")
	if output, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("building wasm reactor %s failed: %v\n%s", pkg, err, output)
	}
	wasm, err := os.ReadFile(out)
	require.NoError(t, err)
	return wasm
}

// TestPortablePluginHappyPath loads a plugin, verifies it against the contract,
// and calls a method export: the host writes a CBOR request to the input
// descriptor, calls the export by name, and reads the CBOR response from the
// output descriptor. The log descriptor carries diagnostics and is distinct
// from the (empty) error descriptor.
func TestPortablePluginHappyPath(t *testing.T) {
	wasm := buildReactor(t, "./internal/digestguest")
	logs := captureSlog(t)

	runner := portable.NewRunner(t.Context())
	t.Cleanup(func() { _ = runner.Close(context.WithoutCancel(t.Context())) })

	plugin, err := runner.Load(t.Context(), "digestguest", wasm, portable.DigestProcessorContract)
	require.NoError(t, err)
	t.Cleanup(func() { _ = plugin.Close(context.WithoutCancel(t.Context())) })

	req := portable.Request{ResourceName: "example-resource", ResourceVersion: "v1.2.3"}
	res, err := plugin.Invoke(t.Context(), portable.ExportProcessResourceDigest, req)
	require.NoError(t, err)
	require.Nil(t, res.Err, "a successful call must not write to the error descriptor")

	require.Equal(t, req.ResourceName, res.Response.ResourceName)
	require.Equal(t, req.ResourceVersion, res.Response.ResourceVersion)

	sum := sha256.Sum256([]byte(req.ResourceName + "@" + req.ResourceVersion))
	require.Equal(t, "sha256:"+hex.EncodeToString(sum[:]), res.Response.Digest)

	// The guest's diagnostics were re-emitted into the host logger (with plugin
	// provenance), not retained on the Result.
	out := logs()
	require.Contains(t, out, "processing example-resource@v1.2.3")
	require.Contains(t, out, `"plugin":"digestguest"`)
	require.Contains(t, out, `"kind":"portable"`)
}

// TestPortablePluginMissingExportRejectedAtLoad is the host-side contract
// enforcement: a module that does not export every method the contract requires
// is rejected at Load, before any call. The plugin author expresses "I do not
// implement this method" simply by not exporting it; the host, not the guest,
// turns that into an error.
func TestPortablePluginMissingExportRejectedAtLoad(t *testing.T) {
	// partialguest exports ProcessResourceDigest but not GetIdentity.
	wasm := buildReactor(t, "./internal/partialguest")

	runner := portable.NewRunner(t.Context())
	t.Cleanup(func() { _ = runner.Close(context.WithoutCancel(t.Context())) })

	_, err := runner.Load(t.Context(), "digestguest", wasm, portable.DigestProcessorContract)
	require.ErrorContains(t, err, "does not implement contract")
	require.ErrorContains(t, err, portable.ExportGetIdentity)
}

// TestPortablePluginRuntimeError shows the structured-error path for a method
// the plugin DOES export but which fails at runtime: the failure arrives as a
// CBOR Error on the error descriptor (Result.Err), not as a crash and not as a
// Response. This is distinct from the missing-export case above.
func TestPortablePluginRuntimeError(t *testing.T) {
	wasm := buildReactor(t, "./internal/digestguest")

	runner := portable.NewRunner(t.Context())
	t.Cleanup(func() { _ = runner.Close(context.WithoutCancel(t.Context())) })

	plugin, err := runner.Load(t.Context(), "digestguest", wasm, portable.DigestProcessorContract)
	require.NoError(t, err)
	t.Cleanup(func() { _ = plugin.Close(context.WithoutCancel(t.Context())) })

	res, err := plugin.Invoke(t.Context(), portable.ExportGetIdentity, portable.Request{})
	require.NoError(t, err, "a plugin-reported failure is not a host/transport error")
	require.NotNil(t, res.Err)
	require.Contains(t, res.Err.Message, "not supported")
	require.Empty(t, res.Response.Digest)
}
