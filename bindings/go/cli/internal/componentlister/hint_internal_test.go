package componentlister

import (
	"errors"
	"fmt"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"ocm.software/open-component-model/bindings/go/oci/docker"
)

func TestWithComponentHint(t *testing.T) {
	const ref = "ghcr.io/org/ocm.software/cli"
	tests := []struct {
		name     string
		err      error
		ref      string
		wantHint bool
	}{
		{"no components found", fmt.Errorf("%w in repository %q", ErrNoComponentsFound, ref), ref, true},
		{"catalog scan limit", fmt.Errorf("listing: %w", docker.ErrCatalogScanLimit), ref, true},
		{"other error", errors.New("401 unauthorized"), ref, false},
		{"no hint applies", fmt.Errorf("%w", ErrNoComponentsFound), "ghcr.io/org", false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got := withComponentHint(tt.err, tt.ref)
			require.ErrorIs(t, got, tt.err)
			if tt.wantHint {
				assert.Contains(t, got.Error(), `did you mean "ghcr.io/org//ocm.software/cli"?`)
			} else {
				assert.Equal(t, tt.err.Error(), got.Error())
			}
		})
	}
}
