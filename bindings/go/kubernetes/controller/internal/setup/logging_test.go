package setup_test

import (
	"bytes"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
	"sigs.k8s.io/controller-runtime/pkg/log/zap"

	"ocm.software/open-component-model/bindings/go/kubernetes/controller/internal/setup"
)

func TestNewSlogLogger(t *testing.T) {
	r := require.New(t)
	var out bytes.Buffer
	opts := setup.ZapOptions()
	opts.DestWriter = &out
	logger := setup.NewSlogLogger(zap.New(zap.UseFlagOptions(&opts)))

	for range 3 {
		logger.WarnContext(t.Context(), "plain HTTP is enabled", "host", "registry:5000")
	}

	// One line with no stack trace after it.
	lines := strings.Split(strings.TrimSuffix(out.String(), "\n"), "\n")
	r.Len(lines, 1, out.String())
	r.Contains(lines[0], "\tWARN\tsetup/logging_test.go")
	r.Contains(lines[0], "plain HTTP is enabled\t{\"host\": \"registry:5000\"}")
}
