package v1_test

import (
	"fmt"
	"testing"

	"github.com/stretchr/testify/require"

	constructorv1 "ocm.software/open-component-model/bindings/go/constructor/spec/v1"
	descriptorv2 "ocm.software/open-component-model/bindings/go/descriptor/v2"
	"ocm.software/open-component-model/bindings/go/oci/compref"
	"ocm.software/open-component-model/bindings/go/oci/looseref"
)

// Test_ComponentName_SchemaAndStorageAgreement guards against drift between the places that
// validate a component name: both JSON schemas, compref.Parse, and the OCI reference parser
// used by the stores. OCM is deliberately stricter than OCI, so the two may differ only in
// that direction: every name OCM accepts must be storable.
func Test_ComponentName_SchemaAndStorageAgreement(t *testing.T) {
	cases := []struct {
		name string
		ocm  bool // accepted by the schemas and by compref.Parse
		oci  bool // accepted by looseref.ParseReference below component-descriptors/
	}{
		{name: "acme.org/foo", ocm: true, oci: true},
		{name: "1password.com/cli", ocm: true, oci: true},
		{name: "acme.org/1", ocm: true, oci: true},
		{name: "acme.org/1foo", ocm: true, oci: true},
		{name: "acme.org/v1/2", ocm: true, oci: true},
		{name: "acme.org/a.b", ocm: true, oci: true},
		{name: "acme.org/a_b", ocm: true, oci: true},
		{name: "acme.org/a__b", ocm: true, oci: true},
		{name: "acme.org/a--b", ocm: true, oci: true},
		{name: "acme.org/mycomponent-descriptors", ocm: true, oci: true},

		{name: "acme.org/foo-", ocm: false, oci: false},
		{name: "acme.org/foo_", ocm: false, oci: false},
		{name: "acme.org/-foo", ocm: false, oci: false},
		{name: "acme.org/a_-b", ocm: false, oci: false},
		{name: "acme.org/a___b", ocm: false, oci: false},
		{name: "acme.org/a..b", ocm: false, oci: false},
		{name: "acme.org//foo", ocm: false, oci: false},
		{name: "acme-.org/x", ocm: false, oci: false},
		{name: "acme.org/Foo", ocm: false, oci: false},

		// OCM-specific restrictions on names that OCI could store
		{name: "acme.org", ocm: false, oci: true},
		{name: "acme/foo", ocm: false, oci: true},
		{name: "acme.12/foo", ocm: false, oci: true},
		{name: "acme.org/component-descriptors", ocm: false, oci: true},
		{name: "acme.org/component-descriptors/x", ocm: false, oci: true},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			require.False(t, tc.ocm && !tc.oci, "a name accepted by OCM must be storable in OCI")

			descriptorErr := descriptorv2.ValidateRawYAML(fmt.Appendf(nil, `meta:
  schemaVersion: v2
component:
  name: %q
  version: 1.0.0
  provider: acme
  repositoryContexts: []
  resources: []
  sources: []
  componentReferences: []
`, tc.name))
			constructorErr := constructorv1.ValidateRawYAML(constructorYAMLWithName(tc.name))
			path := compref.DefaultPrefix + "/" + tc.name + ":1.0.0"
			ref, comprefErr := compref.Parse("ctf::/tmp/ctfrepo/" + path)
			_, ociErr := looseref.ParseReference("registry.example.com/" + path)

			require.Equal(t, tc.ocm, descriptorErr == nil, "descriptor schema: %v", descriptorErr)
			require.Equal(t, tc.ocm, constructorErr == nil, "constructor schema: %v", constructorErr)
			require.Equal(t, tc.ocm, comprefErr == nil, "compref: %v", comprefErr)
			if tc.ocm {
				require.Equal(t, tc.name, ref.Component)
			}
			require.Equal(t, tc.oci, ociErr == nil, "looseref: %v", ociErr)
		})
	}
}
