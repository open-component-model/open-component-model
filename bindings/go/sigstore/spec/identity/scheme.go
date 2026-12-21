package identity

import (
	"ocm.software/open-component-model/bindings/go/runtime"
	signerv1 "ocm.software/open-component-model/bindings/go/sigstore/spec/identity/signer/v1alpha1"
	verifierv1 "ocm.software/open-component-model/bindings/go/sigstore/spec/identity/verifier/v1alpha1"
)

var Scheme = runtime.NewScheme()

func init() {
	signerv1.MustRegisterIdentityType(Scheme)
	verifierv1.MustRegisterIdentityType(Scheme)
}
