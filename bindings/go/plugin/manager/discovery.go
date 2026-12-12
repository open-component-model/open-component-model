package manager

import (
	"bytes"
	"fmt"
	"os"
	"path/filepath"
	"strings"

	mtypes "ocm.software/open-component-model/bindings/go/plugin/manager/types"
)

// wasmMagic is the 4-byte header every WebAssembly binary starts with: the
// NUL byte followed by "asm". It is used to confirm that a file discovered in
// a portable plugin directory actually is a WebAssembly module.
var wasmMagic = []byte{0x00, 0x61, 0x73, 0x6d}

// DiscoveredPlugin is a plugin file found during kind-aware discovery, tagged
// with the kind implied by the directory it was found in.
type DiscoveredPlugin struct {
	ID   string
	Path string
	Kind mtypes.PluginKind
}

// DiscoverByKind scans a native plugin directory and a portable plugin
// directory and returns the plugins found in each, tagged with the directory's
// kind. It enforces the directory invariants from
// docs/adr/0036_plugin_sandboxing_and_portability.md:
//
//   - the native and portable directories MUST NOT be the same directory, nor
//     may one be nested inside the other, so the directory a plugin is found in
//     is an unambiguous signal of its kind;
//   - each directory MUST contain only files that appear to be valid plugins of
//     that directory's kind (a portable directory only WebAssembly modules, a
//     native directory only non-WebAssembly executables); a mismatched file is
//     refused rather than run as the other kind.
//
// An empty dir path means "this kind is not configured" and is skipped. A
// directory that does not exist is treated as empty (no plugins), not an error.
func DiscoverByKind(nativeDir, portableDir string) ([]DiscoveredPlugin, error) {
	if nativeDir != "" && portableDir != "" {
		if err := assertDistinctDirs(nativeDir, portableDir); err != nil {
			return nil, err
		}
	}

	var out []DiscoveredPlugin
	for _, d := range []struct {
		dir  string
		kind mtypes.PluginKind
	}{
		{nativeDir, mtypes.KindNative},
		{portableDir, mtypes.KindPortable},
	} {
		if d.dir == "" {
			continue
		}
		found, err := discoverDir(d.dir, d.kind)
		if err != nil {
			return nil, err
		}
		out = append(out, found...)
	}
	return out, nil
}

func assertDistinctDirs(a, b string) error {
	aa, err := filepath.Abs(a)
	if err != nil {
		return fmt.Errorf("resolving native plugin directory %q: %w", a, err)
	}
	bb, err := filepath.Abs(b)
	if err != nil {
		return fmt.Errorf("resolving portable plugin directory %q: %w", b, err)
	}
	if aa == bb {
		return fmt.Errorf("native and portable plugin directories must differ, both are %q", aa)
	}
	if isNested(aa, bb) || isNested(bb, aa) {
		return fmt.Errorf("native (%q) and portable (%q) plugin directories must not be nested", aa, bb)
	}
	return nil
}

// isNested reports whether child is inside parent.
func isNested(parent, child string) bool {
	rel, err := filepath.Rel(parent, child)
	if err != nil {
		return false
	}
	return rel != "." && !strings.HasPrefix(rel, ".."+string(filepath.Separator)) && rel != ".."
}

func discoverDir(dir string, kind mtypes.PluginKind) ([]DiscoveredPlugin, error) {
	entries, err := os.ReadDir(dir)
	if err != nil {
		if os.IsNotExist(err) {
			return nil, nil
		}
		return nil, fmt.Errorf("reading plugin directory %q: %w", dir, err)
	}

	var out []DiscoveredPlugin
	for _, e := range entries {
		if e.IsDir() {
			continue
		}
		path := filepath.Join(dir, e.Name())

		if kind == mtypes.KindPortable {
			// The portable directory is dedicated and strict: every file in it
			// must be a valid portable plugin (see portablePluginID).
			id, err := portablePluginID(path, e.Name())
			if err != nil {
				return nil, err
			}
			out = append(out, DiscoveredPlugin{ID: id, Path: path, Kind: kind})
			continue
		}

		// The native directory is lenient: it may legitimately contain non-plugin
		// companion files (for example the .sha256 sidecar the plugin download
		// writes, or a README), so a file not named like an OS executable is
		// skipped rather than rejected.
		id, ok := pluginID(e.Name())
		if !ok {
			continue
		}
		wasm, err := looksLikeWasm(path)
		if err != nil {
			return nil, err
		}
		if wasm {
			return nil, fmt.Errorf("file %q in the native plugin directory is a WebAssembly module; portable plugins belong in the portable directory", path)
		}
		out = append(out, DiscoveredPlugin{ID: id, Path: path, Kind: kind})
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
	defer f.Close()
	head := make([]byte, len(wasmMagic))
	n, err := f.Read(head)
	if err != nil && n == 0 {
		return false, nil // empty/unreadable: not wasm for classification purposes
	}
	return bytes.Equal(head[:n], wasmMagic), nil
}
