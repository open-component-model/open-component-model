package log

import (
	"bytes"
	"log/slog"
	"testing"

	"github.com/spf13/cobra"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestRegisterLoggingFlags(t *testing.T) {
	cmd := &cobra.Command{}
	RegisterLoggingFlags(cmd.PersistentFlags())

	// Verify that all flags are registered
	assert.NotNil(t, cmd.PersistentFlags().Lookup(FormatFlagName))
	assert.NotNil(t, cmd.PersistentFlags().Lookup(LevelFlagName))
	assert.NotNil(t, cmd.PersistentFlags().Lookup(OutputFlagName))
}

func TestGetBaseLogger(t *testing.T) {
	tests := []struct {
		name   string
		format string
		level  string
		output string
	}{
		{
			name:   "valid json format with debug level to stdout",
			format: FormatJSON,
			level:  LevelDebug,
			output: OutputStdout,
		},
		{
			name:   "valid text format with info level to stderr",
			format: FormatText,
			level:  LevelInfo,
			output: OutputStderr,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			cmd := &cobra.Command{}
			RegisterLoggingFlags(cmd.Flags())

			// Set the flags
			require.NoError(t, cmd.Flags().Set(FormatFlagName, tt.format))
			require.NoError(t, cmd.Flags().Set(LevelFlagName, tt.level))
			require.NoError(t, cmd.Flags().Set(OutputFlagName, tt.output))

			logger, err := GetBaseLogger(cmd)
			require.NoError(t, err)
			assert.NotNil(t, logger)
		})
	}
}

func TestGetBaseLoggerRedactsURLSecrets(t *testing.T) {
	for _, format := range []string{FormatJSON, FormatText} {
		t.Run(format, func(t *testing.T) {
			var out bytes.Buffer
			cmd := &cobra.Command{}
			cmd.SetErr(&out)
			RegisterLoggingFlags(cmd.Flags())
			require.NoError(t, cmd.Flags().Set(FormatFlagName, format))
			require.NoError(t, cmd.Flags().Set(OutputFlagName, OutputStderr))

			logger, err := GetBaseLogger(cmd)
			require.NoError(t, err)
			logger.Info("fetching https://example.com/index.yaml?token=s3cr3t", "url", "https://user:s3cr3t@example.com/charts")

			assert.NotContains(t, out.String(), "s3cr3t")
			assert.Contains(t, out.String(), "https://example.com/charts")
		})
	}
}

func TestLoggerLevelFromCommand(t *testing.T) {
	tests := []struct {
		name        string
		level       string
		expectLevel slog.Level
	}{
		{
			name:        "debug level",
			level:       LevelDebug,
			expectLevel: slog.LevelDebug,
		},
		{
			name:        "info level",
			level:       LevelInfo,
			expectLevel: slog.LevelInfo,
		},
		{
			name:        "warn level",
			level:       LevelWarn,
			expectLevel: slog.LevelWarn,
		},
		{
			name:        "error level",
			level:       LevelError,
			expectLevel: slog.LevelError,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			cmd := &cobra.Command{}
			RegisterLoggingFlags(cmd.Flags())
			require.NoError(t, cmd.Flags().Set(LevelFlagName, tt.level))

			level, err := loggerLevelFromCommand(cmd)
			require.NoError(t, err)
			assert.Equal(t, tt.expectLevel, level)
		})
	}
}
