package backup

import (
	"os"
	"path/filepath"
	"syscall"
	"testing"

	"github.com/stretchr/testify/require"
)

func TestParseConfigYamlFileRejectsNonRegularFiles(t *testing.T) {
	t.Run("symlink", func(t *testing.T) {
		dir := t.TempDir()
		require.NoError(t, os.WriteFile(filepath.Join(dir, "target.yaml"), []byte("version: 2\n"), 0600))
		require.NoError(t, os.Symlink("target.yaml", filepath.Join(dir, "backup.yaml")))

		root, err := os.OpenRoot(dir)
		require.NoError(t, err)

		defer func() { _ = root.Close() }()

		_, err = ParseConfigYamlFile(root)
		require.ErrorContains(t, err, "not a regular file")
	})

	t.Run("fifo", func(t *testing.T) {
		dir := t.TempDir()
		require.NoError(t, syscall.Mkfifo(filepath.Join(dir, "backup.yaml"), 0600))

		root, err := os.OpenRoot(dir)
		require.NoError(t, err)

		defer func() { _ = root.Close() }()

		_, err = ParseConfigYamlFile(root)
		require.ErrorContains(t, err, "not a regular file")
	})
}
