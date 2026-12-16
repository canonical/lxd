package main

import (
	"io/fs"
	"net/http"
	"os"
	"path/filepath"
	"strconv"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/canonical/lxd/shared/api"
)

func TestInstanceDirNames(t *testing.T) {
	isFile := func(entry fs.DirEntry) bool { return !entry.IsDir() }

	t.Run("Sorted matching entries", func(t *testing.T) {
		dir := t.TempDir()
		for _, name := range []string{"c", "a", "b"} {
			require.NoError(t, os.WriteFile(filepath.Join(dir, name), nil, 0600))
		}

		require.NoError(t, os.Mkdir(filepath.Join(dir, "subdir"), 0700))

		root, err := os.OpenRoot(dir)
		require.NoError(t, err)
		defer func() { _ = root.Close() }()

		names, err := instanceDirNames(root, isFile)
		require.NoError(t, err)
		assert.Equal(t, []string{"a", "b", "c"}, names)
	})

	t.Run("Too many entries", func(t *testing.T) {
		dir := t.TempDir()
		for i := range instanceDirMaxEntries + 1 {
			require.NoError(t, os.WriteFile(filepath.Join(dir, strconv.Itoa(i)), nil, 0600))
		}

		root, err := os.OpenRoot(dir)
		require.NoError(t, err)
		defer func() { _ = root.Close() }()

		_, err = instanceDirNames(root, isFile)
		assert.True(t, api.StatusErrorCheck(err, http.StatusBadRequest))
	})
}
