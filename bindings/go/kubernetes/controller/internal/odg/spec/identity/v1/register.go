package v1

import "ocm.software/open-component-model/bindings/go/runtime"

var scheme = runtime.NewScheme()

func init() {
	MustRegisterIdentityType(scheme)
}

// MustRegisterIdentityType registers the consumer identity types of this package
// (PostgreSQL/v1, OIDCClient/v1, ODG/v1, BlackDuck/v1, BDBA/v1, each with its unversioned
// alias) in the given scheme.
func MustRegisterIdentityType(scheme *runtime.Scheme) {
	scheme.MustRegisterWithAlias(&PostgreSQLIdentity{}, PostgreSQLVersionedType, PostgreSQLType)
	scheme.MustRegisterWithAlias(&OIDCClientIdentity{}, OIDCClientVersionedType, OIDCClientType)
	scheme.MustRegisterWithAlias(&ODGIdentity{}, ODGVersionedType, ODGType)
	scheme.MustRegisterWithAlias(&BlackDuckIdentity{}, BlackDuckVersionedType, BlackDuckType)
	scheme.MustRegisterWithAlias(&BDBAIdentity{}, BDBAVersionedType, BDBAType)
}

// Provider provides the consumer identity types of this package for registration with
// the credential type registry of a plugin manager:
//
//	pm.CredentialTypeRegistry.RegisterInternalCredentialTypeSchemeProvider(identityv1.Provider{})
//
// It introduces no credential types: the identities are resolved to Credentials/v1.
type Provider struct{}

// GetCredentialTypeScheme returns an empty scheme: the package has no credential types.
func (Provider) GetCredentialTypeScheme() *runtime.Scheme {
	return runtime.NewScheme()
}

// GetConsumerIdentityTypeScheme returns the scheme with the consumer identity types.
func (Provider) GetConsumerIdentityTypeScheme() *runtime.Scheme {
	return scheme
}
