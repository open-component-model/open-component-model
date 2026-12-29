// Package builtin provides a built-in, in-process implementation of the TOI
// config-transform contract. It exists so the TOI feature has a usable transform without
// requiring an external plugin, and so the contract wiring is exercisable in tests.
package builtin

import (
	"context"

	v1 "ocm.software/open-component-model/bindings/go/plugin/manager/contracts/toiconfigtransform/v1"
	"ocm.software/open-component-model/bindings/go/runtime"
)

// PassThroughType is the transform specification type handled by PassThrough.
const PassThroughType = "toiConfigTransform.passthrough.ocm.software"

// PassThrough is the simplest possible TOI config transform: it returns the raw user
// input unchanged as the transformed parameters. It is a stub that proves the contract
// plumbing; a real transform would render templates and inject credentials.
type PassThrough struct{}

var _ v1.TOIConfigTransformPluginContract[runtime.Typed] = (*PassThrough)(nil)

// New returns a built-in pass-through transform.
func New() *PassThrough {
	return &PassThrough{}
}

// Ping is a no-op health check for the in-process implementation.
func (*PassThrough) Ping(context.Context) error {
	return nil
}

// GetIdentity returns an empty identity: the pass-through transform needs no credentials.
func (*PassThrough) GetIdentity(_ context.Context, _ *v1.GetIdentityRequest[runtime.Typed]) (*v1.GetIdentityResponse, error) {
	return &v1.GetIdentityResponse{Identity: map[string]string{}}, nil
}

// TransformConfig returns the raw user input's local file Location unchanged as the
// transformed parameters. Credentials, transform resources, and input metadata are
// ignored. A real transform would read the local files, render templates, inject
// credentials, and write a new local file.
func (*PassThrough) TransformConfig(_ context.Context, request *v1.TransformConfigRequest[runtime.Typed], _ runtime.Typed) (*v1.TransformConfigResponse, error) {
	return &v1.TransformConfigResponse{Location: request.UserInput.Location}, nil
}
