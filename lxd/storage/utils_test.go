package storage

import (
	"context"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/canonical/lxd/lxd/db"
	"github.com/canonical/lxd/lxd/db/cluster"
	"github.com/canonical/lxd/lxd/instance/instancetype"
	"github.com/canonical/lxd/lxd/state"
	"github.com/canonical/lxd/shared/api"
)

func TestParseQemuImageInfo(t *testing.T) {
	tests := []struct {
		name    string
		out     string
		wantFmt string
		wantErr bool
	}{
		{"plain qcow2", `{"format": "qcow2", "virtual-size": 1024, "format-specific": {"type": "qcow2", "data": {"compat": "1.1"}}}`, "qcow2", false},
		{"backing file", `{"format": "qcow2", "virtual-size": 1024, "backing-filename": "/etc/shadow"}`, "", true},
		{"external data file", `{"format": "qcow2", "virtual-size": 1024, "format-specific": {"type": "qcow2", "data": {"data-file": "/dev/sda"}}}`, "", true},
		{"invalid JSON", `{`, "", true},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			format, size, err := parseQemuImageInfo(tt.out)
			if (err != nil) != tt.wantErr {
				t.Fatalf("parseQemuImageInfo() error = %v, wantErr %v", err, tt.wantErr)
			}

			if format != tt.wantFmt {
				t.Errorf("parseQemuImageInfo() format = %q, want %q", format, tt.wantFmt)
			}

			if !tt.wantErr && size != 1024 {
				t.Errorf("parseQemuImageInfo() size = %d, want 1024", size)
			}
		})
	}
}

// VolumeUsers reports the same users as the per volume lookups it replaces in volume lists.
func TestVolumeUsers(t *testing.T) {
	clusterDB, cleanupCluster := db.NewTestCluster(t)
	defer cleanupCluster()

	nodeDB, cleanupNode := db.NewTestNode(t)
	defer cleanupNode()

	s := &state.State{DB: &db.DB{Cluster: clusterDB, Node: nodeDB}}
	ctx := context.Background()

	disk := func(name string, config map[string]string) cluster.Device {
		return cluster.Device{Name: name, Type: cluster.TypeDisk, Config: config}
	}

	err := clusterDB.Transaction(ctx, func(ctx context.Context, tx *db.ClusterTx) error {
		instances := map[string]map[string]cluster.Device{
			"c1": {
				"root": disk("root", map[string]string{"pool": "p1", "path": "/"}),
				"data": disk("data", map[string]string{"pool": "p1", "source": "vol1", "path": "/data"}),
			},
			"c2": {
				"other": disk("other", map[string]string{"pool": "p2", "source": "vol1", "path": "/other"}),
				"data":  disk("data", map[string]string{"pool": "p1", "source": "vol2", "path": "/data"}),
			},
		}

		for name, devices := range instances {
			id, err := cluster.CreateInstance(ctx, tx.Tx(), cluster.Instance{Project: api.ProjectDefaultName, Name: name, Node: "none", Type: instancetype.Container, Architecture: 1})
			if err != nil {
				return err
			}

			err = cluster.CreateInstanceDevices(ctx, tx.Tx(), id, devices)
			if err != nil {
				return err
			}
		}

		id, err := cluster.CreateProfile(ctx, tx.Tx(), cluster.Profile{Project: api.ProjectDefaultName, Name: "prof"})
		if err != nil {
			return err
		}

		return cluster.CreateProfileDevices(ctx, tx.Tx(), id, map[string]cluster.Device{
			"shared": disk("shared", map[string]string{"pool": "p1", "source": "vol1", "path": "/shared"}),
		})
	})
	require.NoError(t, err)

	vol := &api.StorageVolume{Name: "vol1", Type: "custom"}

	users := NewVolumeUsers(s)

	var instanceNames []string
	err = users.InstancesUsing(ctx, "p1", api.ProjectDefaultName, vol, func(inst db.InstanceArgs, _ api.Project, usedByDevices []string) error {
		instanceNames = append(instanceNames, inst.Name)
		assert.Equal(t, []string{"data"}, usedByDevices)
		return nil
	})
	require.NoError(t, err)
	assert.Equal(t, []string{"c1"}, instanceNames)

	var profileNames []string
	err = users.ProfilesUsing(ctx, "p1", api.ProjectDefaultName, vol, func(_ int64, profile api.Profile, _ api.Project, usedByDevices []string) error {
		profileNames = append(profileNames, profile.Name)
		assert.Equal(t, []string{"shared"}, usedByDevices)
		return nil
	})
	require.NoError(t, err)
	assert.Equal(t, []string{"prof"}, profileNames)

	used, err := users.UsedByDaemon(ctx, "p1", "vol1")
	require.NoError(t, err)
	assert.False(t, used)
}
