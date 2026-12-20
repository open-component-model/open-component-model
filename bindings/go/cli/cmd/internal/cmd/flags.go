package cmd

import (
	"time"
)

const (
	// TempFolderFlag Flag to specify a custom temporary folder path for filesystem operations.
	TempFolderFlag = "temp-folder"
	// WorkingDirectoryFlag Flag to specify a custom working directory path to load resources from. All referenced resources must be located in this directory or its sub-directories.
	WorkingDirectoryFlag = "working-directory"
	// PluginShutdownTimeoutFlag Flag to specify the timeout for plugin shutdown. If a plugin does not shut down within this time, it is forcefully killed.
	PluginShutdownTimeoutFlag = "plugin-shutdown-timeout"
	// PluginShutdownTimeoutDefault Default timeout for plugin shutdown.
	PluginShutdownTimeoutDefault = 10 * time.Second
	// PluginDirectoryFlag Flag to specify the default directory path for OCM plugins.
	PluginDirectoryFlag = "plugin-directory"
	// PortablePluginDirectoryFlag Flag to specify the directory path for portable (WebAssembly) OCM plugins.
	PortablePluginDirectoryFlag = "portable-plugin-directory"
	// PortableIdleTimeoutFlag Flag to specify the idle execution timeout for portable (WebAssembly) plugin calls.
	// The zero value (default) means no timeout. It is distinct from the native plugin shutdown timeout:
	// a portable plugin runs in-process, so there is no subprocess to force-kill; the timeout instead bounds
	// a single guest call that makes no progress (see portable.WithIdleTimeout).
	PortableIdleTimeoutFlag = "portable-idle-timeout"
	// PortableIdleTimeoutDefault is the default portable idle timeout: 0, meaning no timeout.
	PortableIdleTimeoutDefault = time.Duration(0)
)
