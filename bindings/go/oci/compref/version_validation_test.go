package compref

import (
	"bytes"
	"encoding/json/v2"
	"log/slog"
	"regexp"
	"strings"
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

func Test_Parse_UnknownVersionValidationPolicy(t *testing.T) {
	_, err := Parse("ghcr.io/org//acme.org/demo:1.2.3", WithVersionValidationPolicy("Sometimes"))
	require.ErrorContains(t, err, `unknown version validation policy "Sometimes"`)
}

func Test_Parse_EmptyVersionValidationPolicyMeansAlways(t *testing.T) {
	_, err := Parse("ghcr.io/org//acme.org/demo:29864-00",
		WithVersionValidationPolicy(VersionValidationPolicyNever), WithVersionValidationPolicy(""))
	require.ErrorIs(t, err, ErrInvalidVersion)
}

func Test_Parse_InvalidVersionErrorNamesSchemes(t *testing.T) {
	_, err := Parse("ghcr.io/org//acme.org/demo:1.2.3", WithVersioningRegistry(buildRegistry()))
	require.ErrorIs(t, err, ErrInvalidVersion)
	require.ErrorContains(t, err, `"1.2.3"`)
	require.ErrorContains(t, err, "[build]")
	assert.NotContains(t, err.Error(), VersionRegex)
}

// captureWarnings is not safe for parallel tests: it swaps the default slog logger.
func captureWarnings(t *testing.T) *bytes.Buffer {
	t.Helper()
	var buf bytes.Buffer
	prev := slog.Default()
	slog.SetDefault(slog.New(slog.NewJSONHandler(&buf, &slog.HandlerOptions{Level: slog.LevelWarn})))
	t.Cleanup(func() { slog.SetDefault(prev) })
	return &buf
}

func Test_Parse_NeverPolicyLogging(t *testing.T) {
	cases := []struct {
		name     string
		version  string
		registry *versioning.Registry
		warns    bool
		schemes  string
	}{
		{name: "default registry valid", version: "1.2.3", warns: false},
		{name: "default registry mismatch", version: "29864-00", warns: true, schemes: "loose-semver"},
		{name: "custom registry valid", version: "29864-00", registry: buildRegistry(), warns: false},
		{name: "custom registry mismatch", version: "1.2.3", registry: buildRegistry(), warns: true, schemes: "build"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			buf := captureWarnings(t)
			opts := []Option{WithVersionValidationPolicy(VersionValidationPolicyNever)}
			if tc.registry != nil {
				opts = append(opts, WithVersioningRegistry(tc.registry))
			}
			ref, err := Parse("ghcr.io/org//acme.org/demo:"+tc.version, opts...)
			require.NoError(t, err)
			require.Equal(t, tc.version, ref.Version)

			lines := strings.Split(strings.TrimSpace(buf.String()), "\n")
			if !tc.warns {
				assert.Empty(t, strings.TrimSpace(buf.String()))
				return
			}
			require.Len(t, lines, 1)
			var entry map[string]any
			require.NoError(t, json.Unmarshal([]byte(lines[0]), &entry))
			assert.Equal(t, "WARN", entry["level"])
			assert.Equal(t, tc.version, entry["version"])
			assert.Contains(t, entry["msg"], tc.version)
			assert.Contains(t, entry["msg"], tc.schemes)
		})
	}
}
