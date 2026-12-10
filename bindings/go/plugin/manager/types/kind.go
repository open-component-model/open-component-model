package types

// PluginKind classifies how a plugin is delivered and executed, and therefore
// how much it is trusted and whether it can be sandboxed. See
// docs/adr/0036_plugin_sandboxing_and_portability.md.
//
// The three kinds replace the former implicit "internal vs external" split:
// "external" is deliberately not a kind of its own, because native and portable
// plugins differ too much in trust and portability to share one label.
type PluginKind string

const (
	// KindInternal is a plugin compiled into the OCM binary and run in-process
	// (the RegisterInternal* path). It is fully trusted — it is OCM — and is
	// invoked as a direct Go call, so sandboxing does not apply.
	KindInternal PluginKind = "internal"
	// KindNative is a standalone native OS binary (the external-plugin model of
	// ADR-0001). It runs with the user's full privileges and is not sandboxed;
	// it is a discouraged escape hatch for capabilities impossible under
	// WebAssembly.
	KindNative PluginKind = "native"
	// KindPortable is a sandboxed, cross-OS plugin delivered as a WebAssembly
	// module and executed by the embedded runtime. It has no ambient authority
	// and may perform only the operations the user has granted. It is the
	// preferred kind.
	KindPortable PluginKind = "portable"
)

// Valid reports whether k is one of the defined plugin kinds.
func (k PluginKind) Valid() bool {
	switch k {
	case KindInternal, KindNative, KindPortable:
		return true
	default:
		return false
	}
}

// Sandboxed reports whether a plugin of this kind runs inside the capability
// sandbox. Only portable plugins are sandboxed; internal plugins are trusted
// core code and native plugins run unsandboxed with the user's privileges.
func (k PluginKind) Sandboxed() bool {
	return k == KindPortable
}

// String returns the kind as its wire/string value.
func (k PluginKind) String() string {
	return string(k)
}
