package storage

import (
	"context"
	"slices"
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

func TestVolumeUsers(t *testing.T) {
	clusterDB, cleanupCluster := db.NewTestCluster(t)
	defer cleanupCluster()

	nodeDB, cleanupNode := db.NewTestNode(t)
	defer cleanupNode()

	s := &state.State{DB: &db.DB{Cluster: clusterDB, Node: nodeDB}}
	ctx := context.Background()

	disk := func(config map[string]string) cluster.Device {
		return cluster.Device{Type: cluster.TypeDisk, Config: config}
	}

	err := clusterDB.Transaction(ctx, func(ctx context.Context, tx *db.ClusterTx) error {
		instances := map[string]map[string]cluster.Device{
			"c1": {
				"root": disk(map[string]string{"pool": "p1", "path": "/"}),
				"data": disk(map[string]string{"pool": "p1", "source": "vol1", "path": "/data"}),
				"snap": disk(map[string]string{"pool": "p1", "source": "vol1", "source.snapshot": "s1", "path": "/snap"}),
			},
			"c2": {
				"other": disk(map[string]string{"pool": "p2", "source": "vol1", "path": "/other"}),
				"data":  disk(map[string]string{"pool": "p1", "source": "vol2", "path": "/data"}),
			},
		}

		for name, devices := range instances {
			id, err := cluster.CreateInstance(ctx, tx.Tx(), cluster.Instance{Project: api.ProjectDefaultName, Name: name, Node: "none", Type: instancetype.Container, Architecture: 1})
			if err != nil {
				return err
			}

			for devName, dev := range devices {
				dev.Name = devName
				devices[devName] = dev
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

		return cluster.CreateProfileDevices(ctx, tx.Tx(), id, map[string]cluster.Device{"data": {Name: "data", Type: cluster.TypeDisk, Config: map[string]string{"pool": "p1", "source": "vol1", "path": "/data"}}})
	})
	require.NoError(t, err)

	tests := []struct {
		vol              api.StorageVolume
		wantInstances    []string
		wantProfileNames []string
	}{
		{vol: api.StorageVolume{Pool: "p1", Name: "vol1", Type: "custom"}, wantInstances: []string{"c1"}, wantProfileNames: []string{"prof"}},
		{vol: api.StorageVolume{Pool: "p1", Name: "vol1/s1", Type: "custom"}, wantInstances: []string{"c1"}},
		{vol: api.StorageVolume{Pool: "p1", Name: "vol2", Type: "custom"}, wantInstances: []string{"c2"}},
		{vol: api.StorageVolume{Pool: "p2", Name: "vol1", Type: "custom"}, wantInstances: []string{"c2"}},
		{vol: api.StorageVolume{Pool: "p1", Name: "vol3", Type: "custom"}},
		{vol: api.StorageVolume{Pool: "p1", Name: "c1", Type: "container"}, wantInstances: []string{"c1"}},
	}

	volumeUsers := NewVolumeUsers(s)

	for _, tt := range tests {
		t.Run(tt.vol.Pool+"/"+tt.vol.Name, func(t *testing.T) {
			type user struct {
				Name    string
				Devices []string
			}

			var want []user
			err := VolumeUsedByInstanceDevices(s, tt.vol.Pool, api.ProjectDefaultName, &tt.vol, false, func(inst db.InstanceArgs, _ api.Project, usedByDevices []string) error {
				want = append(want, user{Name: inst.Name, Devices: slices.Sorted(slices.Values(usedByDevices))})
				return nil
			})
			require.NoError(t, err)

			var got []user
			err = volumeUsers.InstancesUsing(ctx, api.ProjectDefaultName, &tt.vol, func(inst db.InstanceArgs, _ api.Project, usedByDevices []string) error {
				got = append(got, user{Name: inst.Name, Devices: slices.Sorted(slices.Values(usedByDevices))})
				return nil
			})
			require.NoError(t, err)
			assert.Equal(t, want, got)

			gotNames := make([]string, 0, len(got))
			for _, u := range got {
				gotNames = append(gotNames, u.Name)
			}

			assert.ElementsMatch(t, tt.wantInstances, gotNames)

			want = nil
			err = VolumeUsedByProfileDevices(s, tt.vol.Pool, api.ProjectDefaultName, &tt.vol, func(_ int64, profile api.Profile, _ api.Project, usedByDevices []string) error {
				want = append(want, user{Name: profile.Name, Devices: slices.Sorted(slices.Values(usedByDevices))})
				return nil
			})
			require.NoError(t, err)

			got = nil
			gotNames = nil
			err = volumeUsers.ProfilesUsing(ctx, api.ProjectDefaultName, &tt.vol, func(_ int64, profile api.Profile, _ api.Project, usedByDevices []string) error {
				got = append(got, user{Name: profile.Name, Devices: slices.Sorted(slices.Values(usedByDevices))})
				gotNames = append(gotNames, profile.Name)
				return nil
			})
			require.NoError(t, err)
			assert.Equal(t, want, got)
			assert.Equal(t, tt.wantProfileNames, gotNames)
		})
	}
}
