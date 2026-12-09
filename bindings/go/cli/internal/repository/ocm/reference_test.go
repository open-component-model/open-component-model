package ocm

import (
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestParseComponentOrRepository(t *testing.T) {
	tests := []struct {
		input    string
		wantComp bool
		wantRepo bool
		// wantErr is a substring of the expected error; "" means no error.
		wantErr  string
		wantHint bool
	}{
		{input: "ghcr.io/org//ocm.software/cli:0.1.0", wantComp: true},
		{input: "ghcr.io/org//ocm.software/cli", wantComp: true},
		{input: "ghcr.io/org", wantRepo: true},
		{input: "ghcr.io/org/sub/path", wantRepo: true},
		{input: "https://ghcr.io", wantRepo: true},
		{input: "ctf::./archive", wantRepo: true},
		{input: "oci::http://localhost:5000/org", wantRepo: true},
		{input: `C:\archive`, wantRepo: true},
		// A separator without a component is a mistake, not the whole repository.
		{input: "ghcr.io/org//", wantErr: "no component after the separator", wantHint: true},
		{input: "./archive//", wantErr: "no component after the separator", wantHint: true},
		{input: "ctf::./archive//:1.0.0", wantErr: "no component after the separator", wantHint: true},
		{input: "ghcr.io/org//:1.0.0", wantErr: "no component after the separator", wantHint: true},
		{input: "ghcr.io/org/component-descriptors/", wantErr: "no component after the separator", wantHint: true},
		{input: "ghcr.io/org/component-descriptors/:1.0.0", wantErr: "no component after the separator", wantHint: true},
		// Neither is an invalid component after a separator.
		{input: "ghcr.io/org//ocm.software/", wantErr: "is not a valid component reference"},
		{input: "ghcr.io/org/component-descriptors//", wantErr: "is not a valid component reference"},
		{input: "https://ghcr.io/org/component-descriptors/ocm.software/", wantErr: "is not a valid component reference"},
		{input: "ctf::./archive//Invalid", wantErr: "is not a valid component reference"},
		{input: `ctf::C:\archive\component-descriptors\..`, wantErr: "is not a valid component reference"},
		{input: `C:\archive\\ocm.software\`, wantErr: "is not a valid component reference"},
		{input: `C:\archive\sub`, wantRepo: true},
	}
	for _, tt := range tests {
		t.Run(tt.input, func(t *testing.T) {
			ref, err := ParseComponentOrRepository(tt.input)
			if tt.wantErr != "" {
				require.ErrorContains(t, err, tt.wantErr)
				if tt.wantHint {
					assert.Contains(t, err.Error(), "did you mean")
				}
				return
			}
			require.NoError(t, err)
			assert.Equal(t, tt.wantRepo, ref.IsRepository())
			assert.Equal(t, tt.wantComp, ref.Component() != nil)
			assert.Equal(t, tt.wantRepo, ref.Repository() != nil)
		})
	}
}

func TestRepositoryHint(t *testing.T) {
	tests := []struct {
		name      string
		reference string
		want      string
	}{
		{"empty component after //", "ghcr.io/org//", "ghcr.io/org"},
		{"descriptor path with slash", "ghcr.io/org/component-descriptors/", "ghcr.io/org"},
		{"version ignored", "ghcr.io/org//:1.0.0", "ghcr.io/org"},
		{"digest ignored", "ghcr.io/org//@sha256:" + strings.Repeat("a", 64), "ghcr.io/org"},
		{"type prefix kept", "ctf::./archive//:1.0.0", "ctf::./archive"},
		{"scheme kept", "https://ghcr.io/org//", "https://ghcr.io/org"},
		{"port kept", "localhost:5000/org/component-descriptors/", "localhost:5000/org"},
		{"plain repository", "ghcr.io/org", ""},
		{"component reference", "ghcr.io/org//ocm.software/cli", ""},
		{"descriptor path with component", "ghcr.io/org/component-descriptors/ocm.software/cli", ""},
		{"scheme only", "https://", ""},
		{"type prefix only", "ctf:://", ""},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			assert.Equal(t, tt.want, repositoryHint(tt.reference))
		})
	}
}
