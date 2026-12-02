package ocmconfig_test

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"

	genericv1 "ocm.software/open-component-model/bindings/go/configuration/generic/v1/spec"
	"ocm.software/open-component-model/bindings/go/kubernetes/controller/internal/ocmconfig"
)

// filesystemConfig returns a configuration whose filesystem.config names tempFolder.
func filesystemConfig(t *testing.T, tempFolder string) *genericv1.Config {
	t.Helper()
	var cfg genericv1.Config
	require.NoError(t, genericv1.Scheme.Decode(strings.NewReader(
		"type: generic.config.ocm.software/v1\nconfigurations:\n"+
			"  - type: filesystem.config.ocm.software/v1alpha1\n"+
			"    tempFolder: '"+tempFolder+"'\n"), &cfg))
	return &cfg
}

func TestTempDir(t *testing.T) {
	t.Run("a directory of the process below the tempFolder", func(t *testing.T) {
		r := require.New(t)
		tempFolder := t.TempDir()
		neighbour := filepath.Join(tempFolder, "neighbour")
		r.NoError(os.Mkdir(neighbour, 0o700))

		dir, remove, err := ocmconfig.TempDir(filesystemConfig(t, tempFolder), "example")
		r.NoError(err)
		r.Equal(tempFolder, filepath.Dir(dir))
		r.True(strings.HasPrefix(filepath.Base(dir), "example-"), dir)
		r.DirExists(dir)

		other, removeOther, err := ocmconfig.TempDir(filesystemConfig(t, tempFolder), "example")
		r.NoError(err)
		r.NotEqual(dir, other, "every process gets a directory of its own")
		r.NoError(removeOther())

		// What the process left behind goes with the directory, and nothing else.
		r.NoError(os.MkdirAll(filepath.Join(dir, "scan", "layers"), 0o700))
		r.NoError(os.WriteFile(filepath.Join(dir, "scan", "layers", "blob"), []byte("content"), 0o600))
		r.NoError(remove())
		r.NoDirExists(dir)
		r.NoDirExists(other)
		r.DirExists(neighbour)
	})

	t.Run("without filesystem.config the temporary directory of the system", func(t *testing.T) {
		system := t.TempDir()
		t.Setenv("TMPDIR", system) // Unix
		t.Setenv("TMP", system)    // Windows

		dir, remove, err := ocmconfig.TempDir(nil, "example")
		require.NoError(t, err)
		require.Equal(t, filepath.Clean(os.TempDir()), filepath.Dir(dir))
		require.NoError(t, remove())
		require.NoDirExists(t, dir)
	})

	t.Run("the tempFolder has to exist", func(t *testing.T) {
		_, _, err := ocmconfig.TempDir(filesystemConfig(t, filepath.Join(t.TempDir(), "missing")), "example")
		require.ErrorContains(t, err, "temporary directory")
	})
}
