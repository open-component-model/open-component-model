package portable_test

import (
	"context"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"ocm.software/open-component-model/bindings/go/plugin/portable"
	"ocm.software/open-component-model/bindings/go/plugin/portable/privilege"
)

// contentContract is the single-export contract implemented by contentguest.
var contentContract = portable.Contract{
	Name:    "test.Content",
	Exports: []string{"ProbeFilesystem"},
}

const cgID = "contentguest"

func loadContentGuest(t *testing.T) (*portable.Runner, *portable.Plugin) {
	t.Helper()
	wasm := buildReactor(t, "./internal/contentguest")
	runner := portable.NewRunner(t.Context())
	t.Cleanup(func() { _ = runner.Close(context.WithoutCancel(t.Context())) })
	plugin, err := runner.Load(t.Context(), cgID, wasm, contentContract)
	require.NoError(t, err)
	t.Cleanup(func() { _ = plugin.Close(context.WithoutCancel(t.Context())) })
	return runner, plugin
}

// TestFSTempConfinement proves the fs:temp demonstrator and the sandbox's
// confinement: with fs:temp GRANTED the guest can write /tmp, and in every case
// it cannot write outside its mounts (the escape attempt always fails).
func TestFSTempConfinement(t *testing.T) {
	_, plugin := loadContentGuest(t)

	en, err := privilege.Compile(t.Context(), cgID, []privilege.Grant{{Kind: privilege.FSTemp}})
	require.NoError(t, err)

	res, err := plugin.InvokeWith(t.Context(), "ProbeFilesystem", portable.Request{},
		portable.InvokeOptions{Enforcer: en})
	require.NoError(t, err)
	require.Nil(t, res.Err)
	assert.Contains(t, res.Response.Digest, "temp=yes", "fs:temp granted -> /tmp is writable")
	assert.Contains(t, res.Response.Digest, "escape=no", "no mount outside grants -> escape write fails")
}

// TestFSTempDeniedWhenNotGranted proves that without fs:temp the guest has no
// /tmp at all: the write fails (the sandbox confines it to exactly what was
// granted). The call still succeeds because a denied FS op is data, not a crash.
func TestFSTempDeniedWhenNotGranted(t *testing.T) {
	_, plugin := loadContentGuest(t)

	// Enforcer with NO grants.
	en, err := privilege.Compile(t.Context(), cgID, nil)
	require.NoError(t, err)

	res, err := plugin.InvokeWith(t.Context(), "ProbeFilesystem", portable.Request{},
		portable.InvokeOptions{Enforcer: en})
	require.NoError(t, err)
	require.Nil(t, res.Err)
	assert.Contains(t, res.Response.Digest, "temp=no", "fs:temp not granted -> /tmp not mounted -> write fails")
	assert.Contains(t, res.Response.Digest, "escape=no")
}

// TestSeeContentGranted proves a plugin granted ocm:see-content for a matching
// source repository URI (via glob) is allowed to run on content from it.
func TestSeeContentGranted(t *testing.T) {
	_, plugin := loadContentGuest(t)

	en, err := privilege.Compile(t.Context(), cgID,
		privilege.GrantsForTargets(privilege.OCMSeeContent, "ghcr.io/trusted/*"))
	require.NoError(t, err)

	res, err := plugin.InvokeWith(t.Context(), "ProbeFilesystem", portable.Request{},
		portable.InvokeOptions{Enforcer: en, InputContentOrigins: []string{"ghcr.io/trusted/widget"}})
	require.NoError(t, err, "content from a granted source repo must be permitted")
	require.Nil(t, res.Err)
}

// TestSeeContentDeniedHardFails proves the hard-failure semantics: when the
// plugin is fed content from a source repository it was NOT granted to see, the
// call fails before the guest runs, with an actionable error naming the origin.
func TestSeeContentDeniedHardFails(t *testing.T) {
	_, plugin := loadContentGuest(t)

	en, err := privilege.Compile(t.Context(), cgID,
		privilege.GrantsForTargets(privilege.OCMSeeContent, "ghcr.io/trusted/*"))
	require.NoError(t, err)

	_, err = plugin.InvokeWith(t.Context(), "ProbeFilesystem", portable.Request{},
		portable.InvokeOptions{Enforcer: en, InputContentOrigins: []string{"ghcr.io/untrusted/evil"}})
	require.Error(t, err, "content from an ungranted source repo must hard-fail")
	assert.True(t, strings.Contains(err.Error(), "not permitted to see content"),
		"error should explain the denial; got: %v", err)
	assert.Contains(t, err.Error(), "ghcr.io/untrusted/evil", "error should name the origin")
}

// TestSeeContentMultipleOrigins proves the all-must-be-granted rule for content
// assembled from several source repositories: if ANY origin is ungranted the
// call hard-fails (naming that origin), and when ALL origins are granted it
// proceeds. This is the zero-to-many internal plumbing: one call may be fed
// content from multiple related sources.
func TestSeeContentMultipleOrigins(t *testing.T) {
	_, plugin := loadContentGuest(t)

	en, err := privilege.Compile(t.Context(), cgID,
		privilege.GrantsForTargets(privilege.OCMSeeContent, "ghcr.io/trusted/*", "registry.example.com/team-a/*"))
	require.NoError(t, err)

	// All origins granted -> proceeds.
	res, err := plugin.InvokeWith(t.Context(), "ProbeFilesystem", portable.Request{},
		portable.InvokeOptions{Enforcer: en, InputContentOrigins: []string{
			"ghcr.io/trusted/widget",
			"registry.example.com/team-a/svc",
		}})
	require.NoError(t, err, "all origins granted -> call proceeds")
	require.Nil(t, res.Err)

	// One origin ungranted -> hard fail naming the offending origin.
	_, err = plugin.InvokeWith(t.Context(), "ProbeFilesystem", portable.Request{},
		portable.InvokeOptions{Enforcer: en, InputContentOrigins: []string{
			"ghcr.io/trusted/widget",
			"ghcr.io/untrusted/evil",
		}})
	require.Error(t, err, "any ungranted origin must hard-fail (all-must-be-granted)")
	assert.Contains(t, err.Error(), "ghcr.io/untrusted/evil", "error should name the offending origin")
}
