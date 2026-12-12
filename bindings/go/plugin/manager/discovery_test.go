package manager

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/require"

	mtypes "ocm.software/open-component-model/bindings/go/plugin/manager/types"
)

func writePlugin(t *testing.T, dir, base string, wasm bool) {
	t.Helper()
	require.NoError(t, os.MkdirAll(dir, 0o755))
	// A wasm file is named <base>.wasm with the WebAssembly magic header; a
	// native file follows the OS executable convention with non-wasm content.
	var name string
	var data []byte
	if wasm {
		name = base + ".wasm"
		data = []byte{0x00, 0x61, 0x73, 0x6d, 0x01, 0, 0, 0}
	} else {
		name = mtypes.ExecutableName(base)
		data = []byte("native-executable-bytes")
	}
	require.NoError(t, os.WriteFile(filepath.Join(dir, name), data, 0o755))
}

// TestDiscoverByKindTagsKinds verifies files in the native and portable
// directories are tagged with the directory's kind.
func TestDiscoverByKindTagsKinds(t *testing.T) {
	root := t.TempDir()
	nativeDir := filepath.Join(root, "native")
	portableDir := filepath.Join(root, "portable")
	writePlugin(t, nativeDir, "nativeplugin", false)
	writePlugin(t, portableDir, "portableplugin", true)

	found, err := DiscoverByKind(nativeDir, portableDir)
	require.NoError(t, err)
	require.Len(t, found, 2)

	byID := map[string]DiscoveredPlugin{}
	for _, p := range found {
		byID[p.ID] = p
	}
	require.Equal(t, mtypes.KindNative, byID["nativeplugin"].Kind)
	require.Equal(t, mtypes.KindPortable, byID["portableplugin"].Kind)
}

// TestDiscoverByKindPortableUsesWasmExtension verifies that portable plugins
// are discovered by their .wasm file name. This guards against the pluginID
// extension rule (which requires native plugins to be extension-less on Unix /
// .exe on Windows) wrongly rejecting .wasm files in the portable directory.
func TestDiscoverByKindPortableUsesWasmExtension(t *testing.T) {
	root := t.TempDir()
	portableDir := filepath.Join(root, "portable")
	require.NoError(t, os.MkdirAll(portableDir, 0o755))
	// A realistically named portable plugin: <name>.wasm with the wasm magic.
	data := []byte{0x00, 0x61, 0x73, 0x6d, 0x01, 0, 0, 0}
	require.NoError(t, os.WriteFile(filepath.Join(portableDir, "myplugin.wasm"), data, 0o644))

	found, err := DiscoverByKind("", portableDir)
	require.NoError(t, err)
	require.Len(t, found, 1, "a .wasm file must be discovered as a portable plugin")
	require.Equal(t, "myplugin", found[0].ID, "portable plugin ID is the base name without .wasm")
	require.Equal(t, mtypes.KindPortable, found[0].Kind)
}

// TestDiscoverByKindRejectsWasmInNativeDir enforces kind-matching against the
// dangerous case: a file named like a native plugin (OS executable convention)
// in the native directory whose content IS a WebAssembly module. The content
// check must refuse it rather than run a wasm module as a native binary.
func TestDiscoverByKindRejectsWasmInNativeDir(t *testing.T) {
	root := t.TempDir()
	nativeDir := filepath.Join(root, "native")
	require.NoError(t, os.MkdirAll(nativeDir, 0o755))
	// Native-style name (extension-less on Unix, .exe on Windows) but wasm bytes.
	name := mtypes.ExecutableName("masquerade")
	require.NoError(t, os.WriteFile(filepath.Join(nativeDir, name), []byte{0x00, 0x61, 0x73, 0x6d, 0x01, 0, 0, 0}, 0o755))

	_, err := DiscoverByKind(nativeDir, filepath.Join(root, "portable"))
	require.ErrorContains(t, err, "is a WebAssembly module")
}

// TestDiscoverByKindRejectsNonWasmNamedWasmInPortableDir enforces kind-matching
// against the dangerous case: a file named <name>.wasm in the portable
// directory whose content is NOT a WebAssembly module (e.g. a native binary
// masquerading as a portable plugin). The content check must refuse it so a
// native binary can never be run via the portable path.
func TestDiscoverByKindRejectsNonWasmNamedWasmInPortableDir(t *testing.T) {
	root := t.TempDir()
	portableDir := filepath.Join(root, "portable")
	require.NoError(t, os.MkdirAll(portableDir, 0o755))
	// Named like a portable plugin, but not actually a WebAssembly module.
	require.NoError(t, os.WriteFile(filepath.Join(portableDir, "masquerade.wasm"), []byte("not wasm"), 0o755))

	_, err := DiscoverByKind(filepath.Join(root, "native"), portableDir)
	require.ErrorContains(t, err, "is not a WebAssembly module")
}

// TestDiscoverByKindRejectsNonWasmNamedFileInPortableDir enforces that the
// portable directory is strict: a file there that does not use the .wasm
// extension is an error, not a silent skip. The portable directory is
// dedicated and tool-managed, so a stray file is anomalous and must be
// surfaced (consistent with the content-mismatch rejection for a .wasm-named
// non-module file). This mirrors the lenient native directory only in that
// both refuse to run the wrong kind — but native tolerates companion files,
// whereas portable does not.
func TestDiscoverByKindRejectsNonWasmNamedFileInPortableDir(t *testing.T) {
	root := t.TempDir()
	portableDir := filepath.Join(root, "portable")
	writePlugin(t, portableDir, "not-a-portable-plugin", false)

	_, err := DiscoverByKind(filepath.Join(root, "native"), portableDir)
	require.ErrorContains(t, err, "does not have the .wasm extension")
}

// TestDiscoverByKindRejectsSameDir enforces the distinct-directory invariant.
func TestDiscoverByKindRejectsSameDir(t *testing.T) {
	dir := t.TempDir()
	_, err := DiscoverByKind(dir, dir)
	require.ErrorContains(t, err, "must differ")
}

// TestDiscoverByKindRejectsNestedDirs enforces that one kind's directory may not
// be nested inside the other's.
func TestDiscoverByKindRejectsNestedDirs(t *testing.T) {
	root := t.TempDir()
	nativeDir := root
	portableDir := filepath.Join(root, "portable")
	require.NoError(t, os.MkdirAll(portableDir, 0o755))
	_, err := DiscoverByKind(nativeDir, portableDir)
	require.ErrorContains(t, err, "must not be nested")
}

// TestDiscoverByKindSkipsUnconfiguredAndMissing verifies an empty dir path is
// skipped and a non-existent directory yields no plugins (not an error).
func TestDiscoverByKindSkipsUnconfiguredAndMissing(t *testing.T) {
	root := t.TempDir()
	nativeDir := filepath.Join(root, "native")
	writePlugin(t, nativeDir, "only-native", false)

	// portable unconfigured (empty path)
	found, err := DiscoverByKind(nativeDir, "")
	require.NoError(t, err)
	require.Len(t, found, 1)

	// both configured but portable dir missing on disk
	found, err = DiscoverByKind(nativeDir, filepath.Join(root, "does-not-exist"))
	require.NoError(t, err)
	require.Len(t, found, 1)
}

// TestDiscoverByKindNativeDirToleratesCompanionFiles pins the native
// directory's deliberate leniency: unlike the strict portable directory, it may
// hold non-plugin companion files (the .sha256 sidecar the plugin download
// writes, a README, etc.). Such files are skipped, not rejected, and do not
// prevent discovery of the real plugin alongside them.
func TestDiscoverByKindNativeDirToleratesCompanionFiles(t *testing.T) {
	root := t.TempDir()
	nativeDir := filepath.Join(root, "native")
	writePlugin(t, nativeDir, "realplugin", false)
	require.NoError(t, os.WriteFile(filepath.Join(nativeDir, "realplugin.sha256"), []byte("deadbeef"), 0o644))
	require.NoError(t, os.WriteFile(filepath.Join(nativeDir, "README.md"), []byte("# plugins"), 0o644))

	found, err := DiscoverByKind(nativeDir, "")
	require.NoError(t, err)
	require.Len(t, found, 1, "companion files must be skipped, leaving only the real native plugin")
	require.Equal(t, "realplugin", found[0].ID)
}
