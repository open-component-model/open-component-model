package telemetry

import (
	"os/exec"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// TestBinariesDoNotLinkGRPC keeps gRPC out of the shipped programs. The
// official OTLP exporters, otlptracehttp included, link it and add about 14 MB
// to the CLI. One import of them anywhere brings it back.
func TestBinariesDoNotLinkGRPC(t *testing.T) {
	const module = "ocm.software/open-component-model/bindings/go/"
	for _, program := range []string{"cli", "kubernetes/controller/cmd"} {
		t.Run(program, func(t *testing.T) {
			var stderr strings.Builder
			cmd := exec.CommandContext(t.Context(), "go", "list", "-deps", module+program)
			cmd.Stderr = &stderr
			out, err := cmd.Output()
			require.NoError(t, err, stderr.String())

			for pkg := range strings.Lines(string(out)) {
				pkg = strings.TrimSpace(pkg)
				assert.False(t,
					strings.HasPrefix(pkg, "google.golang.org/grpc") || strings.HasPrefix(pkg, "github.com/grpc-ecosystem/"),
					"%s links %s", program, pkg)
			}
		})
	}
}
