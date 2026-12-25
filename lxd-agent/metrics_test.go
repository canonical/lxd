package main

import (
	"testing"

	"github.com/stretchr/testify/require"
)

func TestGetFilesystemMountpoints(t *testing.T) {
	tests := []struct {
		name     string
		mounts   string
		expected map[string]string
		wantErr  bool
	}{
		{
			name: "Root device also bind mounted",
			mounts: `/dev/sda1 / ext4 rw,relatime 0 0
/dev/sda13 /boot ext4 rw,relatime 0 0
/dev/sda1 /var/lib/containers/storage/overlay ext4 rw,relatime 0 0
`,
			expected: map[string]string{"/dev/sda1": "/", "/dev/sda13": "/boot"},
		},
		{
			name: "Root listed after another mount of the same device",
			mounts: `/dev/sda1 /sysroot ext4 rw,relatime 0 0
/dev/sda1 / ext4 rw,relatime 0 0
/dev/sda1 /mnt ext4 rw,relatime 0 0
`,
			expected: map[string]string{"/dev/sda1": "/"},
		},
		{
			name: "First mount used for non-root device",
			mounts: `/dev/sdb1 /srv ext4 rw,relatime 0 0
/dev/sdb1 /mnt ext4 rw,relatime 0 0
`,
			expected: map[string]string{"/dev/sdb1": "/srv"},
		},
		{
			name: "Excluded mounts skipped",
			mounts: `proc /proc proc rw 0 0
/dev/sdb1 /var/lib/docker/overlay2 ext4 rw,relatime 0 0
/dev/sdb1 /srv ext4 rw,relatime 0 0
overlay /merged overlay rw 0 0
`,
			expected: map[string]string{"/dev/sdb1": "/srv"},
		},
		{
			name:    "Invalid content",
			mounts:  "/dev/sda1 /\n",
			wantErr: true,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			mountpoints, err := getFilesystemMountpoints([]byte(tt.mounts))
			if tt.wantErr {
				require.Error(t, err)
				return
			}

			require.NoError(t, err)
			require.Equal(t, tt.expected, mountpoints)
		})
	}
}
