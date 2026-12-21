package identity

import (
	v1 "ocm.software/open-component-model/bindings/go/notation/spec/identity/v1"
	"ocm.software/open-component-model/bindings/go/runtime"
)

var Scheme = runtime.NewScheme()

func init() {
	v1.MustRegisterIdentityType(Scheme)
}
