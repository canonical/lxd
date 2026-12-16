package instance

import (
	"os"
	"path/filepath"
	"syscall"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/canonical/lxd/shared/idmap"
)

// TestRestrictContainerHostDir checks the mode and the group of a restricted container host dir.
// Changing ownership needs root, for example in a user namespace with `unshare --map-auto --map-root-user`.
func TestRestrictContainerHostDir(t *testing.T) {
	if os.Geteuid() != 0 {
		t.Skip("Needs root to change the ownership of the directory")
	}

	tests := []struct {
		name    string
		idmap   *idmap.IdmapSet
		wantGID uint32
	}{
		{
			name:    "Privileged container without an ID map",
			idmap:   nil,
			wantGID: 0,
		},
		{
			name:    "Container map that does not map root",
			idmap:   &idmap.IdmapSet{Idmap: []idmap.IdmapEntry{{Isuid: true, Isgid: true, Hostid: 1000000, Nsid: 1, Maprange: 65535}}},
			wantGID: 0,
		},
		{
			name:    "Container map with root mapped to host root",
			idmap:   &idmap.IdmapSet{Idmap: []idmap.IdmapEntry{{Isuid: true, Isgid: true, Hostid: 0, Nsid: 0, Maprange: 1}}},
			wantGID: 0,
		},
		{
			name: "Unprivileged container map",
			idmap: &idmap.IdmapSet{Idmap: []idmap.IdmapEntry{
				{Isuid: true, Hostid: 1000, Nsid: 0, Maprange: 1000},
				{Isgid: true, Hostid: 2000, Nsid: 0, Maprange: 1000},
			}},
			wantGID: 2000,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			dirPath := filepath.Join(t.TempDir(), "devices")

			// An existing directory with the old mode must also be restricted.
			require.NoError(t, os.Mkdir(dirPath, 0o711))
			require.NoError(t, os.Chmod(dirPath, 0o711))

			require.NoError(t, RestrictContainerHostDir(dirPath, tt.idmap))

			fi, err := os.Stat(dirPath)
			require.NoError(t, err)
			assert.Equal(t, os.FileMode(0o710), fi.Mode().Perm())

			st, ok := fi.Sys().(*syscall.Stat_t)
			require.True(t, ok)
			assert.Equal(t, uint32(0), st.Uid)
			assert.Equal(t, tt.wantGID, st.Gid)
		})
	}
}

// TestCreateContainerHostDir checks that a missing directory is created restricted and that an existing one is left alone.
func TestCreateContainerHostDir(t *testing.T) {
	t.Run("leaves an existing directory alone", func(t *testing.T) {
		dirPath := filepath.Join(t.TempDir(), "devices")
		require.NoError(t, os.Mkdir(dirPath, 0o711))
		require.NoError(t, os.Chmod(dirPath, 0o711))

		require.NoError(t, CreateContainerHostDir(dirPath, nil))

		fi, err := os.Stat(dirPath)
		require.NoError(t, err)
		assert.Equal(t, os.FileMode(0o711), fi.Mode().Perm())
	})

	t.Run("creates a missing directory restricted to container root", func(t *testing.T) {
		if os.Geteuid() != 0 {
			t.Skip("Needs root to change the ownership of the directory")
		}

		dirPath := filepath.Join(t.TempDir(), "devices")
		set := &idmap.IdmapSet{Idmap: []idmap.IdmapEntry{
			{Isuid: true, Hostid: 1000, Nsid: 0, Maprange: 1000},
			{Isgid: true, Hostid: 2000, Nsid: 0, Maprange: 1000},
		}}

		require.NoError(t, CreateContainerHostDir(dirPath, set))

		fi, err := os.Stat(dirPath)
		require.NoError(t, err)
		assert.Equal(t, os.FileMode(0o710), fi.Mode().Perm())

		st, ok := fi.Sys().(*syscall.Stat_t)
		require.True(t, ok)
		assert.Equal(t, uint32(0), st.Uid)
		assert.Equal(t, uint32(2000), st.Gid)
	})
}
