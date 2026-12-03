package ocm

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestParseComponentOrRepository(t *testing.T) {
	tests := []struct {
		input    string
		wantComp bool
		wantErr  bool
	}{
		{input: "ghcr.io/org//ocm.software/cli:0.1.0", wantComp: true},
		{input: "ghcr.io/org//ocm.software/cli", wantComp: true},
		{input: "ghcr.io/org"},
		{input: "ghcr.io/org/sub/path"},
		// A "//" without a component is a mistake, not the whole repository.
		{input: "ghcr.io/org//", wantErr: true},
		{input: "./archive//", wantErr: true},
	}
	for _, tt := range tests {
		t.Run(tt.input, func(t *testing.T) {
			ref, err := ParseComponentOrRepository(tt.input)
			if tt.wantErr {
				require.Error(t, err)
				assert.Contains(t, err.Error(), `no component after "//"`)
				return
			}
			require.NoError(t, err)
			assert.Equal(t, tt.wantComp, !ref.IsRepository())
		})
	}
}
