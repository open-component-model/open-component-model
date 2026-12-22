package manager

import (
	"encoding/json/v2"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	genericv1 "ocm.software/open-component-model/bindings/go/configuration/generic/v1/spec"
	"ocm.software/open-component-model/bindings/go/runtime"
)

// mustType parses a type string, failing the test if it is malformed.
func mustType(t *testing.T, s string) runtime.Type {
	t.Helper()
	typ, err := runtime.TypeFromString(s)
	require.NoError(t, err)
	return typ
}

// testConfigRaw builds a raw configuration entry the way the OCM config loader
// produces them: the type is carried inside the entry's own JSON document.
func testConfigRaw(t *testing.T, typ, jsonValue string) *runtime.Raw {
	t.Helper()
	var raw runtime.Raw
	require.NoError(t, json.Unmarshal([]byte(jsonValue), &raw, runtime.JSONOptions), "building raw config entry")
	assert.Equal(t, typ, raw.GetType().String(), "entry type must round-trip")
	return &raw
}

const testConfigType = "portableTestConfig/v1alpha1"

func testOCMConfig(t *testing.T, entries ...*runtime.Raw) *genericv1.Config {
	t.Helper()
	return &genericv1.Config{
		Type:           runtime.NewVersionedType("generic.config.ocm.software", "v1"),
		Configurations: entries,
	}
}

// TestConfigForPlugin_MatchingEntryReturned is the happy path: the plugin
// declares a config type and the user's configuration contains an entry of
// exactly that type; the filter returns it.
func TestConfigForPlugin_MatchingEntryReturned(t *testing.T) {
	entry := testConfigRaw(t, testConfigType, `{"type":"portableTestConfig/v1alpha1","salt":"super-salt"}`)
	entries, err := configForPlugin(testOCMConfig(t, entry), "my-plugin", []runtime.Type{mustType(t, testConfigType)})
	require.NoError(t, err)
	require.Len(t, entries, 1)
	assert.Equal(t, testConfigType, entries[0].GetType().String())
}

// TestConfigForPlugin_DeclaredButAbsentFailsRegistration mirrors the native
// registration semantics AND the exact error message: a plugin that declares
// config types for which the configuration has no entries fails registration.
func TestConfigForPlugin_DeclaredButAbsentFailsRegistration(t *testing.T) {
	other := testConfigRaw(t, "some.other.config/v1", `{"type":"some.other.config/v1","x":1}`)
	_, err := configForPlugin(testOCMConfig(t, other), "my-plugin", []runtime.Type{mustType(t, testConfigType)})
	require.Error(t, err)
	// Same message as manager.addPlugin produces for native plugins.
	assert.EqualError(t, err, "no configuration found for plugin my-plugin; requested configuration types: [portableTestConfig/v1alpha1]")
}

// TestConfigForPlugin_VersionMismatchIsNoMatch: the filter matches exact
// runtime.Type values; a versioned declaration does not match an unversioned
// entry (and vice versa), mirroring the native path.
func TestConfigForPlugin_VersionMismatchIsNoMatch(t *testing.T) {
	unversioned := testConfigRaw(t, "portableTestConfig", `{"type":"portableTestConfig","salt":"s"}`)
	_, err := configForPlugin(testOCMConfig(t, unversioned), "my-plugin", []runtime.Type{mustType(t, testConfigType)})
	require.Error(t, err, "versioned declaration must not match an unversioned entry")
	assert.Contains(t, err.Error(), "no configuration found for plugin")
}

// TestConfigForPlugin_NoDeclarationNoError: a plugin that declares no config
// types gets no configuration and no error, regardless of what the user's
// configuration contains.
func TestConfigForPlugin_NoDeclarationNoError(t *testing.T) {
	entry := testConfigRaw(t, testConfigType, `{"type":"portableTestConfig/v1alpha1","salt":"s"}`)
	entries, err := configForPlugin(testOCMConfig(t, entry), "my-plugin", nil)
	require.NoError(t, err)
	assert.Empty(t, entries)
}

// TestConfigForPlugin_NilConfigSkipsCheck: no configuration provided at all
// means no entries and no error -- the native path skips the check when the
// manager was given no configuration, and portable mirrors that.
func TestConfigForPlugin_NilConfigSkipsCheck(t *testing.T) {
	entries, err := configForPlugin(nil, "my-plugin", []runtime.Type{mustType(t, testConfigType)})
	require.NoError(t, err)
	assert.Empty(t, entries)
}
