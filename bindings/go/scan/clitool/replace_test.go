package clitool

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/require"
)

func TestReplaceDir(t *testing.T) {
	write := func(t *testing.T, dir, content string) {
		t.Helper()
		require.NoError(t, os.MkdirAll(dir, 0o750))
		require.NoError(t, os.WriteFile(filepath.Join(dir, "file"), []byte(content), 0o600))
	}
	read := func(t *testing.T, dir string) string {
		t.Helper()
		data, err := os.ReadFile(filepath.Join(dir, "file"))
		require.NoError(t, err)
		return string(data)
	}

	t.Run("takes the place of nothing", func(t *testing.T) {
		base := t.TempDir()
		write(t, filepath.Join(base, "new"), "new")
		require.NoError(t, ReplaceDir(filepath.Join(base, "new"), filepath.Join(base, "target"), filepath.Join(base, "old")))
		require.Equal(t, "new", read(t, filepath.Join(base, "target")))
		require.NoDirExists(t, filepath.Join(base, "new"))
		require.NoDirExists(t, filepath.Join(base, "old"), "nothing was moved aside")
	})

	t.Run("takes the place of a directory, which is moved aside", func(t *testing.T) {
		base := t.TempDir()
		write(t, filepath.Join(base, "new"), "new")
		write(t, filepath.Join(base, "target"), "old")
		require.NoError(t, ReplaceDir(filepath.Join(base, "new"), filepath.Join(base, "target"), filepath.Join(base, "old")))
		require.Equal(t, "new", read(t, filepath.Join(base, "target")))
		require.Equal(t, "old", read(t, filepath.Join(base, "old")))
		require.NoDirExists(t, filepath.Join(base, "new"))
	})

	t.Run("puts the directory back when the new one cannot take its place", func(t *testing.T) {
		base := t.TempDir()
		write(t, filepath.Join(base, "target"), "old")
		err := ReplaceDir(filepath.Join(base, "missing"), filepath.Join(base, "target"), filepath.Join(base, "old"))
		require.ErrorIs(t, err, os.ErrNotExist)
		require.Equal(t, "old", read(t, filepath.Join(base, "target")))
		require.NoDirExists(t, filepath.Join(base, "old"))
	})

	t.Run("leaves everything in place when the directory cannot be moved aside", func(t *testing.T) {
		base := t.TempDir()
		write(t, filepath.Join(base, "new"), "new")
		write(t, filepath.Join(base, "target"), "old")
		err := ReplaceDir(filepath.Join(base, "new"), filepath.Join(base, "target"), filepath.Join(base, "no-such-dir", "old"))
		require.Error(t, err)
		require.Equal(t, "old", read(t, filepath.Join(base, "target")))
		require.Equal(t, "new", read(t, filepath.Join(base, "new")))
	})
}
