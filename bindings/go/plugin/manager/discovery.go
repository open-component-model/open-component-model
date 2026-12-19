package manager

import (
	"bytes"
	"fmt"
	"os"
	"path/filepath"
	"strings"
)

// wasmMagic is the 4-byte header every WebAssembly binary starts with: the
// NUL byte followed by "asm". It is used to confirm that a file discovered in
// a portable plugin directory actually is a WebAssembly module.
var wasmMagic = []byte{0x00, 0x61, 0x73, 0x6d}

// DiscoveredPlugin is a portable plugin file found during discovery.
type DiscoveredPlugin struct {
	ID   string
	Path string
}

// DiscoverPortablePlugins scans a portable plugin directory and returns the
// portable (WebAssembly) plugins found in it. The portable directory is strict:
// every file in it MUST be a valid portable plugin (a .wasm file whose content
// is a WebAssembly module), per the directory invariant in
// docs/adr/0036_plugin_sandboxing_and_portability.md; a mismatched file is an
// error, not silently skipped.
//
// An empty dir means "not configured" and yields no plugins. A directory that
// does not exist is treated as empty (no plugins), not an error.
func DiscoverPortablePlugins(dir string) ([]DiscoveredPlugin, error) {
	if dir == "" {
		return nil, nil
	}
	entries, err := os.ReadDir(dir)
	if err != nil {
		if os.IsNotExist(err) {
			return nil, nil
		}
		return nil, fmt.Errorf("reading portable plugin directory %q: %w", dir, err)
	}

	var out []DiscoveredPlugin
	for _, e := range entries {
		if e.IsDir() {
			continue
		}
		path := filepath.Join(dir, e.Name())
		id, err := portablePluginID(path, e.Name())
		if err != nil {
			return nil, err
		}
		out = append(out, DiscoveredPlugin{ID: id, Path: path})
	}
	return out, nil
}

// wasmExtension is the file name extension a portable (WebAssembly) plugin
// carries. Unlike native plugins (extension-less on Unix, .exe on Windows per
// pluginID), a portable plugin is the same .wasm artifact on every OS.
const wasmExtension = ".wasm"

// portablePluginID derives a portable plugin's ID from its file name and
// validates it. The portable directory is strict (unlike the lenient native
// directory): every file in it MUST be a valid portable plugin, per the
// directory invariant in docs/adr/0036_plugin_sandboxing_and_portability.md. A
// file that lacks the .wasm extension, or that has it but is not actually a
// WebAssembly module, is an error. The ID is the base name without .wasm.
func portablePluginID(path, name string) (string, error) {
	if filepath.Ext(name) != wasmExtension {
		return "", fmt.Errorf("file %q in the portable plugin directory does not have the %s extension", path, wasmExtension)
	}
	wasm, err := looksLikeWasm(path)
	if err != nil {
		return "", err
	}
	if !wasm {
		return "", fmt.Errorf("file %q in the portable plugin directory is not a WebAssembly module", path)
	}
	return strings.TrimSuffix(name, wasmExtension), nil
}

// looksLikeWasm reports whether the file at path begins with the WebAssembly
// magic header.
func looksLikeWasm(path string) (bool, error) {
	f, err := os.Open(path)
	if err != nil {
		return false, fmt.Errorf("opening candidate plugin %q: %w", path, err)
	}
	defer func() { _ = f.Close() }()
	head := make([]byte, len(wasmMagic))
	n, err := f.Read(head)
	if err != nil && n == 0 {
		return false, nil // empty/unreadable: not wasm for classification purposes
	}
	return bytes.Equal(head[:n], wasmMagic), nil
}
