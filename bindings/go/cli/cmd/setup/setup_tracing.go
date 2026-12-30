package setup

import (
	"fmt"

	"github.com/spf13/cobra"

	"ocm.software/open-component-model/bindings/go/cli/cmd/version"
	"ocm.software/open-component-model/bindings/go/internal/telemetry"
)

// ServiceName names the CLI in its traces.
const ServiceName = "ocm-cli"

// Tracing sets the global OpenTelemetry tracer provider through
// [telemetry.Setup]. Without an OTLP endpoint the global provider stays the
// no-op one.
func Tracing(cmd *cobra.Command) error {
	shutdown, err := telemetry.Setup(cmd.Context(), ServiceName, version.Version())
	if err != nil {
		return fmt.Errorf("could not set up tracing: %w", err)
	}
	// Setup runs in the pre-run hook, so a defer here would fire before the
	// command. Finalizers run after it, also when it fails.
	cobra.OnFinalize(shutdown)
	return nil
}
