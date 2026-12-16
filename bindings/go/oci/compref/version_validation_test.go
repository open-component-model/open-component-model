package compref

import (
	"regexp"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"ocm.software/open-component-model/bindings/go/runtime/versioning"
)

func buildRegistry() *versioning.Registry {
	return versioning.NewRegistry(versioning.NewRegexScheme("build", regexp.MustCompile(`^\d+-\d+$`), nil))
}

func errorIs(target error) assert.ErrorAssertionFunc {
	return func(t assert.TestingT, err error, i ...interface{}) bool {
		return assert.ErrorIs(t, err, target, i...)
	}
}

func Test_Ref_ValidateVersion(t *testing.T) {
	cases := []struct {
		name     string
		input    string
		registry *versioning.Registry
		err      assert.ErrorAssertionFunc
	}{
		{name: "default registry semver", input: "ghcr.io/org//acme.org/demo:1.2.3", err: assert.NoError},
		{name: "default registry non-semver", input: "ghcr.io/org//acme.org/demo:29864-00", err: errorIs(ErrInvalidVersion)},
		{name: "custom registry match", input: "ghcr.io/org//acme.org/demo:29864-00", registry: buildRegistry(), err: assert.NoError},
		// a custom-only registry has no implicit loose-semver fallback
		{name: "custom registry semver", input: "ghcr.io/org//acme.org/demo:1.2.3", registry: buildRegistry(), err: errorIs(ErrInvalidVersion)},
		{name: "no version", input: "ghcr.io/org//acme.org/demo", registry: buildRegistry(), err: assert.NoError},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			ref, err := Parse(tc.input)
			require.NoError(t, err)
			tc.err(t, ref.ValidateVersion(tc.registry))
		})
	}
}

func Test_Ref_ValidateVersion_ErrorNamesVersionAndSchemes(t *testing.T) {
	ref, err := Parse("ghcr.io/org//acme.org/demo:1.2.3")
	require.NoError(t, err)
	err = ref.ValidateVersion(buildRegistry())
	require.ErrorIs(t, err, ErrInvalidVersion)
	require.ErrorContains(t, err, `"1.2.3"`)
	require.ErrorContains(t, err, "acme.org/demo")
	require.ErrorContains(t, err, "[build]")
	assert.NotContains(t, err.Error(), VersionRegex)
}
