package portable_test

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"sync"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"ocm.software/open-component-model/bindings/go/plugin/portable"
)

// TestPortablePluginConcurrentInvokes proves concurrency isolation: many
// parallel Invoke calls on ONE loaded Plugin each get their own correct
// result, with no cross-call state leakage. This validates the design choice
// of instantiating a fresh module instance per invocation (no shared mutable
// guest state) and that the host owns whether calls run in parallel.
func TestPortablePluginConcurrentInvokes(t *testing.T) {
	wasm := buildReactor(t, "./internal/digestguest")
	_ = captureSlog(t) // the guest logs per call; capture to keep output quiet

	runner := portable.NewRunner(t.Context())
	t.Cleanup(func() { _ = runner.Close(context.WithoutCancel(t.Context())) })

	plugin, err := runner.Load(t.Context(), "digestguest", wasm, portable.DigestProcessorContract)
	require.NoError(t, err)
	t.Cleanup(func() { _ = plugin.Close(context.WithoutCancel(t.Context())) })

	const n = 16
	var wg sync.WaitGroup
	errs := make([]error, n)
	gotDigest := make([]string, n)
	wantDigest := make([]string, n)

	for i := 0; i < n; i++ {
		name := fmt.Sprintf("resource-%d", i)
		version := fmt.Sprintf("v%d.0.0", i)
		sum := sha256.Sum256([]byte(name + "@" + version))
		wantDigest[i] = "sha256:" + hex.EncodeToString(sum[:])

		wg.Add(1)
		go func(i int, name, version string) {
			defer wg.Done()
			res, err := plugin.Invoke(t.Context(), portable.ExportProcessResourceDigest,
				portable.Request{ResourceName: name, ResourceVersion: version})
			if err != nil {
				errs[i] = err
				return
			}
			if res.Err != nil {
				errs[i] = fmt.Errorf("guest error: %s", res.Err.Message)
				return
			}
			// Each call must echo ITS OWN request and compute ITS OWN digest;
			// any cross-call leakage would mismatch here.
			if res.Response.ResourceName != name || res.Response.ResourceVersion != version {
				errs[i] = fmt.Errorf("response identity mismatch: got %s@%s want %s@%s",
					res.Response.ResourceName, res.Response.ResourceVersion, name, version)
				return
			}
			gotDigest[i] = res.Response.Digest
		}(i, name, version)
	}
	wg.Wait()

	for i := 0; i < n; i++ {
		require.NoErrorf(t, errs[i], "invoke %d", i)
		assert.Equalf(t, wantDigest[i], gotDigest[i], "digest for resource %d (isolation check)", i)
	}
}
