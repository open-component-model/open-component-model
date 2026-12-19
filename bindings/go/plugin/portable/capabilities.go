package portable

import (
	"context"
	"fmt"
	"os"
	"path/filepath"

	"github.com/fxamacker/cbor/v2"
	"github.com/tetratelabs/wazero"

	"ocm.software/open-component-model/bindings/go/runtime"
)

// ExportCapabilities is the reserved export every portable plugin must provide
// so the host can discover what it implements without granting it any privilege.
// It is the portable analog of a native plugin's `capabilities` subcommand: the
// host instantiates the module with ONLY the ABI descriptor directory (no
// network, no credentials, no enforcer -- a capability query must itself need no
// privilege) and calls this export, which writes a CBOR PortableCapabilities to
// the output descriptor.
const ExportCapabilities = "capabilities"

// RequiredPrivilege is one privilege a portable plugin declares it needs, as
// part of its capability declaration. The host discloses these to the user and
// uses them to drive the grant materialization and the startup gate. It is a
// declaration, not a grant: the user decides whether to grant it.
type RequiredPrivilege struct {
	// Type is the privilege type (for example "OutboundConnection", "ocm:use-credential").
	Type string `cbor:"type"`
	// Target optionally scopes a with-resource privilege. When non-empty it is
	// one of:
	//   - "*" (privilege.Wildcard): matches any resource of this type; or
	//   - an identity string in runtime.Identity.String() format
	//     ("key=value,key2=value2", keys sorted, round-trips through
	//     runtime.ParseIdentity) naming a specific resource -- a repository,
	//     credential, or connection identity, depending on Type.
	// Empty ("") is the broad form: the plugin declares it needs the privilege
	// without scoping it (equivalent to the wildcard at grant time). For a Type
	// that has no resource (for example "fs:temp") Target is ignored.
	Target string `cbor:"target,omitempty"`
	// Optional marks a privilege the plugin can run without; a missing optional
	// privilege does not trip the startup gate.
	Optional bool `cbor:"optional,omitempty"`
	// Reason is a short human-readable justification surfaced to the user.
	Reason string `cbor:"reason,omitempty"`
}

// Capability is one contract a portable plugin implements, declared in the
// portable analog of a native CapabilitySpec. ContractType is the same
// runtime.Type token the native CapabilitySpec uses (for example
// "digestProcessorRepository"), so portable and native route through one
// vocabulary. SupportedTypes are the data types the plugin handles (access or
// repository types), matched the same way the native registry matches
// SupportedAccessTypes.
type Capability struct {
	// ContractType identifies which contract this capability implements, using
	// the native plugin-type token.
	ContractType runtime.Type `cbor:"contractType"`
	// SupportedTypes are the access/repository types the plugin handles for this
	// contract; the host keys the plugin under each one.
	SupportedTypes []runtime.Type `cbor:"supportedTypes"`
}

// PortableCapabilities is the declaration a portable plugin emits from its
// ExportCapabilities export. It is the portable analog of the native PluginSpec:
// one or more contract capabilities, the privileges the plugin requires, and the
// OCM config types it consumes.
type PortableCapabilities struct {
	// Capabilities is the set of contracts this plugin implements.
	Capabilities []Capability `cbor:"capabilities"`
	// RequiredPrivileges is what the plugin declares it needs to run.
	RequiredPrivileges []RequiredPrivilege `cbor:"requiredPrivileges,omitempty"`
	// SupportedConfigTypes are the OCM config types the plugin consumes.
	SupportedConfigTypes []runtime.Type `cbor:"supportedConfigTypes,omitempty"`
}

// DescribeCapabilities compiles the module and calls its ExportCapabilities
// export with ONLY the ABI descriptor directory mounted -- no network, no
// credentials, no enforcer -- and decodes the CBOR PortableCapabilities it
// writes to the output descriptor. This is the privilege-free discovery step the
// manager runs for every portable plugin before deciding how to register it.
//
// It does not retain the compiled module; callers that will also Invoke the
// plugin should Load it separately (Load verifies the contract's exports).
func (r *Runner) DescribeCapabilities(ctx context.Context, wasm []byte) (PortableCapabilities, error) {
	compiled, err := r.runtime.CompileModule(ctx, wasm)
	if err != nil {
		return PortableCapabilities{}, fmt.Errorf("compiling portable plugin for capability discovery: %w", err)
	}
	defer func() { _ = compiled.Close(ctx) }()

	if _, ok := compiled.ExportedFunctions()[ExportCapabilities]; !ok {
		return PortableCapabilities{}, fmt.Errorf("portable plugin does not export %q: it cannot declare its capabilities", ExportCapabilities)
	}

	dir, err := os.MkdirTemp("", "ocm-portable-caps-*")
	if err != nil {
		return PortableCapabilities{}, fmt.Errorf("creating capability descriptor directory: %w", err)
	}
	defer func() { _ = os.RemoveAll(dir) }()

	// The capabilities export reads no input and writes its declaration to the
	// output descriptor. Create all three so the guest can open them.
	for _, name := range []string{DescriptorInput, DescriptorOutput, DescriptorError} {
		if err := os.WriteFile(filepath.Join(dir, name), nil, 0o600); err != nil {
			return PortableCapabilities{}, fmt.Errorf("creating %s descriptor: %w", name, err)
		}
	}

	cfg := wazero.NewModuleConfig().
		WithFSConfig(wazero.NewFSConfig().WithDirMount(dir, abiMountPath)).
		WithStartFunctions("_initialize")

	mod, err := r.runtime.InstantiateModule(ctx, compiled, cfg)
	if err != nil {
		return PortableCapabilities{}, fmt.Errorf("instantiating portable plugin for capability discovery: %w", err)
	}
	defer func() { _ = mod.Close(ctx) }()

	fn := mod.ExportedFunction(ExportCapabilities)
	if fn == nil {
		return PortableCapabilities{}, fmt.Errorf("export %q disappeared after instantiation", ExportCapabilities)
	}
	if _, err := fn.Call(ctx); err != nil {
		return PortableCapabilities{}, fmt.Errorf("calling %q export: %w", ExportCapabilities, err)
	}

	out, err := os.ReadFile(filepath.Join(dir, DescriptorOutput))
	if err != nil {
		return PortableCapabilities{}, fmt.Errorf("reading capability declaration: %w", err)
	}
	if len(out) == 0 {
		return PortableCapabilities{}, fmt.Errorf("portable plugin wrote no capability declaration")
	}
	var caps PortableCapabilities
	if err := cbor.Unmarshal(out, &caps); err != nil {
		return PortableCapabilities{}, fmt.Errorf("decoding capability declaration: %w", err)
	}
	return caps, nil
}
