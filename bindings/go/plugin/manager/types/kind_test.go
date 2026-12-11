package types

import "testing"

// TestPluginKindValid pins which kinds are recognized.
func TestPluginKindValid(t *testing.T) {
	for _, k := range []PluginKind{KindInternal, KindNative, KindPortable} {
		if !k.Valid() {
			t.Errorf("expected %q to be a valid kind", k)
		}
	}
	for _, k := range []PluginKind{"", "external", "wasm", "Internal"} {
		if PluginKind(k).Valid() {
			t.Errorf("expected %q to be an invalid kind", k)
		}
	}
}

// TestPluginKindSandboxed pins that only portable plugins are sandboxed.
func TestPluginKindSandboxed(t *testing.T) {
	if !KindPortable.Sandboxed() {
		t.Error("portable plugins must be sandboxed")
	}
	if KindNative.Sandboxed() {
		t.Error("native plugins must not be sandboxed")
	}
	if KindInternal.Sandboxed() {
		t.Error("internal plugins are not sandboxed (sandboxing does not apply)")
	}
}

// TestPluginKindString pins the wire/string values of the kinds.
func TestPluginKindString(t *testing.T) {
	cases := map[PluginKind]string{
		KindInternal: "internal",
		KindNative:   "native",
		KindPortable: "portable",
	}
	for k, want := range cases {
		if got := k.String(); got != want {
			t.Errorf("String() for %v = %q, want %q", k, got, want)
		}
	}
}
