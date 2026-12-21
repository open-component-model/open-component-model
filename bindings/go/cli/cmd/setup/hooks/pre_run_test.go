package hooks

import (
	"io"
	"os"
	"testing"

	"github.com/spf13/cobra"
	"github.com/stretchr/testify/require"

	ocmctx "ocm.software/open-component-model/bindings/go/cli/internal/context"
	"ocm.software/open-component-model/bindings/go/cli/internal/flags/log"
)

func TestNonTextLogRenderer(t *testing.T) {
	tests := []struct {
		name string
		args []string
		want bool
	}{
		{
			name: "no flag renders text",
			args: nil,
			want: false,
		},
		{
			// text is the default format, so requesting it explicitly must
			// behave exactly like omitting the flag.
			name: "explicit text renders text",
			args: []string{"--" + log.FormatFlagName, log.FormatText},
			want: false,
		},
		{
			name: "json is another renderer",
			args: []string{"--" + log.FormatFlagName, log.FormatJSON},
			want: true,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			r := require.New(t)

			cmd := &cobra.Command{Use: "ocm", RunE: func(*cobra.Command, []string) error { return nil }}
			log.RegisterLoggingFlags(cmd.PersistentFlags())
			cmd.SetOut(io.Discard)
			cmd.SetErr(io.Discard)
			cmd.SetArgs(tt.args)
			r.NoError(cmd.Execute())

			nonText, err := nonTextLogRenderer(cmd)
			r.NoError(err)
			r.Equal(tt.want, nonText)
		})
	}
}

func TestNonTextLogRenderer_UnregisteredFlag(t *testing.T) {
	r := require.New(t)

	nonText, err := nonTextLogRenderer(&cobra.Command{Use: "ocm"})
	r.Error(err)
	r.False(nonText)
}

// TestPreRunEWithConfig_WithoutPlugins proves the WithoutPlugins knob: with it,
// a command's setup skips plugin-manager (and credential-graph) initialization
// entirely; without it, the manager is set up as usual. The `ocm plugin grant`
// command depends on this: it must run before any plugin could have been
// granted, so plugin registration -- which would fail the startup gate for the
// not-yet-granted plugin -- must not happen.
func TestPreRunEWithConfig_WithoutPlugins(t *testing.T) {
	tests := []struct {
		name           string
		withoutPlugins bool
		wantManager    bool
	}{
		{
			name:           "plugin setup runs by default",
			withoutPlugins: false,
			wantManager:    true,
		},
		{
			name:           "WithoutPlugins skips plugin and credential-graph setup",
			withoutPlugins: true,
			wantManager:    false,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			r := require.New(t)

			cmd := &cobra.Command{Use: "ocm", RunE: func(*cobra.Command, []string) error { return nil }}
			log.RegisterLoggingFlags(cmd.PersistentFlags())
			cmd.SetOut(io.Discard)
			cmd.SetErr(io.Discard)
			// Noop syscalls keep the setup hermetic: no machine configuration is
			// discovered, so no real plugins are loaded.
			syscalls := &ocmctx.Syscalls{
				Stat:        func(_ string) (os.FileInfo, error) { return nil, os.ErrNotExist },
				Getenv:      func(_ string) string { return "" },
				UserHomeDir: func() (string, error) { return "", nil },
				Getwd:       func() (string, error) { return "", nil },
				Executable:  func() (string, error) { return "", nil },
			}
			cmd.SetContext(ocmctx.WithSyscalls(t.Context(), syscalls))
			r.NoError(cmd.ParseFlags(nil))

			r.NoError(PreRunEWithConfig(cmd, Config{WithoutPlugins: tt.withoutPlugins}))

			r.Equal(tt.wantManager, ocmctx.FromContext(cmd.Context()).PluginManager() != nil)
		})
	}
}
