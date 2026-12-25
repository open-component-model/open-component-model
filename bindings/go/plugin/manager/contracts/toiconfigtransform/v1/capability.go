package v1

import (
	"ocm.software/open-component-model/bindings/go/plugin/manager/types"
	"ocm.software/open-component-model/bindings/go/runtime"
)

// TOIConfigTransformPluginType is the plugin capability type for TOI config transforms.
const TOIConfigTransformPluginType types.PluginType = "toiConfigTransform"

// Scheme holds the capability spec type for this plugin capability.
var Scheme *runtime.Scheme

func init() {
	Scheme = runtime.NewScheme()
	Scheme.MustRegisterWithAlias(&CapabilitySpec{}, runtime.NewUnversionedType(string(TOIConfigTransformPluginType)))
}

// CapabilitySpec specifies the supported transform specification types of a plugin for
// the TOI config-transform capability. The plugin is selected by matching the
// runtime.Type of a transform Specification against SupportedTransformSpecTypes.
// +k8s:deepcopy-gen:interfaces=ocm.software/open-component-model/bindings/go/runtime.Typed
// +k8s:deepcopy-gen=true
// +ocm:typegen=true
type CapabilitySpec struct {
	Type runtime.Type `json:"type"`
	// SupportedTransformSpecTypes lists the transform specification types this plugin
	// can process, each optionally carrying a JSON schema for validation.
	SupportedTransformSpecTypes []types.Type `json:"supportedTransformSpecTypes"`
}
