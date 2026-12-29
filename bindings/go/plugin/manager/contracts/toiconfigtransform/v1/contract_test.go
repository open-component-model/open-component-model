package v1

import (
	"encoding/json/v2"
	"testing"

	"github.com/stretchr/testify/require"

	"ocm.software/open-component-model/bindings/go/plugin/manager/types"
	"ocm.software/open-component-model/bindings/go/runtime"
)

// TestCapabilityRegistered verifies the capability spec type is registered in the
// package scheme under the unversioned plugin-type name, mirroring the other contracts.
func TestCapabilityRegistered(t *testing.T) {
	r := require.New(t)

	typ, err := Scheme.TypeForPrototype(&CapabilitySpec{})
	r.NoError(err)
	r.Equal(runtime.NewUnversionedType(string(TOIConfigTransformPluginType)), typ)
	r.True(Scheme.IsRegistered(typ))
	r.Equal("toiConfigTransform", string(TOIConfigTransformPluginType))
}

// TestCapabilityGetSetType exercises the generated getter/setter.
func TestCapabilityGetSetType(t *testing.T) {
	r := require.New(t)

	spec := &CapabilitySpec{}
	want := runtime.NewUnversionedType("toiConfigTransform")
	spec.SetType(want)
	r.Equal(want, spec.GetType())
}

// dummySpec is a minimal runtime.Typed used to parametrize request/response types.
type dummySpec struct {
	Type  runtime.Type `json:"type"`
	Value string       `json:"value"`
}

func (d *dummySpec) GetType() runtime.Type        { return d.Type }
func (d *dummySpec) SetType(t runtime.Type)       { d.Type = t }
func (d *dummySpec) DeepCopyTyped() runtime.Typed { c := *d; return &c }

// TestTransformConfigRequestRoundTrip ensures the request type serializes and
// deserializes without loss, including the local Location and metadata fields.
func TestTransformConfigRequestRoundTrip(t *testing.T) {
	r := require.New(t)

	req := &TransformConfigRequest[*dummySpec]{
		Specification: &dummySpec{Type: runtime.NewUnversionedType("x"), Value: "v"},
		UserInput: TransformInput{
			Location: types.Location{LocationType: types.LocationTypeLocalFile, Value: "/toi/user-input"},
		},
		TransformResources: []TransformInput{
			{
				Location:     types.Location{LocationType: types.LocationTypeLocalFile, Value: "/toi/lib-0", MediaType: "text/plain"},
				Identity:     runtime.Identity{"name": "toi-package-library", "version": "1.0.0"},
				ResourceType: "file",
			},
		},
		Package: &TransformInput{
			Location:     types.Location{LocationType: types.LocationTypeLocalFile, Value: "/toi/package"},
			Identity:     runtime.Identity{"name": "toi-package"},
			ResourceType: "toiPackage",
		},
	}

	data, err := json.Marshal(req, runtime.JSONOptions)
	r.NoError(err)

	got := &TransformConfigRequest[*dummySpec]{}
	r.NoError(json.Unmarshal(data, got, runtime.JSONOptions))
	r.Equal(req.UserInput, got.UserInput)
	r.Equal(req.TransformResources, got.TransformResources)
	r.Equal(req.Package, got.Package)
	r.Equal("v", got.Specification.Value)
	// Every input location must be a local file per the contract.
	r.Equal(types.LocationTypeLocalFile, got.UserInput.Location.LocationType)
	r.Equal(types.LocationTypeLocalFile, got.TransformResources[0].Location.LocationType)
	r.Equal("toiPackage", got.Package.ResourceType)
}

// TestTransformConfigResponseRoundTrip ensures the response type serializes cleanly.
func TestTransformConfigResponseRoundTrip(t *testing.T) {
	r := require.New(t)

	resp := &TransformConfigResponse{
		Location: types.Location{LocationType: types.LocationTypeLocalFile, Value: "/toi/inputs/parameters"},
	}
	data, err := json.Marshal(resp, runtime.JSONOptions)
	r.NoError(err)

	got := &TransformConfigResponse{}
	r.NoError(json.Unmarshal(data, got, runtime.JSONOptions))
	r.Equal(resp.Location, got.Location)
}

// TestCapabilitySpecDeepCopy covers the generated deepcopy of the slice field.
func TestCapabilitySpecDeepCopy(t *testing.T) {
	r := require.New(t)

	spec := &CapabilitySpec{
		Type: runtime.NewUnversionedType("toiConfigTransform"),
		SupportedTransformSpecTypes: []types.Type{
			{Type: runtime.NewUnversionedType("a")},
		},
	}
	clone := spec.DeepCopy()
	r.Equal(spec, clone)
	// Mutating the clone's slice must not affect the original.
	clone.SupportedTransformSpecTypes[0].Type = runtime.NewUnversionedType("b")
	r.NotEqual(spec.SupportedTransformSpecTypes[0].Type, clone.SupportedTransformSpecTypes[0].Type)
}
