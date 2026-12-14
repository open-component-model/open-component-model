// Package bootstrap wires the standard OCM runtime in a single call.
//
// It discovers and loads OCM configuration files, resolves filesystem, HTTP,
// OCI cache and plugin settings, initializes the [manager.PluginManager] with
// all builtin and configured external plugins, builds the credential graph, and
// constructs component version repository resolvers honoring configured
// repository resolvers and versioning schemes.
//
// Tools built on bindings/go (such as the ocm CLI or community TUI/CLIs) can
// call [New] once at startup and share the exact same runtime wiring without
// depending on CLI frameworks.
package bootstrap
