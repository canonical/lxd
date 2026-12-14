package drivers

import (
	"errors"
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/canonical/lxd/shared/logger"
)

func TestCustomVolumeTarTransformArg(t *testing.T) {
	assert.Equal(
		t,
		`--transform=s/^backup\/volume($|\/)/.\1/xS`,
		customVolumeTarTransformArg("backup/volume"),
	)

	// Snapshot names permitted by ValidVolumeName may contain regex metacharacters
	// (including unmatched '[', '.', '+', '$', '^', and ';').
	assert.Equal(
		t,
		`--transform=s/^backup\/volume-snapshots\/v1\.0\+\[test;\(a\)\$foo\^bar($|\/)/.\1/xS`,
		customVolumeTarTransformArg("backup/volume-snapshots/v1.0+[test;(a)$foo^bar"),
	)
}

func TestCleanFailedRefresh(t *testing.T) {
	recvErr := errors.New("Untrusted file tree contains device node")
	stepErr := errors.New("failed")

	tests := []struct {
		name          string
		hasRollback   bool
		rollbackErr   error
		removeErr     error
		deleteErr     error
		wantSteps     []string
		wantErrSuffix string
	}{
		{
			name:        "Rollback succeeds",
			hasRollback: true,
			wantSteps:   []string{"rollback"},
		},
		{
			name:        "Content is removed if rollback fails",
			hasRollback: true,
			rollbackErr: stepErr,
			wantSteps:   []string{"rollback", "remove"},
		},
		{
			name:      "Content is removed without a rollback",
			wantSteps: []string{"remove"},
		},
		{
			name:          "Volume is deleted if content cannot be removed",
			hasRollback:   true,
			rollbackErr:   stepErr,
			removeErr:     stepErr,
			wantSteps:     []string{"rollback", "remove", "delete"},
			wantErrSuffix: " (deleted received volume as its untrusted content could not be removed: failed)",
		},
		{
			name:          "Failure to delete the volume is reported",
			removeErr:     stepErr,
			deleteErr:     stepErr,
			wantSteps:     []string{"remove", "delete"},
			wantErrSuffix: " (failed removing untrusted content from received volume: failed; failed deleting received volume: failed)",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			var steps []string
			step := func(name string, err error) func() error {
				return func() error {
					steps = append(steps, name)
					return err
				}
			}

			var rollback func() error
			if tt.hasRollback {
				rollback = step("rollback", tt.rollbackErr)
			}

			err := cleanFailedRefresh(logger.Log, "vol", recvErr, rollback, step("remove", tt.removeErr), step("delete", tt.deleteErr))
			assert.ErrorIs(t, err, recvErr)
			assert.Equal(t, recvErr.Error()+tt.wantErrSuffix, err.Error())
			assert.Equal(t, tt.wantSteps, steps)
		})
	}
}

func TestSecurityScanVolume(t *testing.T) {
	tests := []struct {
		name        string
		volType     VolumeType
		contentType ContentType
		setup       func(t *testing.T, mountPath string)
		wantErr     string
	}{
		{
			name:        "Custom block volume with a regular disk image file",
			volType:     VolumeTypeCustom,
			contentType: ContentTypeBlock,
			setup: func(t *testing.T, mountPath string) {
				require.NoError(t, os.WriteFile(filepath.Join(mountPath, "root.img"), nil, 0600))
			},
		},
		{
			name:        "Custom block volume with a symlinked disk image file",
			volType:     VolumeTypeCustom,
			contentType: ContentTypeBlock,
			setup: func(t *testing.T, mountPath string) {
				require.NoError(t, os.Symlink("/etc/shadow", filepath.Join(mountPath, "root.img")))
			},
			wantErr: `Metadata file "root.img" is not a regular file`,
		},
		{
			name:        "Container volume with regular metadata",
			volType:     VolumeTypeContainer,
			contentType: ContentTypeFS,
			setup: func(t *testing.T, mountPath string) {
				require.NoError(t, os.Mkdir(filepath.Join(mountPath, "templates"), 0700))
				require.NoError(t, os.WriteFile(filepath.Join(mountPath, "templates", "hosts.tpl"), nil, 0600))
				require.NoError(t, os.Mkdir(filepath.Join(mountPath, "rootfs"), 0700))
				require.NoError(t, os.Symlink("/etc/shadow", filepath.Join(mountPath, "rootfs", "link")))
			},
		},
		{
			name:        "Container volume with a symlinked template",
			volType:     VolumeTypeContainer,
			contentType: ContentTypeFS,
			setup: func(t *testing.T, mountPath string) {
				require.NoError(t, os.Mkdir(filepath.Join(mountPath, "templates"), 0700))
				require.NoError(t, os.Symlink("/etc/shadow", filepath.Join(mountPath, "templates", "evil.tpl")))
			},
			wantErr: "Instance metadata contained disallowed entries: [templates/evil.tpl]",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			mountPath := t.TempDir()
			tt.setup(t, mountPath)

			d := &dir{}
			vol := NewVolume(d, "pool", tt.volType, tt.contentType, "vol", nil, nil)
			err := securityScanVolume(d, vol, mountPath)
			if tt.wantErr == "" {
				require.NoError(t, err)
				return
			}

			require.EqualError(t, err, tt.wantErr)

			// The scan must not remove anything, as it runs on read-only and not yet accepted content.
			entries, err := os.ReadDir(mountPath)
			require.NoError(t, err)
			require.NotEmpty(t, entries)
		})
	}
}
