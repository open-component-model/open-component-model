package manager

import (
	"bytes"
	"context"
	"encoding/json/v2"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	genericv1 "ocm.software/open-component-model/bindings/go/configuration/generic/v1/spec"
	"ocm.software/open-component-model/bindings/go/plugin/internal/dummytype"
	dummyv1 "ocm.software/open-component-model/bindings/go/plugin/internal/dummytype/v1"
	"ocm.software/open-component-model/bindings/go/plugin/internal/osutil"
	credentialpluginv1 "ocm.software/open-component-model/bindings/go/plugin/manager/contracts/credentialplugin/v1"
	ocmrepositoryv1 "ocm.software/open-component-model/bindings/go/plugin/manager/contracts/ocmrepository/v1"
	"ocm.software/open-component-model/bindings/go/plugin/manager/types"
	pluginruntime "ocm.software/open-component-model/bindings/go/plugin/manager/types/runtime"
	"ocm.software/open-component-model/bindings/go/runtime"
)

func TestPluginManager(t *testing.T) {
	config := &genericv1.Config{
		Type: runtime.Type{
			Name:    "custom.config",
			Version: "v1",
		},
		Configurations: []*runtime.Raw{
			{
				Type: runtime.Type{
					Name:    "custom.config",
					Version: "v1",
				},
				Data: []byte(`{}`),
			},
		},
	}
	slog.SetLogLoggerLevel(slog.LevelDebug)
	ctx := t.Context()
	baseContext := context.Background()
	pm := NewPluginManager(baseContext)
	require.NoError(t, pm.RegisterPlugins(ctx, filepath.Join("..", "tmp", "testdata")), WithConfiguration(config))
	scheme := runtime.NewScheme()
	dummytype.MustAddToScheme(scheme)
	typ, err := scheme.TypeForPrototype(&dummyv1.Repository{})
	require.NoError(t, err)
	t.Cleanup(func() {
		require.NoError(t, pm.Shutdown(ctx))
		// make sure it's not there but during a proper shutdown now this is removed by the plugin
		if err := os.Remove(osutil.SocketPath("test-plugin-component-version")); err != nil && !os.IsNotExist(err) {
			t.Fatal(fmt.Errorf("error was not nil and not NotFound when clearing the socket: %w", err))
		}
	})

	spec := &dummyv1.Repository{
		Type:    typ,
		BaseUrl: "https://ocm.software/test",
	}
	plugin, err := pm.ComponentVersionRepositoryRegistry.GetComponentVersionRepository(ctx, spec, nil)
	require.NoError(t, err)
	desc, err := plugin.GetComponentVersion(ctx, "test-component", "1.0.0")
	require.NoError(t, err)
	require.Equal(t, "test-component:1.0.0", desc.String())

	blob, response, err := plugin.GetLocalResource(ctx, "test-resource", "v0.0.1", nil)
	require.NoError(t, err)
	reader, err := blob.ReadCloser()
	require.NoError(t, err)
	content, err := io.ReadAll(reader)
	require.NoError(t, err)
	require.Equal(t, "test-resource", string(content))
	require.Equal(t, "test-resource", response.Name)

	sourceBlob, sourceResponse, err := plugin.GetLocalSource(ctx, "test-source", "v0.0.1", nil)
	require.NoError(t, err)
	reader, err = sourceBlob.ReadCloser()
	require.NoError(t, err)
	content, err = io.ReadAll(reader)
	require.NoError(t, err)
	require.Equal(t, "test-source", string(content))
	require.Equal(t, "test-source", sourceResponse.Name)
}

func TestConfigurationPassedToPlugin(t *testing.T) {
	config := &genericv1.Config{
		Type: runtime.Type{
			Version: "v1",
			Name:    "generic.config.ocm.software",
		},
		Configurations: []*runtime.Raw{
			{
				Type: runtime.Type{
					Name:    "custom.config",
					Version: "v1",
				},
				Data: []byte(`{"maximumNumberOfPotatoes":"100"}`),
			},
		},
	}
	writer := &syncBuffer{}
	slog.SetDefault(slog.New(slog.NewTextHandler(writer, &slog.HandlerOptions{
		Level: slog.LevelInfo,
	})))
	ctx := t.Context()
	baseContext := context.Background()
	pm := NewPluginManager(baseContext)
	require.NoError(t, pm.RegisterPlugins(ctx, filepath.Join("..", "tmp", "testdata"), WithConfiguration(config)))
	scheme := runtime.NewScheme()
	dummytype.MustAddToScheme(scheme)
	typ, err := scheme.TypeForPrototype(&dummyv1.Repository{})
	require.NoError(t, err)
	t.Cleanup(func() {
		// make sure it's not there but during a proper shutdown now this is removed by the plugin
		if err := os.Remove(osutil.SocketPath("test-plugin-component-version")); err != nil && !os.IsNotExist(err) {
			t.Fatal(fmt.Errorf("error was not nil and not NotFound when clearing the socket: %w", err))
		}
	})
	spec := &dummyv1.Repository{
		Type:    typ,
		BaseUrl: "test",
	}
	_, err = pm.ComponentVersionRepositoryRegistry.GetComponentVersionRepository(ctx, spec, nil)
	require.NoError(t, err)

	// we need some time for the logs to be streamed back
	require.Eventually(t, func() bool {
		content := writer.String()
		return len(content) > 0 && strings.Contains(content, "maximumNumberOfPotatoes=100")
	}, 1*time.Second, 100*time.Millisecond)

	require.NoError(t, pm.Shutdown(ctx))

	// we need some time for the logs to be streamed back
	require.Eventually(t, func() bool {
		content := writer.String()
		return strings.Contains(content, `maximumNumberOfPotatoes=100`)
	}, 1*time.Second, 100*time.Millisecond)
}

func TestConfigurationPassedToPluginNotFound(t *testing.T) {
	config := &genericv1.Config{
		Type: runtime.Type{
			Version: "v1",
			Name:    "generic.config.ocm.software",
		},
		Configurations: []*runtime.Raw{},
	}
	slog.SetLogLoggerLevel(slog.LevelDebug)
	ctx := t.Context()
	baseContext := context.Background()
	pm := NewPluginManager(baseContext)
	err := pm.RegisterPlugins(ctx, filepath.Join("..", "tmp", "testdata"), WithConfiguration(config))
	require.EqualError(t, err, "failed to add plugin test-plugin-component-version: no configuration found for plugin test-plugin-component-version; requested configuration types: [custom.config/v1]")
}

func TestPluginManagerCancelContext(t *testing.T) {
	config := &genericv1.Config{
		Type: runtime.Type{
			Name:    "custom.config",
			Version: "v1",
		},
		Configurations: []*runtime.Raw{
			{
				Type: runtime.Type{
					Name:    "custom.config",
					Version: "v1",
				},
				Data: []byte(`{}`),
			},
		},
	}
	slog.SetLogLoggerLevel(slog.LevelDebug)
	ctx, cancel := context.WithCancel(context.Background())
	baseContext, baseCancel := context.WithCancel(context.Background()) // a different context
	pm := NewPluginManager(baseContext)
	require.NoError(t, pm.RegisterPlugins(ctx, filepath.Join("..", "tmp", "testdata"), WithConfiguration(config)))
	t.Cleanup(func() {
		require.NoError(t, pm.Shutdown(ctx))
		// normally, this shouldn't exist because shutdown deletes now properly, but sometimes this deletes it earlier.
		if err := os.Remove(osutil.SocketPath("test-plugin-component-version")); err != nil && !os.IsNotExist(err) {
			t.Fatal(fmt.Errorf("error was not nil and not NotFound when clearing the socket: %w", err))
		}
	})

	proto := &dummyv1.Repository{
		Type: runtime.Type{
			Name:    "DummyRepository",
			Version: "v1",
		},
	}
	plugin, err := pm.ComponentVersionRepositoryRegistry.GetComponentVersionRepository(ctx, proto, nil)
	require.NoError(t, err)
	_, err = plugin.GetComponentVersion(context.Background(), "test", "v1.0.0")
	require.NoError(t, err)

	// cancelling the outer context should not shut down the plugin only the ongoing request.
	t.Log("cancelling outer context")
	cancel()
	_, err = plugin.GetComponentVersion(context.Background(), "test", "v1.0.0")
	require.NoError(t, err)
	// require.NoError(t, plugin.Ping(context.Background()))
	t.Log("plugin is still alive, cancelling plugin context")
	baseCancel()
	require.Eventually(t, func() bool {
		_, err = plugin.GetComponentVersion(context.Background(), "test", "v1.0.0")
		return err != nil
	}, 1*time.Second, 100*time.Millisecond)
	t.Log("plugin is stopped")
}

func TestPluginManagerShutdownPlugin(t *testing.T) {
	config := &genericv1.Config{
		Type: runtime.Type{
			Name:    "custom.config",
			Version: "v1",
		},
		Configurations: []*runtime.Raw{
			{
				Type: runtime.Type{
					Name:    "custom.config",
					Version: "v1",
				},
				Data: []byte(`{}`),
			},
		},
	}
	slog.SetLogLoggerLevel(slog.LevelDebug)
	ctx := context.Background()
	baseContext := context.Background() // a different context
	pm := NewPluginManager(baseContext)
	require.NoError(t, pm.RegisterPlugins(ctx, filepath.Join("..", "tmp", "testdata"), WithConfiguration(config)))
	t.Cleanup(func() {
		// make sure it's gone even if the test fails, but ignore the deletion error since it should be removed.
		if err := os.Remove(osutil.SocketPath("test-plugin-component-version")); err != nil && !os.IsNotExist(err) {
			t.Fatal(fmt.Errorf("error was not nil and not NotFound when clearing the socket: %w", err))
		}
	})

	// start the plugin
	proto := &dummyv1.Repository{
		Type: runtime.Type{
			Name:    "DummyRepository",
			Version: "v1",
		},
	}
	plugin, err := pm.ComponentVersionRepositoryRegistry.GetComponentVersionRepository(ctx, proto, nil)
	require.NoError(t, err)
	_, err = plugin.GetComponentVersion(context.Background(), "test", "v1.0.0")
	require.NoError(t, err)

	// cancelling the outer context should not shut down the plugin only the ongoing request.
	require.NoError(t, pm.Shutdown(ctx))
	require.Eventually(t, func() bool {
		_, err = plugin.GetComponentVersion(context.Background(), "test", "v1.0.0")
		return err != nil
	}, 1*time.Second, 100*time.Millisecond)
	require.Eventually(t, func() bool {
		_, err := os.Stat(osutil.SocketPath("test-plugin-component-version"))
		return errors.Is(err, fs.ErrNotExist)
	}, 1*time.Second, 100*time.Millisecond)
}

func TestPluginManagerShutdownWithoutWait(t *testing.T) {
	config := &genericv1.Config{
		Type: runtime.Type{
			Name:    "custom.config",
			Version: "v1",
		},
		Configurations: []*runtime.Raw{
			{
				Type: runtime.Type{
					Name:    "custom.config",
					Version: "v1",
				},
				Data: []byte(`{}`),
			},
		},
	}
	writer := &syncBuffer{}
	slog.SetDefault(slog.New(slog.NewTextHandler(writer, &slog.HandlerOptions{
		Level: slog.LevelInfo,
	})))
	ctx, cancel := context.WithCancel(context.Background())
	baseContext := context.Background() // a different context
	pm := NewPluginManager(baseContext)
	require.NoError(t, pm.RegisterPlugins(ctx, filepath.Join("..", "tmp", "testdata"), WithConfiguration(config)))
	t.Cleanup(func() {
		// make sure it's gone even if the test fails, but ignore the deletion error since it should be removed.
		if err := os.Remove(osutil.SocketPath("test-plugin-component-version")); err != nil && !os.IsNotExist(err) {
			t.Fatal(fmt.Errorf("error was not nil and not NotFound when clearing the socket: %w", err))
		}
	})

	// start the plugin
	proto := &dummyv1.Repository{
		Type: runtime.Type{
			Name:    "DummyRepository",
			Version: "v1",
		},
	}
	plugin, err := pm.ComponentVersionRepositoryRegistry.GetComponentVersionRepository(ctx, proto, nil)
	// plugin, err := componentversionrepository.GetReadWriteComponentVersionRepositoryPluginForType(ctx, pm.ComponentVersionRepositoryRegistry, proto, scheme)
	require.NoError(t, err)
	_, err = plugin.GetComponentVersion(context.Background(), "test", "v1.0.0")
	require.NoError(t, err)

	// Cancelling the shutdown context still should allow a graceful shutdown of the plugin because
	// that context is outside of this. This shutdown will just send an interrupt signal to the
	// underlying command.
	require.NoError(t, pm.Shutdown(ctx))
	cancel()

	require.Eventually(t, func() bool {
		_, err = plugin.GetComponentVersion(context.Background(), "test", "v1.0.0")
		return err != nil
	}, 1*time.Second, 100*time.Millisecond)

	// we need some time for the logs to be streamed back
	require.Eventually(t, func() bool {
		return strings.Contains(writer.String(), "gracefully shutting down plugin")
	}, 1*time.Second, 100*time.Millisecond)
}

func TestPluginManagerMultiplePluginsForSameType(t *testing.T) {
	slog.SetLogLoggerLevel(slog.LevelDebug)
	ctx := t.Context()
	baseContext := context.Background()
	pm := NewPluginManager(baseContext)
	capabilitySpec := ocmrepositoryv1.CapabilitySpec{
		Type: runtime.NewUnversionedType(string(ocmrepositoryv1.ComponentVersionRepositoryPluginType)),
		SupportedRepositorySpecTypes: []types.Type{
			{
				Type: runtime.Type{
					Name:    "OCIRepository",
					Version: "v1",
				},
				Aliases:    nil,
				JSONSchema: nil,
			},
		},
	}
	pluginSpec := pluginruntime.PluginSpec{
		CapabilitySpecs:      []runtime.Typed{&capabilitySpec},
		SupportedConfigTypes: nil,
	}
	rawPluginSpec, err := pluginruntime.ConvertToSpec(&pluginSpec)
	require.NoError(t, err)

	testPlugin := types.Plugin{
		ID:   "test-id",
		Path: "/tmp/test-plugin-plugin.socket",
		Config: types.Config{
			ID:         "test-id",
			Type:       "unix",
			PluginType: ocmrepositoryv1.ComponentVersionRepositoryPluginType,
		},
	}
	serialized, err := json.Marshal(rawPluginSpec, runtime.JSONOptions)
	require.NoError(t, err)
	config := &genericv1.Config{
		Type: runtime.Type{
			Name:    "custom.config",
			Version: "v1",
		},
	}
	require.NoError(t, pm.addPlugin(ctx, config, testPlugin, bytes.NewBuffer(serialized)))
	// trying to add the same plugin again for the same type but with different id
	// this way of testing actually showed a horrible flaw. We were passing around a pointer
	// which meant if we weren't very careful and overwrote the plugin AFTER we added it,
	// the plugin inside the map of the registry was also changed. That is really, really not desired.
	testPlugin.ID = "test-other"
	testPlugin.Path = "/tmp/test-other-plugin-plugin.socket"
	testPlugin.Config.ID = "test-other"
	testPlugin.Config.Type = "tcp"
	require.ErrorContains(t, pm.addPlugin(ctx, config, testPlugin, bytes.NewBuffer(serialized)), "failed to register plugin test-other: plugin for type OCIRepository/v1 already registered with ID: test-id")
}

func TestPluginManagerWithNoPlugins(t *testing.T) {
	pm := NewPluginManager(context.Background())
	require.ErrorContains(t, pm.RegisterPlugins(context.Background(), "."), "no plugins found")
}

func TestCredentialTypeRegistryPopulatedFromPlugin(t *testing.T) {
	config := &genericv1.Config{
		Type: runtime.Type{Name: "custom.config", Version: "v1"},
		Configurations: []*runtime.Raw{
			{
				Type: runtime.Type{Name: "custom.config", Version: "v1"},
				Data: []byte(`{}`),
			},
		},
	}
	pm := NewPluginManager(context.Background())
	require.NoError(t, pm.RegisterPlugins(t.Context(), filepath.Join("..", "tmp", "testdata"), WithConfiguration(config)))
	t.Cleanup(func() {
		require.NoError(t, pm.Shutdown(t.Context()))
		if err := os.Remove(osutil.SocketPath("test-plugin-component-version")); err != nil && !os.IsNotExist(err) {
			t.Fatal(fmt.Errorf("error was not nil and not NotFound when clearing the socket: %w", err))
		}
		if err := os.Remove(osutil.SocketPath("test-plugin-credential-repository")); err != nil && !os.IsNotExist(err) {
			t.Fatal(fmt.Errorf("error was not nil and not NotFound when clearing the socket: %w", err))
		}
	})

	scheme := pm.CredentialTypeRegistry.GetCredentialTypeScheme()
	require.True(t, scheme.IsRegistered(runtime.NewVersionedType("DummyToken", "v1")))
}

// TestCredentialTypeRegistryPopulatedFromCredentialPluginCapability covers the credential plugin
// capability: the types it declares reach the credential type registry, while the credential
// plugin registry owns the plugin itself.
func TestCredentialTypeRegistryPopulatedFromCredentialPluginCapability(t *testing.T) {
	ctx := t.Context()
	pm := NewPluginManager(context.Background())

	credType := runtime.NewVersionedType("VaultToken", "v1")
	capabilitySpec := credentialpluginv1.CapabilitySpec{
		Type: runtime.NewUnversionedType(string(credentialpluginv1.CredentialPluginType)),
		SupportedCredentialPluginTypes: []types.Type{
			{Type: runtime.NewVersionedType("HashiCorpVault", "v1")},
		},
		CustomCredentialTypes: []types.Type{{Type: credType}},
	}
	pluginSpec := pluginruntime.PluginSpec{CapabilitySpecs: []runtime.Typed{&capabilitySpec}}
	rawPluginSpec, err := pluginruntime.ConvertToSpec(&pluginSpec)
	require.NoError(t, err)
	serialized, err := json.Marshal(rawPluginSpec, runtime.JSONOptions)
	require.NoError(t, err)

	testPlugin := types.Plugin{
		ID:   "vault-plugin",
		Path: "/tmp/test-credential-plugin.socket",
		Config: types.Config{
			ID:         "vault-plugin",
			Type:       "unix",
			PluginType: credentialpluginv1.CredentialPluginType,
		},
	}
	config := &genericv1.Config{Type: runtime.Type{Name: "custom.config", Version: "v1"}}

	require.NoError(t, pm.addPlugin(ctx, config, testPlugin, bytes.NewBuffer(serialized)))
	require.True(t, pm.CredentialTypeRegistry.GetCredentialTypeScheme().IsRegistered(credType))
}

// syncBuffer is safe for concurrent use: plugin log streamers write to the
// default slog logger from their own goroutines while tests poll the output.
type syncBuffer struct {
	mu  sync.Mutex
	buf bytes.Buffer
}

func (b *syncBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.Write(p)
}

func (b *syncBuffer) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.String()
}

// TestFetchPluginsTagsNativeKind verifies that plugins discovered on disk are
// classified with the native kind (the external-binary model). Portable
// discovery is added by a later layer; see
// docs/adr/0036_plugin_sandboxing_and_portability.md.
func TestFetchPluginsTagsNativeKind(t *testing.T) {
	dir := t.TempDir()
	name := types.ExecutableName("test-fake-plugin")
	require.NoError(t, os.WriteFile(filepath.Join(dir, name), []byte("not a real plugin"), 0o755))

	pm := NewPluginManager(context.Background())
	plugins, err := pm.fetchPlugins(t.Context(), &types.Config{}, dir)
	require.NoError(t, err)
	require.Len(t, plugins, 1)
	require.Equal(t, "test-fake-plugin", plugins[0].ID)
	require.Equal(t, types.KindNative, plugins[0].Kind)
	require.True(t, plugins[0].Kind.Valid())
	require.False(t, plugins[0].Kind.Sandboxed())
}
