package portable

import (
	"encoding/json/v2"
	"testing"

	"github.com/stretchr/testify/require"
	"github.com/tetratelabs/wazero"

	"ocm.software/open-component-model/bindings/go/runtime"
)

// minimalModule is the smallest valid WebAssembly module: the magic "\0asm"
// followed by the version. Custom sections append cleanly after it.
var minimalModule = []byte{0x00, 0x61, 0x73, 0x6d, 0x01, 0x00, 0x00, 0x00}

func TestAppendCustomSection_RoundTripViaWazero(t *testing.T) {
	ctx := t.Context()
	r := require.New(t)

	caps := PortableCapabilities{
		Capabilities: []Capability{{
			ContractType:   runtime.NewUnversionedType("digestProcessorRepository"),
			SupportedTypes: []runtime.Type{runtime.NewUnversionedType("someAccess")},
		}},
		RequiredPrivileges: []RequiredPrivilege{{
			Type:   "OutboundConnection",
			Reason: "needs the network",
		}},
	}
	payload, err := json.Marshal(caps, runtime.JSONOptions)
	r.NoError(err)

	module := AppendCustomSection(minimalModule, MetadataSectionName, payload)

	// The module must still compile, and wazero must expose the custom section.
	rt := wazero.NewRuntimeWithConfig(ctx, wazero.NewRuntimeConfig().WithCustomSections(true))
	defer func() { _ = rt.Close(ctx) }()
	compiled, err := rt.CompileModule(ctx, module)
	r.NoError(err, "module with appended custom section must still compile")
	defer func() { _ = compiled.Close(ctx) }()

	got, err := ReadCapabilities(compiled)
	r.NoError(err)
	r.Equal(caps, got)
}

func TestReadCapabilities_AbsentSection(t *testing.T) {
	ctx := t.Context()
	r := require.New(t)

	rt := wazero.NewRuntimeWithConfig(ctx, wazero.NewRuntimeConfig().WithCustomSections(true))
	defer func() { _ = rt.Close(ctx) }()
	compiled, err := rt.CompileModule(ctx, minimalModule)
	r.NoError(err)
	defer func() { _ = compiled.Close(ctx) }()

	_, err = ReadCapabilities(compiled)
	r.ErrorContains(err, "no \"ocm-plugin.metadata\" custom section")
}
