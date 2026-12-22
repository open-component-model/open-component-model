//go:build !wasip1

package portable_test

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json/v2"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"ocm.software/open-component-model/bindings/go/plugin/manager/types"
	"ocm.software/open-component-model/bindings/go/plugin/portable"
	"ocm.software/open-component-model/bindings/go/runtime"
)

// configEnvelope marshals the plugin-config document exactly the way the
// manager does for a registered plugin: the mtypes.Config wire format that is
// the portable counterpart of the native --config argv document.
func configEnvelope(t *testing.T, cfg types.Config) []byte {
	t.Helper()
	data, err := json.Marshal(cfg, runtime.JSONOptions)
	require.NoError(t, err)
	return data
}

func testSaltEntry(t *testing.T, salt string) *runtime.Raw {
	t.Helper()
	var raw runtime.Raw
	require.NoError(t, json.Unmarshal([]byte(`{"type":"portableTestConfig/v1alpha1","salt":"`+salt+`"}`), &raw, runtime.JSONOptions))
	return &raw
}

// TestPortablePluginConfigDeliveredToGuest proves the S3 consume side at the
// runner level: a plugin with an attached config document finds it as the
// /abi/config file at instantiation, and the guest's result is a deterministic
// function of the configuration it read (digest = sha256(name@version@salt)).
func TestPortablePluginConfigDeliveredToGuest(t *testing.T) {
	wasm := buildReactor(t, "./internal/configcapsguest")

	runner := portable.NewRunner(t.Context())
	t.Cleanup(func() { _ = runner.Close(context.WithoutCancel(t.Context())) })

	plugin, err := runner.Load(t.Context(), "configcapsguest", wasm, portable.DigestProcessorContract)
	require.NoError(t, err)
	t.Cleanup(func() { _ = plugin.Close(context.WithoutCancel(t.Context())) })

	plugin.AttachConfig(configEnvelope(t, types.Config{
		ID:          "configcapsguest",
		ConfigTypes: []*runtime.Raw{testSaltEntry(t, "super-salt")},
	}))

	req := portable.Request{ResourceName: "example-resource", ResourceVersion: "v1.2.3"}
	res, err := plugin.Invoke(t.Context(), portable.ExportProcessResourceDigest, req)
	require.NoError(t, err)
	require.Nil(t, res.Err)

	sum := sha256.Sum256([]byte(req.ResourceName + "@" + req.ResourceVersion + "@super-salt"))
	require.Equal(t, "sha256:"+hex.EncodeToString(sum[:]), res.Response.Digest)

	// Every instantiation gets a fresh copy of the document: a second call
	// with different resource data still sees the same configuration.
	res2, err := plugin.Invoke(t.Context(), portable.ExportProcessResourceDigest,
		portable.Request{ResourceName: "other", ResourceVersion: "v9"})
	require.NoError(t, err)
	require.Nil(t, res2.Err)
	sum2 := sha256.Sum256([]byte("other@v9@super-salt"))
	require.Equal(t, "sha256:"+hex.EncodeToString(sum2[:]), res2.Response.Digest)
}

// TestPortablePluginConfigMissingIsAGuestError proves the negative at the
// runner level: when no config was attached, NO config file exists in the
// descriptor directory. The guest (which declared the type) reports that as a
// structured error rather than silently computing a wrong digest.
func TestPortablePluginConfigMissingIsAGuestError(t *testing.T) {
	wasm := buildReactor(t, "./internal/configcapsguest")

	runner := portable.NewRunner(t.Context())
	t.Cleanup(func() { _ = runner.Close(context.WithoutCancel(t.Context())) })

	plugin, err := runner.Load(t.Context(), "configcapsguest", wasm, portable.DigestProcessorContract)
	require.NoError(t, err)
	t.Cleanup(func() { _ = plugin.Close(context.WithoutCancel(t.Context())) })

	res, err := plugin.Invoke(t.Context(), portable.ExportProcessResourceDigest,
		portable.Request{ResourceName: "r", ResourceVersion: "v1"})
	require.NoError(t, err, "the guest reporting a missing config is a plugin failure, not a transport one")
	require.NotNil(t, res.Err)
	require.Contains(t, res.Err.Message, "reading config descriptor")

	// An explicitly attached EMPTY document is also no document.
	plugin.AttachConfig(nil)
	res, err = plugin.Invoke(t.Context(), portable.ExportProcessResourceDigest,
		portable.Request{ResourceName: "r", ResourceVersion: "v1"})
	require.NoError(t, err)
	require.NotNil(t, res.Err)
	require.Contains(t, res.Err.Message, "reading config descriptor")
}

// TestPortablePluginConfigDocumentMatchesNativeWireFormat pins the envelope
// shape: the document a portable guest receives carries the same JSON a native
// plugin receives on --config (id, idleTimeout in nanoseconds, configTypes with
// the raw entries). The portable connection type has no meaning and stays
// empty; idleTimeout is absent when no timeout is configured.
func TestPortablePluginConfigDocumentMatchesNativeWireFormat(t *testing.T) {
	data := configEnvelope(t, types.Config{
		ID:          "p",
		ConfigTypes: []*runtime.Raw{testSaltEntry(t, "s")},
	})
	var generic map[string]any
	require.NoError(t, json.Unmarshal(data, &generic))
	require.Equal(t, "p", generic["id"])
	require.Equal(t, "", generic["type"], "portable has no connection type; the field stays empty")
	require.NotContains(t, generic, "idleTimeout", "no configured timeout means the field is omitted")
	require.Contains(t, generic, "configTypes")

	withTimeout := configEnvelope(t, types.Config{
		ID:          "p",
		IdleTimeout: func() *types.Duration { d := types.Duration(5 * time.Second); return &d }(),
		ConfigTypes: []*runtime.Raw{testSaltEntry(t, "s")},
	})
	var genericTimeout map[string]any
	require.NoError(t, json.Unmarshal(withTimeout, &genericTimeout))
	require.Equal(t, float64(5*time.Second), genericTimeout["idleTimeout"], "durations are integer nanoseconds, as on the native channel")
}
