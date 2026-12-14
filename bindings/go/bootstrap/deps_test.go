package bootstrap_test

import (
	"bytes"
	"encoding/json/jsontext"
	"encoding/json/v2"
	"errors"
	"io"
	"os/exec"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
)

// TestNoCLIDependencies guards the bootstrap package against pulling in the
// ocm CLI packages or introducing direct cobra/pflag/viper imports in OCM code.
func TestNoCLIDependencies(t *testing.T) {
	t.Parallel()

	cmd := exec.CommandContext(t.Context(), "go", "list", "-json", "-deps", "./...")
	var stdout, stderr bytes.Buffer
	cmd.Stdout = &stdout
	cmd.Stderr = &stderr
	require.NoError(t, cmd.Run(), "go list failed: %s", stderr.String())

	const (
		ocmPrefix = "ocm.software/open-component-model/"
		cliPrefix = "ocm.software/open-component-model/bindings/go/cli"
	)
	forbiddenDirect := []string{
		"github.com/spf13/cobra",
		"github.com/spf13/pflag",
		"github.com/spf13/viper",
	}

	type pkgInfo struct {
		ImportPath string   `json:"ImportPath"`
		Imports    []string `json:"Imports"`
	}

	dec := jsontext.NewDecoder(&stdout)
	var count int
	for {
		var pkg pkgInfo
		err := json.UnmarshalDecode(dec, &pkg)
		if errors.Is(err, io.EOF) {
			break
		}
		require.NoError(t, err)
		count++

		if pkg.ImportPath == cliPrefix || strings.HasPrefix(pkg.ImportPath, cliPrefix+"/") {
			t.Errorf("bootstrap depends on CLI package %q", pkg.ImportPath)
		}

		if strings.HasPrefix(pkg.ImportPath, ocmPrefix) {
			for _, imp := range pkg.Imports {
				for _, forbidden := range forbiddenDirect {
					if imp == forbidden || strings.HasPrefix(imp, forbidden+"/") {
						t.Errorf("OCM package %q in bootstrap dependency graph directly imports forbidden CLI framework %q", pkg.ImportPath, imp)
					}
				}
			}
		}
	}

	require.Positive(t, count, "expected go list to report at least one package")
}
