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

		_, err := ParseConfigYamlFile(filepath.Join(dir, "backup.yaml"))
		require.Error(t, err)
		require.Contains(t, err.Error(), "not a regular file")
	})

	t.Run("fifo", func(t *testing.T) {
		dir := t.TempDir()
		require.NoError(t, syscall.Mkfifo(filepath.Join(dir, "backup.yaml"), 0600))

		_, err := ParseConfigYamlFile(filepath.Join(dir, "backup.yaml"))
		require.Error(t, err)
		require.Contains(t, err.Error(), "not a regular file")
	})
}
