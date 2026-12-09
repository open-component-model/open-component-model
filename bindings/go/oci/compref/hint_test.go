package compref

import (
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
)

func TestRepositoryHint(t *testing.T) {
	tests := []struct {
		name      string
		reference string
		want      string
	}{
		{"empty component after //", "ghcr.io/org//", "ghcr.io/org"},
		{"descriptor path with slash", "ghcr.io/org/component-descriptors/", "ghcr.io/org"},
		{"descriptor path without slash", "ghcr.io/org/component-descriptors", "ghcr.io/org"},
		{"version ignored", "ghcr.io/org//:1.0.0", "ghcr.io/org"},
		{"digest ignored", "ghcr.io/org//@sha256:" + strings.Repeat("a", 64), "ghcr.io/org"},
		{"type prefix kept", "ctf::./archive//:1.0.0", "ctf::./archive"},
		{"scheme kept", "https://ghcr.io/org//", "https://ghcr.io/org"},
		{"port kept", "localhost:5000/org/component-descriptors", "localhost:5000/org"},
		{"plain repository", "ghcr.io/org", ""},
		{"component reference", "ghcr.io/org//ocm.software/cli", ""},
		{"descriptor path with component", "ghcr.io/org/component-descriptors/ocm.software/cli", ""},
		{"scheme only", "https://", ""},
		{"type prefix only", "ctf:://", ""},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			assert.Equal(t, tt.want, RepositoryHint(tt.reference))
		})
	}
}
