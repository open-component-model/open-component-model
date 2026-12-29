// Package v1 contains the contract and types for the TOI config-transform plugin
// capability.
//
// A toiConfigTransform plugin transforms a TOI package's raw user input into the
// content that becomes `/toi/inputs/parameters` for the executor. It receives the
// transform resources (component-local blobs such as templates/libraries), the raw
// user input, optionally the package itself, and the credentials already resolved by
// the OCM CLI. The plugin is selected by the runtime.Type of the transform
// Specification.
//
// The contracts are categorized based on their functionality:
//
//   - IdentityProvider: provides the identity of a typed object, used to resolve
//     credentials for the plugin.
//   - TOIConfigTransformPluginContract: defines the Transform method.
//
// The types define the request and response structures used by the contract. Data is
// exchanged by location rather than inline bytes, consistent with other OCM plugin
// contracts.
package v1
