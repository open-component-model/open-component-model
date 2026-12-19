package portable

import (
	"encoding/json/v2"
	"fmt"

	"github.com/tetratelabs/wazero"

	"ocm.software/open-component-model/bindings/go/runtime"
)

// RequiredPrivilege is one privilege a portable plugin declares it needs, as
// part of its capability declaration. The host discloses these to the user and
// uses them to drive the grant materialization and the startup gate. It is a
// declaration, not a grant: the user decides whether to grant it.
type RequiredPrivilege struct {
	// Type is the privilege type (for example "OutboundConnection", "ocm:use-credential").
	Type string `json:"type"`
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
	Target string `json:"target,omitempty"`
	// Optional marks a privilege the plugin can run without; a missing optional
	// privilege does not trip the startup gate.
	Optional bool `json:"optional,omitempty"`
	// Reason is a short human-readable justification surfaced to the user.
	Reason string `json:"reason,omitempty"`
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
	ContractType runtime.Type `json:"contractType"`
	// SupportedTypes are the access/repository types the plugin handles for this
	// contract; the host keys the plugin under each one.
	SupportedTypes []runtime.Type `json:"supportedTypes"`
}

// PortableCapabilities is a portable plugin's self-description: one or more
// contract capabilities, the privileges the plugin requires, and the OCM config
// types it consumes. It is the portable analog of the native PluginSpec.
//
// It is carried as a JSON document in the plugin module's MetadataSectionName
// WebAssembly custom section (see section.go). The host reads it at discovery
// via ReadCapabilities WITHOUT executing the guest, so the user's grant decision
// is made before any guest code runs. JSON (rather than CBOR) is used so plugin
// authors can produce the section with ordinary tooling in CI.
type PortableCapabilities struct {
	// Capabilities is the set of contracts this plugin implements.
	Capabilities []Capability `json:"capabilities"`
	// RequiredPrivileges is what the plugin declares it needs to run.
	RequiredPrivileges []RequiredPrivilege `json:"requiredPrivileges,omitempty"`
	// SupportedConfigTypes are the OCM config types the plugin consumes.
	SupportedConfigTypes []runtime.Type `json:"supportedConfigTypes,omitempty"`
}

// ReadCapabilities extracts a portable plugin's PortableCapabilities from the
// MetadataSectionName custom section of an already-compiled module. The module
// is NOT instantiated: discovery reads a static section, so no guest code runs
// before the host decides what to grant. Reading the section relies on wazero's
// custom-section parsing (NewRunner enables WithCustomSections), so the
// WebAssembly binary format stays wazero's responsibility, not OCM's.
func ReadCapabilities(compiled wazero.CompiledModule) (PortableCapabilities, error) {
	var data []byte
	found := false
	for _, s := range compiled.CustomSections() {
		if s.Name() == MetadataSectionName {
			data = s.Data()
			found = true
			break
		}
	}
	if !found {
		return PortableCapabilities{}, fmt.Errorf("portable plugin has no %q custom section: it cannot declare its capabilities", MetadataSectionName)
	}
	if len(data) == 0 {
		return PortableCapabilities{}, fmt.Errorf("portable plugin %q custom section is empty", MetadataSectionName)
	}
	var caps PortableCapabilities
	if err := json.Unmarshal(data, &caps, runtime.JSONOptions); err != nil {
		return PortableCapabilities{}, fmt.Errorf("decoding capability declaration from %q section: %w", MetadataSectionName, err)
	}
	return caps, nil
}
