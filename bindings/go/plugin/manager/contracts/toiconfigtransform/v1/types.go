package v1

import (
	"ocm.software/open-component-model/bindings/go/plugin/manager/types"
	"ocm.software/open-component-model/bindings/go/runtime"
)

// GetIdentityRequest contains a type for which an identity can be provided during a
// GetIdentity call.
type GetIdentityRequest[T runtime.Typed] struct {
	Typ T `json:"type"`
}

// GetIdentityResponse contains identity information provided by the plugin during a
// GetIdentity call.
type GetIdentityResponse struct {
	Identity map[string]string `json:"identity"`
}

// TransformInput is one input handed to a TOI config transform.
//
// OCM resolves the underlying resource from the component version and MATERIALIZES it to
// a local file BEFORE invoking the plugin. Location therefore MUST be of kind
// types.LocationTypeLocalFile; the plugin reads local files only and performs NO fetching
// or authentication of inputs. Metadata is included so the plugin can tell inputs apart.
type TransformInput struct {
	// Location is the local file OCM materialized for this input (LocationTypeLocalFile).
	// Its MediaType, when known, is carried on the Location.
	Location types.Location `json:"location"`
	// Identity is the resolved resource identity (name, version, extraIdentity). It is
	// empty for the raw user input, which is not a component resource.
	Identity runtime.Identity `json:"identity,omitempty"`
	// ResourceType is the OCM resource type of the input (empty for the user input).
	ResourceType string `json:"resourceType,omitempty"`
}

// TransformConfigRequest is the input to a TOI config transform. Every input is a local
// file materialized by OCM (see TransformInput); the plugin does not fetch or
// authenticate to any content source.
type TransformConfigRequest[T runtime.Typed] struct {
	// Specification is the typed transform specification. Its runtime.Type selects the
	// plugin and MAY be validated against the plugin's declared schema.
	Specification T `json:"specification"`
	// UserInput is the raw (schema-validated) user parameter input.
	UserInput TransformInput `json:"userInput"`
	// TransformResources are the component-local resources the transform needs (for
	// example templates or libraries), in declaration order.
	TransformResources []TransformInput `json:"transformResources,omitempty"`
	// Package is the optional toiPackage specification, provided when the transform needs
	// access to it.
	Package *TransformInput `json:"package,omitempty"`
}

// TransformConfigResponse is the output of a TOI config transform.
type TransformConfigResponse struct {
	// Location is the local file holding the transformed configuration; it MUST be of
	// kind types.LocationTypeLocalFile. Its content becomes `/toi/inputs/parameters`.
	Location types.Location `json:"location"`
}

