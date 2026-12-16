package drivers

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"google.golang.org/protobuf/proto"

	backupConfig "github.com/canonical/lxd/lxd/backup/config"
	"github.com/canonical/lxd/lxd/db"
	dbCluster "github.com/canonical/lxd/lxd/db/cluster"
	deviceConfig "github.com/canonical/lxd/lxd/device/config"
	"github.com/canonical/lxd/lxd/migration"
	"github.com/canonical/lxd/lxd/state"
	"github.com/canonical/lxd/shared/api"
	"github.com/canonical/lxd/shared/revert"
)

func TestDeviceVolatile(t *testing.T) {
	d := &common{
		localConfig: map[string]string{
			"volatile.eth0.hwaddr":           "00:16:3e:00:00:01",
			"volatile.eth0.last_state.mtu":   "1500",
			"volatile.eth0.100.hwaddr":       "00:16:3e:00:00:02",
			"volatile.eth0.100.host_name":    "veth100",
			"volatile.eth0.removed.hwaddr":   "00:16:3e:00:00:03",
			"volatile.eth1.hwaddr":           "00:16:3e:00:00:04",
			"volatile.base_image":            "abc",
			"volatile.eth0.100.last_state.x": "y",
		},
		localDevices: deviceConfig.Devices{
			"eth0": {"type": "nic"},
		},
		expandedDevices: deviceConfig.Devices{
			"eth0":     {"type": "nic"},
			"eth0.100": {"type": "nic"},
			"eth1":     {"type": "nic"},
		},
	}

	// Keys of a device that no longer exists are still attributed to the shorter device name.
	assert.Equal(t, map[string]string{
		"hwaddr":         "00:16:3e:00:00:01",
		"last_state.mtu": "1500",
		"removed.hwaddr": "00:16:3e:00:00:03",
	}, d.deviceVolatile("eth0"))

	assert.Equal(t, map[string]string{
		"hwaddr":       "00:16:3e:00:00:02",
		"host_name":    "veth100",
		"last_state.x": "y",
	}, d.deviceVolatile("eth0.100"))

	assert.Equal(t, map[string]string{"hwaddr": "00:16:3e:00:00:04"}, d.deviceVolatile("eth1"))
	assert.Empty(t, d.deviceVolatile("eth2"))
}

// sourceConn plays a migration source that sends the given frames. Each frame ends with io.EOF, as the
// migration websocket wrapper ends a message. Writing fails, so a receive stops at its response to the offer,
// after the project check and before any volume or record is created.
type sourceConn struct {
	frames [][]byte
	frame  *bytes.Reader
}

func (c *sourceConn) Read(p []byte) (int, error) {
	if c.frame == nil {
		if len(c.frames) == 0 {
			return 0, io.EOF
		}

		c.frame = bytes.NewReader(c.frames[0])
		c.frames = c.frames[1:]
	}

	n, err := c.frame.Read(p)
	if errors.Is(err, io.EOF) {
		c.frame = nil
	}

	return n, err
}

func (c *sourceConn) Write(p []byte) (int, error) {
	return 0, errors.New("Response not accepted")
}

func (c *sourceConn) Close() error {
	return nil
}

func TestMigrateReceiveCustomVolumesSnapshotRestriction(t *testing.T) {
	s, cleanup := state.NewTestState(t)
	defer cleanup()

	// The mock pool backend has no volume records to look up, so the pool is loaded from its record.
	s.OS.MockMode = false

	err := s.DB.Cluster.Transaction(context.Background(), func(ctx context.Context, tx *db.ClusterTx) error {
		_, err := tx.CreateStoragePool(ctx, "pool1", "", "dir", map[string]string{"source": t.TempDir()})
		return err
	})
	require.NoError(t, err)

	inst := &lxc{common: common{
		state: s,
		name:  "c1",
		project: api.Project{
			Name:   api.ProjectDefaultName,
			Config: map[string]string{"restricted": "true", "restricted.snapshots": "block"},
		},
	}}

	snap := migration.VolumeSnapshotToProtobuf(&api.StorageVolumeSnapshot{Name: "snap0"})

	tests := []struct {
		name          string
		snapshots     []*migration.Snapshot
		snapshotNames []string
		wantErr       string
	}{
		{
			name:          "Snapshots with names",
			snapshots:     []*migration.Snapshot{snap},
			snapshotNames: []string{snap.GetName()},
			wantErr:       "does not allow for snapshot creation",
		},
		{
			// The legacy offer lists the names only, and the records are created from the names.
			name:          "Names only",
			snapshotNames: []string{snap.GetName()},
			wantErr:       "does not allow for snapshot creation",
		},
		{
			name:    "No snapshots",
			wantErr: "Failed sending migration response",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			indexHeader, err := json.Marshal(migration.Info{Config: &backupConfig.Config{
				Volumes: []*backupConfig.Volume{{
					StorageVolume: api.StorageVolume{Name: "vol1", Pool: "pool1", Type: "custom", ContentType: "filesystem"},
				}},
			}})
			require.NoError(t, err)

			offer := migration.TypesToHeader(migration.Type{FSType: migration.MigrationFSType_RSYNC, Features: []string{"xattrs", "delete", "compress", "bidirectional"}})
			offer.Snapshots = tt.snapshots
			offer.SnapshotNames = tt.snapshotNames

			offerFrame, err := proto.Marshal(offer)
			require.NoError(t, err)

			conn := &sourceConn{frames: [][]byte{indexHeader, offerFrame}}
			attachedVolumes := map[string]struct{}{"pool1/vol1": {}}

			err = inst.migrateReceiveCustomVolumes(context.Background(), inst, conn, migration.IndexHeaderVersionCustomVolumes, true, attachedVolumes, revert.New(), nil)
			require.ErrorContains(t, err, tt.wantErr)
		})
	}
}

func TestVolumeSnapshotsOfAttachedVolumes(t *testing.T) {
	volume := func(projectName string, poolName string, name string) *db.StorageVolume {
		return &db.StorageVolume{StorageVolume: api.StorageVolume{Project: projectName, Pool: poolName, Name: name}}
	}

	attachedVolumes := map[string]db.StorageVolume{
		"data": *volume(api.ProjectDefaultName, "pool1", "vol1"),
		"iso":  {StorageVolume: api.StorageVolume{Project: api.ProjectDefaultName, Pool: "pool1", Name: "iso1", ContentType: dbCluster.StoragePoolVolumeContentTypeNameISO}},
	}

	tests := []struct {
		name         string
		volSnapshot  *db.StorageVolume
		wantAttached bool
	}{
		{
			name:         "Snapshot of an attached volume",
			volSnapshot:  volume(api.ProjectDefaultName, "pool1", "vol1/snap0"),
			wantAttached: true,
		},
		{
			name:        "Snapshot of another volume",
			volSnapshot: volume(api.ProjectDefaultName, "pool1", "vol2/snap0"),
		},
		{
			name:        "Snapshot of a volume with the same name in another pool",
			volSnapshot: volume(api.ProjectDefaultName, "pool2", "vol1/snap0"),
		},
		{
			name:        "Snapshot of a volume with the same name in another project",
			volSnapshot: volume("p1", "pool1", "vol1/snap0"),
		},
		{
			name:        "Attached volume itself",
			volSnapshot: volume(api.ProjectDefaultName, "pool1", "vol1"),
		},
		{
			name:        "Snapshot of an attached ISO volume",
			volSnapshot: volume(api.ProjectDefaultName, "pool1", "iso1/snap0"),
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			attached, others := volumeSnapshotsOfAttachedVolumes([]*db.StorageVolume{tt.volSnapshot}, attachedVolumes)
			if tt.wantAttached {
				assert.Equal(t, []*db.StorageVolume{tt.volSnapshot}, attached)
				assert.Empty(t, others)
			} else {
				assert.Empty(t, attached)
				assert.Equal(t, []*db.StorageVolume{tt.volSnapshot}, others)
			}
		})
	}
}

func TestInstanceOwnConfigChanged(t *testing.T) {
	config := map[string]string{"limits.cpu": "1", "volatile.eth0.hwaddr": "00:16:3e:00:00:01"}
	devices := deviceConfig.Devices{"eth0": deviceConfig.Device{"type": "nic", "network": "lxdbr0"}}
	profiles := []api.Profile{{Name: "default"}}

	tests := []struct {
		name        string
		newConfig   map[string]string
		newDevices  deviceConfig.Devices
		newProfiles []api.Profile
		changed     bool
	}{
		{
			name:        "Only volatile keys changed",
			newConfig:   map[string]string{"limits.cpu": "1", "volatile.eth0.hwaddr": "00:16:3e:00:00:02", "volatile.uuid": "x"},
			newDevices:  devices,
			newProfiles: profiles,
			changed:     false,
		},
		{
			name:        "Config key changed",
			newConfig:   map[string]string{"limits.cpu": "2", "volatile.eth0.hwaddr": "00:16:3e:00:00:01"},
			newDevices:  devices,
			newProfiles: profiles,
			changed:     true,
		},
		{
			name:        "Device changed",
			newConfig:   config,
			newDevices:  deviceConfig.Devices{"eth0": deviceConfig.Device{"type": "nic", "network": "other"}},
			newProfiles: profiles,
			changed:     true,
		},
		{
			name:        "Profile list changed",
			newConfig:   config,
			newDevices:  devices,
			newProfiles: []api.Profile{{Name: "default"}, {Name: "extra"}},
			changed:     true,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			assert.Equal(t, tt.changed, instanceOwnConfigChanged(config, tt.newConfig, devices, tt.newDevices, profiles, tt.newProfiles))
		})
	}
}
