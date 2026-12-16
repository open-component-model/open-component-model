package ocm

import (
	"bytes"
	"log/slog"
	"regexp"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"ocm.software/open-component-model/bindings/go/runtime/versioning"
)

// captureWarnings swaps the default slog logger; not safe for parallel tests.
func captureWarnings(t *testing.T) *bytes.Buffer {
	t.Helper()
	var buf bytes.Buffer
	prev := slog.Default()
	slog.SetDefault(slog.New(slog.NewTextHandler(&buf, &slog.HandlerOptions{Level: slog.LevelWarn})))
	t.Cleanup(func() { slog.SetDefault(prev) })
	return &buf
}

func TestParseComponentReference_VersionOnlyWarns(t *testing.T) {
	build := versioning.NewRegistry(versioning.NewRegexScheme("build", regexp.MustCompile(`^\d+-\d+$`), nil))
	cases := []struct {
		name     string
		version  string
		registry *versioning.Registry
		warning  []string
	}{
		{name: "default registry valid", version: "1.2.3"},
		{name: "default registry mismatch", version: "29864-00", warning: []string{"29864-00", "loose-semver"}},
		{name: "custom registry valid", version: "29864-00", registry: build},
		{name: "custom registry mismatch", version: "1.2.3", registry: build, warning: []string{"1.2.3", "[build]"}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			logs := captureWarnings(t)
			ref, err := ParseComponentReference(t.Context(), "ghcr.io/org//acme.org/demo:"+tc.version, tc.registry)
			require.NoError(t, err)
			assert.Equal(t, tc.version, ref.Version)

			out := strings.TrimSpace(logs.String())
			if tc.warning == nil {
				assert.Empty(t, out)
				return
			}
			assert.Len(t, strings.Split(out, "\n"), 1)
			for _, s := range tc.warning {
				assert.Contains(t, out, s)
			}
		})
	}
}
