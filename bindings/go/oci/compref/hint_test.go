package compref

import (
	"strings"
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
