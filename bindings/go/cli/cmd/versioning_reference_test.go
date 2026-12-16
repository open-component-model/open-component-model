package cmd_test

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"ocm.software/open-component-model/bindings/go/cli/cmd/internal/test"
)

const versioningConfigEntry = `- type: versioning.config.ocm.software/v1alpha1
  schemes:
  - name: build
    pattern: '^\d+-\d+$'
  - builtin: loose-semver
`

// Test_ComponentReference_Version_Uses_Versioning_Config covers the rule that
// component references are checked against the configured versioning schemes
// and only warn on a mismatch, while add cv keeps rejecting invalid versions.
func Test_ComponentReference_Version_Uses_Versioning_Config(t *testing.T) {
	r := require.New(t)
	tmp := t.TempDir()

	key := mustKey(t)
	keyPath, chainPath := writeKeyAndChain(t, tmp, key, mustSelfSigned(t, "signer", key))
	cfg := filepath.Join(tmp, "ocmconfig.yaml")
	r.NoError(os.WriteFile(cfg, []byte(pemSigningConfigYAML(rsaConsumerYAML("default", chainPath, keyPath, ""))+versioningConfigEntry), 0o600))

	constructor := filepath.Join(tmp, "component-constructor.yaml")
	r.NoError(os.WriteFile(constructor, []byte(`
name: acme.org/demo
version: 29864-00
provider:
  name: acme.org
resources:
  - name: data
    version: 1.0.0
    type: blob
    input:
      type: utf8/v1
      text: "versioning test"
`), 0o600))
	archive := filepath.Join(tmp, "ctf")
	_, err := test.OCM(t, test.WithArgs("add", "cv", "--config", cfg, "--constructor", constructor, "--repository", archive))
	r.NoError(err)

	ref := archive + "//acme.org/demo:29864-00"

	t.Run("add cv without config rejects the version", func(t *testing.T) {
		_, err := test.OCM(t, test.WithArgs("add", "cv", "--constructor", constructor, "--repository", filepath.Join(t.TempDir(), "ctf")))
		require.Error(t, err)
	})

	withConfig := []struct {
		name string
		args []string
	}{
		{name: "get cv", args: []string{"get", "cv", ref}},
		{name: "download resource", args: []string{"download", "resource", ref, "--identity", "name=data", "--output", filepath.Join(tmp, "data")}},
		{name: "transfer cv", args: []string{"transfer", "cv", ref, filepath.Join(tmp, "target")}},
		{name: "sign cv", args: []string{"sign", "cv", ref}},
		{name: "verify cv", args: []string{"verify", "cv", ref}},
	}
	for _, tc := range withConfig {
		t.Run(tc.name+" with config", func(t *testing.T) {
			logs := test.NewJSONLogReader()
			_, err := test.OCM(t, test.WithArgs(append(tc.args, "--config", cfg)...), test.WithErrorOutput(logs))
			require.NoError(t, err)
			assert.Empty(t, versionWarnings(t, logs), "no version warning for a version the configured schemes accept")
		})
	}

	t.Run("download resource without config warns and succeeds", func(t *testing.T) {
		logs := test.NewJSONLogReader()
		_, err := test.OCM(t, test.WithArgs("download", "resource", ref, "--identity", "name=data", "--output", filepath.Join(t.TempDir(), "data")), test.WithErrorOutput(logs))
		require.NoError(t, err)
		warnings := versionWarnings(t, logs)
		require.Len(t, warnings, 1)
		assert.Contains(t, warnings[0], "29864-00")
		assert.Contains(t, warnings[0], "loose-semver")
	})
}

// versionWarnings returns the messages of warnings about a version that matches
// no versioning scheme.
func versionWarnings(t *testing.T, logs *test.JSONLogReader) []string {
	t.Helper()
	entries, err := logs.List()
	require.NoError(t, err)
	var msgs []string
	for _, e := range entries {
		if strings.EqualFold(e.Level, "warn") && strings.Contains(e.Msg, "versioning schemes") {
			msgs = append(msgs, e.Msg)
		}
	}
	return msgs
}
