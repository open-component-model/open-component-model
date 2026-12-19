package manager

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/require"
)

// writeWasmPlugin writes a <base>.wasm file with the WebAssembly magic header.
func writeWasmPlugin(t *testing.T, dir, base string) {
	t.Helper()
	require.NoError(t, os.MkdirAll(dir, 0o755))
	data := []byte{0x00, 0x61, 0x73, 0x6d, 0x01, 0, 0, 0}
	require.NoError(t, os.WriteFile(filepath.Join(dir, base+".wasm"), data, 0o644))
}

// TestDiscoverPortablePlugins_WasmExtension verifies that portable plugins are
// discovered by their .wasm file name and the ID is the base name without .wasm.
func TestDiscoverPortablePlugins_WasmExtension(t *testing.T) {
	portableDir := filepath.Join(t.TempDir(), "portable")
	writeWasmPlugin(t, portableDir, "myplugin")

	found, err := DiscoverPortablePlugins(portableDir)
	require.NoError(t, err)
	require.Len(t, found, 1, "a .wasm file must be discovered as a portable plugin")
	require.Equal(t, "myplugin", found[0].ID, "portable plugin ID is the base name without .wasm")
}

// TestDiscoverPortablePlugins_RejectsNonWasmNamedWasm enforces the dangerous
// case: a file named <name>.wasm whose content is NOT a WebAssembly module
// (e.g. a native binary masquerading as a portable plugin). The content check
// must refuse it so a native binary can never be run via the portable path.
func TestDiscoverPortablePlugins_RejectsNonWasmNamedWasm(t *testing.T) {
	portableDir := filepath.Join(t.TempDir(), "portable")
	require.NoError(t, os.MkdirAll(portableDir, 0o755))
	require.NoError(t, os.WriteFile(filepath.Join(portableDir, "masquerade.wasm"), []byte("not wasm"), 0o755))

	_, err := DiscoverPortablePlugins(portableDir)
	require.ErrorContains(t, err, "is not a WebAssembly module")
}

// TestDiscoverPortablePlugins_RejectsNonWasmExtension enforces that the portable
// directory is strict: a file there that does not use the .wasm extension is an
// error, not a silent skip. The portable directory is dedicated and
// tool-managed, so a stray file is anomalous and must be surfaced.
func TestDiscoverPortablePlugins_RejectsNonWasmExtension(t *testing.T) {
	portableDir := filepath.Join(t.TempDir(), "portable")
	require.NoError(t, os.MkdirAll(portableDir, 0o755))
	require.NoError(t, os.WriteFile(filepath.Join(portableDir, "README.md"), []byte("# plugins"), 0o644))

	_, err := DiscoverPortablePlugins(portableDir)
	require.ErrorContains(t, err, "does not have the .wasm extension")
}

// TestDiscoverPortablePlugins_UnconfiguredAndMissing verifies an empty dir path
// yields no plugins and a non-existent directory yields no plugins (not an
// error).
func TestDiscoverPortablePlugins_UnconfiguredAndMissing(t *testing.T) {
	// Unconfigured (empty path).
	found, err := DiscoverPortablePlugins("")
	require.NoError(t, err)
	require.Empty(t, found)

	// Configured but missing on disk.
	found, err = DiscoverPortablePlugins(filepath.Join(t.TempDir(), "does-not-exist"))
	require.NoError(t, err)
	require.Empty(t, found)
}
