package main

import (
	"fmt"
	"os"
	"testing"

	"github.com/stretchr/testify/suite"

	"github.com/canonical/lxd/lxd/db"
	deviceConfig "github.com/canonical/lxd/lxd/device/config"
	"github.com/canonical/lxd/lxd/instance"
	instanceDrivers "github.com/canonical/lxd/lxd/instance/drivers"
	"github.com/canonical/lxd/lxd/instance/instancetype"
	"github.com/canonical/lxd/lxd/revert"
	driver "github.com/canonical/lxd/lxd/storage"
	"github.com/canonical/lxd/shared"
	"github.com/canonical/lxd/shared/api"
	"github.com/canonical/lxd/shared/idmap"
)

type containerTestSuite struct {
	lxdTestSuite
}

func (suite *containerTestSuite) TestContainer_ProfilesDefault() {
	args := db.InstanceArgs{
		Type:      instancetype.Container,
		Ephemeral: false,
		Name:      "testFoo",
	}

	c, op, err := instance.CreateInternal(suite.d.State(), args, true, nil, revert.New())
	suite.Req.Nil(err)
	op.Done(nil)
	defer c.Delete(true)

	profiles := c.Profiles()
	suite.Len(
		profiles,
		1,
		"No default profile created on instanceCreateInternal.")

	suite.Equal(
		"default",
		profiles[0],
		"First profile should be the default profile.")
}

func (suite *containerTestSuite) TestContainer_ProfilesMulti() {
	// Create an unprivileged profile
	err := suite.d.cluster.Transaction(func(tx *db.ClusterTx) error {
		profile := db.Profile{
			Name:        "unprivileged",
			Description: "unprivileged",
			Config:      map[string]string{"security.privileged": "true"},
			Project:     "default",
		}
		_, err := tx.CreateProfile(profile)
		return err
	})

	suite.Req.Nil(err, "Failed to create the unprivileged profile.")
	defer func() {
		suite.d.cluster.Transaction(func(tx *db.ClusterTx) error {
			return tx.DeleteProfile("default", "unprivileged")
		})
	}()

	args := db.InstanceArgs{
		Type:      instancetype.Container,
		Ephemeral: false,
		Profiles:  []string{"default", "unprivileged"},
		Name:      "testFoo",
	}

	c, op, err := instance.CreateInternal(suite.d.State(), args, true, nil, revert.New())
	suite.Req.Nil(err)
	op.Done(nil)
	defer c.Delete(true)

	profiles := c.Profiles()
	suite.Len(
		profiles,
		2,
		"Didn't get both profiles in instanceCreateInternal.")

	suite.True(
		c.IsPrivileged(),
		"The container is not privileged (didn't apply the unprivileged profile?).")
}

func (suite *containerTestSuite) TestContainer_ProfilesOverwriteDefaultNic() {
	args := db.InstanceArgs{
		Type:      instancetype.Container,
		Ephemeral: false,
		Config:    map[string]string{"security.privileged": "true"},
		Devices: deviceConfig.Devices{
			"eth0": deviceConfig.Device{
				"type":    "nic",
				"nictype": "bridged",
				"parent":  "unknownbr0"}},
		Name: "testFoo",
	}

	_, err := suite.d.State().Cluster.CreateNetwork("unknownbr0", "", db.NetworkTypeBridge, nil)
	suite.Req.Nil(err)

	c, op, err := instance.CreateInternal(suite.d.State(), args, true, nil, revert.New())
	suite.Req.Nil(err)
	op.Done(nil)
	suite.True(c.IsPrivileged(), "This container should be privileged.")

	out, _, err := c.Render()
	suite.Req.Nil(err)

	state := out.(*api.Instance)
	defer c.Delete(true)

	suite.Equal(
		"unknownbr0",
		state.Devices["eth0"]["parent"],
		"Container config doesn't overwrite profile config.")
}

func (suite *containerTestSuite) TestContainer_LoadFromDB() {
	args := db.InstanceArgs{
		Type:      instancetype.Container,
		Ephemeral: false,
		Config:    map[string]string{"security.privileged": "true"},
		Devices: deviceConfig.Devices{
			"eth0": deviceConfig.Device{
				"type":    "nic",
				"nictype": "bridged",
				"parent":  "unknownbr0"}},
		Name: "testFoo",
	}
	state := suite.d.State()

	_, err := state.Cluster.CreateNetwork("unknownbr0", "", db.NetworkTypeBridge, nil)
	suite.Req.Nil(err)

	// Create the container
	c, op, err := instance.CreateInternal(state, args, true, nil, revert.New())
	suite.Req.Nil(err)
	op.Done(nil)
	defer c.Delete(true)

	// Load the container and trigger initLXC()
	c2, err := instance.LoadByProjectAndName(state, "default", "testFoo")
	c2.IsRunning()
	suite.Req.Nil(err)

	// This causes the mock storage pool to be loaded internally, allowing it to match the created container.
	err = c2.UpdateBackupFile()
	suite.Req.Nil(err)

	instanceDrivers.PrepareEqualTest(c, c2)
	suite.Exactly(
		c,
		c2,
		"The loaded container isn't excactly the same as the created one.")
}

func (suite *containerTestSuite) TestContainer_Path_Regular() {
	// Regular
	args := db.InstanceArgs{
		Type:      instancetype.Container,
		Ephemeral: false,
		Name:      "testFoo",
	}

	c, op, err := instance.CreateInternal(suite.d.State(), args, true, nil, revert.New())
	suite.Req.Nil(err)
	op.Done(nil)
	defer c.Delete(true)

	suite.Req.False(c.IsSnapshot(), "Shouldn't be a snapshot.")
	suite.Req.Equal(shared.VarPath("containers", "testFoo"), c.Path())
	suite.Req.Equal(shared.VarPath("containers", "testFoo2"), driver.InstancePath(instancetype.Container, "default", "testFoo2", false))
}

func (suite *containerTestSuite) TestContainer_LogPath() {
	args := db.InstanceArgs{
		Type:      instancetype.Container,
		Ephemeral: false,
		Name:      "testFoo",
	}

	c, op, err := instance.CreateInternal(suite.d.State(), args, true, nil, revert.New())
	suite.Req.Nil(err)
	op.Done(nil)
	defer c.Delete(true)

	suite.Req.Equal(shared.VarPath("logs", "testFoo"), c.LogPath())
}

func (suite *containerTestSuite) TestContainer_IsPrivileged_Privileged() {
	args := db.InstanceArgs{
		Type:      instancetype.Container,
		Ephemeral: false,
		Config:    map[string]string{"security.privileged": "true"},
		Name:      "testFoo",
	}

	c, op, err := instance.CreateInternal(suite.d.State(), args, true, nil, revert.New())
	suite.Req.Nil(err)
	op.Done(nil)
	suite.Req.True(c.IsPrivileged(), "This container should be privileged.")
	suite.Req.Nil(c.Delete(true), "Failed to delete the container.")
}

func (suite *containerTestSuite) TestContainer_AddRoutedNicValidation() {
	eth0 := deviceConfig.Device{"name": "eth0", "type": "nic", "ipv4.gateway": "none",
		"ipv6.gateway": "none", "nictype": "routed", "parent": "unknownbr0"}
	eth1 := deviceConfig.Device{"name": "eth1", "type": "nic", "ipv4.gateway": "none",
		"ipv6.gateway": "none", "nictype": "routed", "parent": "unknownbr0"}
	eth2 := deviceConfig.Device{"name": "eth2", "type": "nic", "nictype": "bridged", "parent": "unknownbr0"}

	args := db.InstanceArgs{
		Type:     instancetype.Container,
		Profiles: []string{"default"},
		Devices: deviceConfig.Devices{
			"eth0": eth0,
		},
		Name: "testFoo",
	}

	c, op, err := instance.CreateInternal(suite.d.State(), args, true, nil, revert.New())
	suite.Req.NoError(err)
	op.Done(nil)
	err = c.Update(db.InstanceArgs{
		Type:     instancetype.Container,
		Profiles: []string{"default"},
		Devices: deviceConfig.Devices{
			"eth0": eth0,
			"eth1": eth1,
		},
		Name: "testFoo",
	}, true)
	suite.Req.NoError(err, fmt.Errorf("Adding multiple routed with gateway mode ['none'] should succeed. "))

	eth0["ipv6.gateway"] = "auto"
	eth1["ipv6.gateway"] = ""
	err = c.Update(db.InstanceArgs{
		Type:     instancetype.Container,
		Profiles: []string{"default"},
		Devices: deviceConfig.Devices{
			"eth0": eth0,
			"eth1": eth1,
		},
		Name: "testFoo",
	}, true)
	suite.Req.Error(err,
		fmt.Errorf("Adding multiple routed nic devices with any gateway mmode ['auto',''] should throw error. "))

	err = c.Update(db.InstanceArgs{
		Type:     instancetype.Container,
		Profiles: []string{"default"},
		Devices: deviceConfig.Devices{
			"eth0": eth0,
			"eth2": eth2,
		},
		Name: "testFoo",
	}, true)
	suite.Req.NoError(err,
		fmt.Errorf("Adding multiple nic devices with unicque nictype ['routed'] should throw error. "))
}

func (suite *containerTestSuite) TestContainer_IsPrivileged_Unprivileged() {
	args := db.InstanceArgs{
		Type:      instancetype.Container,
		Ephemeral: false,
		Config:    map[string]string{"security.privileged": "false"},
		Name:      "testFoo",
	}

	c, op, err := instance.CreateInternal(suite.d.State(), args, true, nil, revert.New())
	suite.Req.Nil(err)
	op.Done(nil)
	suite.Req.False(c.IsPrivileged(), "This container should be unprivileged.")
	suite.Req.Nil(c.Delete(true), "Failed to delete the container.")
}

func (suite *containerTestSuite) TestContainer_Rename() {
	args := db.InstanceArgs{
		Type:      instancetype.Container,
		Ephemeral: false,
		Name:      "testFoo",
	}

	c, op, err := instance.CreateInternal(suite.d.State(), args, true, nil, revert.New())
	suite.Req.Nil(err)
	op.Done(nil)
	defer c.Delete(true)

	suite.Req.Nil(c.Rename("testFoo2", true), "Failed to rename the container.")
	suite.Req.Equal(shared.VarPath("containers", "testFoo2"), c.Path())
}

func (suite *containerTestSuite) TestContainer_findIdmap_isolated() {
	c1, op, err := instance.CreateInternal(suite.d.State(), db.InstanceArgs{
		Type: instancetype.Container,
		Name: "isol-1",
		Config: map[string]string{
			"security.idmap.isolated": "true",
		},
	}, true, nil, revert.New())
	suite.Req.Nil(err)
	op.Done(nil)
	defer c1.Delete(true)

	c2, op, err := instance.CreateInternal(suite.d.State(), db.InstanceArgs{
		Type: instancetype.Container,
		Name: "isol-2",
		Config: map[string]string{
			"security.idmap.isolated": "true",
		},
	}, true, nil, revert.New())
	suite.Req.Nil(err)
	op.Done(nil)
	defer c2.Delete(true)

	map1, err := c1.(instance.Container).NextIdmap()
	suite.Req.Nil(err)
	map2, err := c2.(instance.Container).NextIdmap()
	suite.Req.Nil(err)

	host := suite.d.os.IdmapSet.Idmap[0]

	for i := 0; i < 2; i++ {
		suite.Req.Equal(host.Hostid+65536, map1.Idmap[i].Hostid, "hostids don't match %d", i)
		suite.Req.Equal(int64(0), map1.Idmap[i].Nsid, "nsid nonzero")
		suite.Req.Equal(int64(65536), map1.Idmap[i].Maprange, "incorrect maprange")
	}

	for i := 0; i < 2; i++ {
		suite.Req.Equal(host.Hostid+65536*2, map2.Idmap[i].Hostid, "hostids don't match")
		suite.Req.Equal(int64(0), map2.Idmap[i].Nsid, "nsid nonzero")
		suite.Req.Equal(int64(65536), map2.Idmap[i].Maprange, "incorrect maprange")
	}
}

func (suite *containerTestSuite) TestContainer_findIdmap_sameNameOtherProject() {
	err := suite.d.cluster.Transaction(func(tx *db.ClusterTx) error {
		project := db.Project{}
		project.Name = "p2"
		project.Config = map[string]string{"features.profiles": "false"}
		_, err := tx.CreateProject(project)
		return err
	})
	suite.Req.NoError(err)

	c1, op, err := instance.CreateInternal(suite.d.State(), db.InstanceArgs{
		Type:    instancetype.Container,
		Project: "default",
		Name:    "isol",
		Config: map[string]string{
			"security.idmap.isolated": "true",
		},
	}, true, nil, revert.New())
	suite.Req.NoError(err)
	op.Done(nil)
	defer func() { _ = c1.Delete(true) }()

	c2, op, err := instance.CreateInternal(suite.d.State(), db.InstanceArgs{
		Type:    instancetype.Container,
		Project: "p2",
		Name:    "isol",
		Config: map[string]string{
			"security.idmap.isolated": "true",
		},
	}, true, nil, revert.New())
	suite.Req.NoError(err)
	op.Done(nil)
	defer func() { _ = c2.Delete(true) }()

	map1, err := c1.(instance.Container).NextIdmap()
	suite.Req.NoError(err)
	map2, err := c2.(instance.Container).NextIdmap()
	suite.Req.NoError(err)

	host := suite.d.os.IdmapSet.Idmap[0]
	suite.Req.Equal(host.Hostid+65536, map1.Idmap[0].Hostid)
	suite.Req.Equal(host.Hostid+65536*2, map2.Idmap[0].Hostid, "same-named container in another project got an overlapping range")
}

// TestContainer_patchRestrictInstanceDevicesAccess checks that the upgrade patch restricts the directories of an existing container.
// Changing ownership needs root, for example in a user namespace with `unshare --map-auto --map-root-user`.
func (suite *containerTestSuite) TestContainer_patchRestrictInstanceDevicesAccess() {
	if os.Geteuid() != 0 {
		suite.T().Skip("Needs root to change the ownership of the directories")
	}

	c, op, err := instance.CreateInternal(suite.d.State(), db.InstanceArgs{
		Type: instancetype.Container,
		Name: "patched",
	}, true, nil, revert.New())
	suite.Req.NoError(err)
	op.Done(nil)
	defer func() { _ = c.Delete(true) }()

	ct, ok := c.(instance.Container)
	suite.Req.True(ok)

	// Directories left by a container started before the upgrade.
	dirPaths := []string{ct.DevicesPath(), ct.ShmountsPath()}
	for _, dirPath := range dirPaths {
		dirPath := dirPath
		suite.Req.NoError(os.MkdirAll(dirPath, 0o711))
		suite.Req.NoError(os.Chmod(dirPath, 0o711))
		defer func() { _ = os.RemoveAll(dirPath) }()
	}

	// A second run, as after an interrupted upgrade, gives the same result.
	for i := 0; i < 2; i++ {
		suite.Req.NoError(patchRestrictInstanceDevicesAccess("instance_restrict_devices_access", suite.d))

		for _, dirPath := range dirPaths {
			fi, err := os.Stat(dirPath)
			suite.Req.NoError(err)
			suite.Req.Equal(os.FileMode(0o710), fi.Mode().Perm(), dirPath)
		}
	}
}

func (suite *containerTestSuite) TestContainer_findIdmap_mixed() {
	c1, op, err := instance.CreateInternal(suite.d.State(), db.InstanceArgs{
		Type: instancetype.Container,
		Name: "isol-1",
		Config: map[string]string{
			"security.idmap.isolated": "false",
		},
	}, true, nil, revert.New())
	suite.Req.Nil(err)
	op.Done(nil)
	defer c1.Delete(true)

	c2, op, err := instance.CreateInternal(suite.d.State(), db.InstanceArgs{
		Type: instancetype.Container,
		Name: "isol-2",
		Config: map[string]string{
			"security.idmap.isolated": "true",
		},
	}, true, nil, revert.New())
	suite.Req.Nil(err)
	op.Done(nil)
	defer c2.Delete(true)

	map1, err := c1.(instance.Container).NextIdmap()
	suite.Req.Nil(err)
	map2, err := c2.(instance.Container).NextIdmap()
	suite.Req.Nil(err)

	host := suite.d.os.IdmapSet.Idmap[0]

	for i := 0; i < 2; i++ {
		suite.Req.Equal(host.Hostid, map1.Idmap[i].Hostid, "hostids don't match %d", i)
		suite.Req.Equal(int64(0), map1.Idmap[i].Nsid, "nsid nonzero")
		suite.Req.Equal(host.Maprange, map1.Idmap[i].Maprange, "incorrect maprange")
	}

	for i := 0; i < 2; i++ {
		suite.Req.Equal(host.Hostid+65536, map2.Idmap[i].Hostid, "hostids don't match")
		suite.Req.Equal(int64(0), map2.Idmap[i].Nsid, "nsid nonzero")
		suite.Req.Equal(int64(65536), map2.Idmap[i].Maprange, "incorrect maprange")
	}
}

func (suite *containerTestSuite) TestContainer_findIdmap_profile() {
	c1, op, err := instance.CreateInternal(suite.d.State(), db.InstanceArgs{
		Type: instancetype.Container,
		Name: "isol-1",
	}, true, nil, revert.New())
	suite.Req.NoError(err)
	op.Done(nil)
	defer func() { _ = c1.Delete(true) }()

	// Mark as isolated without allocating, as a profile change does before its instances are updated.
	err = suite.d.cluster.Transaction(func(tx *db.ClusterTx) error {
		return tx.UpdateInstanceConfig(c1.ID(), map[string]string{"security.idmap.isolated": "true"})
	})
	suite.Req.NoError(err)

	c2, op, err := instance.CreateInternal(suite.d.State(), db.InstanceArgs{
		Type: instancetype.Container,
		Name: "isol-2",
		Config: map[string]string{
			"security.idmap.isolated": "true",
		},
	}, true, nil, revert.New())
	suite.Req.NoError(err)
	op.Done(nil)
	defer func() { _ = c2.Delete(true) }()

	map2, err := c2.(instance.Container).NextIdmap()
	suite.Req.NoError(err)

	host := suite.d.os.IdmapSet.Idmap[0]
	for _, entry := range map2.Idmap {
		suite.Req.Equal(host.Hostid+65536, entry.Hostid, "range is outside of the host's one")
	}
}

func (suite *containerTestSuite) TestContainer_findIdmap_raw() {
	c1, op, err := instance.CreateInternal(suite.d.State(), db.InstanceArgs{
		Type: instancetype.Container,
		Name: "isol-1",
		Config: map[string]string{
			"security.idmap.isolated": "false",
			"raw.idmap":               "both 1000 1000",
		},
	}, true, nil, revert.New())
	suite.Req.Nil(err)
	op.Done(nil)
	defer c1.Delete(true)

	map1, err := c1.(instance.Container).NextIdmap()
	suite.Req.Nil(err)

	host := suite.d.os.IdmapSet.Idmap[0]

	for _, i := range []int{0, 3} {
		suite.Req.Equal(host.Hostid, map1.Idmap[i].Hostid, "hostids don't match")
		suite.Req.Equal(int64(0), map1.Idmap[i].Nsid, "nsid nonzero")
		suite.Req.Equal(int64(1000), map1.Idmap[i].Maprange, "incorrect maprange")
	}

	for _, i := range []int{1, 4} {
		suite.Req.Equal(int64(1000), map1.Idmap[i].Hostid, "hostids don't match")
		suite.Req.Equal(int64(1000), map1.Idmap[i].Nsid, "invalid nsid")
		suite.Req.Equal(int64(1), map1.Idmap[i].Maprange, "incorrect maprange")
	}

	for _, i := range []int{2, 5} {
		suite.Req.Equal(host.Hostid+1001, map1.Idmap[i].Hostid, "hostids don't match")
		suite.Req.Equal(int64(1001), map1.Idmap[i].Nsid, "invalid nsid")
		suite.Req.Equal(host.Maprange-1000-1, map1.Idmap[i].Maprange, "incorrect maprange")
	}
}

func (suite *containerTestSuite) TestContainer_findIdmap_maxed() {
	maps := []*idmap.IdmapSet{}

	for i := 0; i < 7; i++ {
		c, op, err := instance.CreateInternal(suite.d.State(), db.InstanceArgs{
			Type: instancetype.Container,
			Name: fmt.Sprintf("isol-%d", i),
			Config: map[string]string{
				"security.idmap.isolated": "true",
			},
		}, true, nil, revert.New())

		/* we should fail if there are no ids left */
		if i != 6 {
			suite.Req.Nil(err)
		} else {
			suite.Req.NotNil(err)
			return
		}

		op.Done(nil)
		defer c.Delete(true)

		m, err := c.(instance.Container).NextIdmap()
		suite.Req.Nil(err)

		maps = append(maps, m)
	}

	for i, m1 := range maps {
		for j, m2 := range maps {
			if m1 == m2 {
				continue
			}

			for _, e := range m2.Idmap {
				suite.Req.False(m1.HostidsIntersect(e), "%d and %d's idmaps intersect %v %v", i, j, m1, m2)
			}
		}
	}
}

func TestContainerTestSuite(t *testing.T) {
	suite.Run(t, new(containerTestSuite))
}
