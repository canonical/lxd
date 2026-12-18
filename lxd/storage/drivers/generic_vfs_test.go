package drivers

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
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
