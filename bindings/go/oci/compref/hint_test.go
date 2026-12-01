package compref

import (
	"testing"

	"github.com/stretchr/testify/assert"
)

func TestComponentHint(t *testing.T) {
	tests := []struct {
		name      string
		reference string
		want      string
	}{
		{"dotted component segment", "ghcr.io/open-component-model/ocm.software/cli", "ghcr.io/open-component-model//ocm.software/cli"},
		{"single dotted segment", "ghcr.io/org/ocm.software", "ghcr.io/org//ocm.software"},
		{"no dotted segment", "ghcr.io/org/sub", ""},
		{"already a component reference", "ghcr.io/org//ocm.software/cli", ""},
		{"type prefix stripped", "oci::ghcr.io/org/ocm.software/cli", "ghcr.io/org//ocm.software/cli"},
		{"scheme stripped", "https://ghcr.io/org/ocm.software/cli", "ghcr.io/org//ocm.software/cli"},
		{"host only", "ghcr.io", ""},
		{"host and base only", "ghcr.io/org", ""},
		{"IPv6 host kept", "[::1]:5000/org/ocm.software/cli", "[::1]:5000/org//ocm.software/cli"},
		{"type prefix with IPv6 host", "oci::[::1]:5000/org/ocm.software/cli", "[::1]:5000/org//ocm.software/cli"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			assert.Equal(t, tt.want, ComponentHint(tt.reference))
		})
	}
}
