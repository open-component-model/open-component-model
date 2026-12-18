package v1

import (
	"context"

	"ocm.software/open-component-model/bindings/go/plugin/manager/contracts"
	"ocm.software/open-component-model/bindings/go/runtime"
)

// IdentityProvider provides a way to retrieve the identity of a plugin. This identity can
// then further be used to resolve credentials for a specific plugin.
type IdentityProvider[T runtime.Typed] interface {
	contracts.PluginBase
	GetIdentity(ctx context.Context, typ *GetIdentityRequest[T]) (*GetIdentityResponse, error)
}

// TOIConfigTransformPluginContract is the contract a TOI config-transform plugin
// implements. It transforms the raw user input of a TOI package into the content that
// becomes `/toi/inputs/parameters`, using the transform resources and the credentials
// resolved by the OCM CLI.
type TOIConfigTransformPluginContract[T runtime.Typed] interface {
	contracts.PluginBase
	IdentityProvider[T]
	TransformConfig(ctx context.Context, request *TransformConfigRequest[T], credentials runtime.Typed) (*TransformConfigResponse, error)
}
