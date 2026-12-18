package drivers

import (
	"testing"

	"github.com/stretchr/testify/assert"

	"github.com/canonical/lxd/lxd/operations"
)

// Test GetVolumeMountPath
func TestGetVolumeMountPath(t *testing.T) {
	poolName := "testpool"

	// Test custom volume.
	path := GetVolumeMountPath(poolName, VolumeTypeCustom, "testvol")
	expected := GetPoolMountPath(poolName) + "/custom/testvol"
	assert.Equal(t, expected, path)

	// Test custom volume snapshot.
	path = GetVolumeMountPath(poolName, VolumeTypeCustom, "testvol/snap1")
	expected = GetPoolMountPath(poolName) + "/custom-snapshots/testvol/snap1"
	assert.Equal(t, expected, path)

	// Test image volume.
	path = GetVolumeMountPath(poolName, VolumeTypeImage, "fingerprint")
	expected = GetPoolMountPath(poolName) + "/images/fingerprint"
	assert.Equal(t, expected, path)

	// Test container volume.
	path = GetVolumeMountPath(poolName, VolumeTypeContainer, "testvol")
	expected = GetPoolMountPath(poolName) + "/containers/testvol"
	assert.Equal(t, expected, path)

	// Test virtual-machine volume.
	path = GetVolumeMountPath(poolName, VolumeTypeVM, "testvol")
	expected = GetPoolMountPath(poolName) + "/virtual-machines/testvol"
	assert.Equal(t, expected, path)
}

// volumeExistenceDriver is a Driver that records volume existence and deletion in memory.
type volumeExistenceDriver struct {
	Driver

	exists  bool
	deleted []string
}

// HasVolume reports whether the volume exists.
func (d *volumeExistenceDriver) HasVolume(vol Volume) bool {
	return d.exists
}

// DeleteVolume records the deletion of the volume.
func (d *volumeExistenceDriver) DeleteVolume(vol Volume, op *operations.Operation) error {
	d.deleted = append(d.deleted, vol.name)
	d.exists = false

	return nil
}

func TestRevertNewVolume(t *testing.T) {
	tests := []struct {
		name        string
		existed     bool
		wantDeleted []string
	}{
		{
			name:        "Volume created by the receive is deleted",
			existed:     false,
			wantDeleted: []string{"vol"},
		},
		{
			name:    "Volume that existed before the receive is kept",
			existed: true,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			d := &volumeExistenceDriver{exists: tt.existed}
			vol := NewVolume(d, "pool", VolumeTypeCustom, ContentTypeFS, "vol", nil, nil)

			revertFunc := revertNewVolume(d, vol, nil)

			// The receive creates the volume or writes into the existing one.
			d.exists = true

			revertFunc()
			assert.Equal(t, tt.wantDeleted, d.deleted)
			assert.Equal(t, tt.wantDeleted == nil, d.exists)
		})
	}
}
