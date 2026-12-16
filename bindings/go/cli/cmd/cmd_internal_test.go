package cmd

import (
	"bytes"
	"fmt"
	"net/url"
	"testing"

	"github.com/spf13/cobra"
	"github.com/stretchr/testify/require"
)

func TestExecutePrintsErrorsWithoutURLSecrets(t *testing.T) {
	const raw = "https://user:s3cr3t@example.com/file?token=s3cr3t"
	failure := fmt.Errorf("download of %q failed: %w", raw, &url.Error{Op: "Get", URL: raw, Err: fmt.Errorf("refused")})

	r := require.New(t)
	var stderr bytes.Buffer
	cmd := &cobra.Command{
		Use:          "ocm",
		SilenceUsage: true,
		RunE:         func(*cobra.Command, []string) error { return failure },
	}
	cmd.SetErr(&stderr)
	cmd.SetArgs(nil)

	r.ErrorIs(execute(cmd), failure)
	r.NotContains(stderr.String(), "s3cr3t")
	r.Equal("Error: download of \"https://example.com/file\" failed: Get \"https://example.com/file\": refused\n", stderr.String())
}
