package project_test

import (
	"context"
	"net/http"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/canonical/lxd/lxd/auth"
	"github.com/canonical/lxd/lxd/db"
	"github.com/canonical/lxd/lxd/db/cluster"
	"github.com/canonical/lxd/lxd/instance/instancetype"
	"github.com/canonical/lxd/lxd/project"
	"github.com/canonical/lxd/shared/api"
)

func init() {
	db.StorageRemoteDriverNames = func() []string {
		return []string{"ceph", "cephfs"}
	}
}

// If there's no limit configured on the project, the check passes.
func TestAllowInstanceCreation_NotConfigured(t *testing.T) {
	tx, cleanup := db.NewTestClusterTx(t)
	defer cleanup()

	info, err := project.FetchProject(tx, "default", true)
	require.NoError(t, err)
	require.Nil(t, info)

	info, err = project.FetchProject(tx, "default", false)
	require.NoError(t, err)

	req := api.InstancesPost{
		Name: "c1",
		Type: api.InstanceTypeContainer,
	}

	err = project.AllowInstanceCreation(*info, req)
	assert.NoError(t, err)
}

// If a limit is configured and the current number of instances is below it, the check passes.
func TestAllowInstanceCreation_Below(t *testing.T) {
	tx, cleanup := db.NewTestClusterTx(t)
	defer cleanup()

	ctx := context.Background()
	id, err := cluster.CreateProject(ctx, tx.Tx(), cluster.Project{Name: "p1"})
	require.NoError(t, err)

	err = cluster.CreateProjectConfig(ctx, tx.Tx(), id, map[string]string{"limits.containers": "5"})
	require.NoError(t, err)

	_, err = cluster.CreateInstance(ctx, tx.Tx(), cluster.Instance{
		Project:      "p1",
		Name:         "c1",
		Type:         instancetype.Container,
		Architecture: 1,
		Node:         "none",
	})
	require.NoError(t, err)

	req := api.InstancesPost{
		Name: "c2",
		Type: api.InstanceTypeContainer,
	}

	info, err := project.FetchProject(tx, "p1", true)
	require.NoError(t, err)
	require.NotNil(t, info)

	err = project.AllowInstanceCreation(*info, req)
	assert.NoError(t, err)
}

// If a limit is configured and it matches the current number of instances, the
// check fails.
func TestAllowInstanceCreation_Above(t *testing.T) {
	tx, cleanup := db.NewTestClusterTx(t)
	defer cleanup()

	ctx := context.Background()
	id, err := cluster.CreateProject(ctx, tx.Tx(), cluster.Project{Name: "p1"})
	require.NoError(t, err)

	err = cluster.CreateProjectConfig(ctx, tx.Tx(), id, map[string]string{"limits.containers": "1"})
	require.NoError(t, err)

	_, err = cluster.CreateInstance(ctx, tx.Tx(), cluster.Instance{
		Project:      "p1",
		Name:         "c1",
		Type:         instancetype.Container,
		Architecture: 1,
		Node:         "none",
	})
	require.NoError(t, err)

	req := api.InstancesPost{
		Name: "c2",
		Type: api.InstanceTypeContainer,
	}

	info, err := project.FetchProject(tx, "p1", true)
	require.NoError(t, err)
	require.NotNil(t, info)

	err = project.AllowInstanceCreation(*info, req)
	assert.EqualError(t, err, `Reached maximum number of instances of type "container" in project "p1"`)
}

// If a limit is configured, but for a different instance type, the check
// passes.
func TestAllowInstanceCreation_DifferentType(t *testing.T) {
	tx, cleanup := db.NewTestClusterTx(t)
	defer cleanup()

	ctx := context.Background()
	id, err := cluster.CreateProject(ctx, tx.Tx(), cluster.Project{Name: "p1"})
	require.NoError(t, err)

	err = cluster.CreateProjectConfig(ctx, tx.Tx(), id, map[string]string{"limits.containers": "1"})
	require.NoError(t, err)

	_, err = cluster.CreateInstance(ctx, tx.Tx(), cluster.Instance{
		Project:      "p1",
		Name:         "vm1",
		Type:         instancetype.VM,
		Architecture: 1,
		Node:         "none",
	})
	require.NoError(t, err)

	req := api.InstancesPost{
		Name: "c2",
		Type: api.InstanceTypeContainer,
	}

	info, err := project.FetchProject(tx, "p1", true)
	require.NoError(t, err)
	require.NotNil(t, info)

	err = project.AllowInstanceCreation(*info, req)
	assert.NoError(t, err)
}

// If a limit is configured, but the limit on instances is more
// restrictive, the check fails.
func TestAllowInstanceCreation_AboveInstances(t *testing.T) {
	tx, cleanup := db.NewTestClusterTx(t)
	defer cleanup()

	ctx := context.Background()
	id, err := cluster.CreateProject(ctx, tx.Tx(), cluster.Project{Name: "p1"})
	require.NoError(t, err)

	err = cluster.CreateProjectConfig(ctx, tx.Tx(), id, map[string]string{"limits.containers": "5", "limits.instances": "1"})
	require.NoError(t, err)

	_, err = cluster.CreateInstance(ctx, tx.Tx(), cluster.Instance{
		Project:      "p1",
		Name:         "c1",
		Type:         instancetype.Container,
		Architecture: 1,
		Node:         "none",
	})
	require.NoError(t, err)

	req := api.InstancesPost{
		Name: "c2",
		Type: api.InstanceTypeContainer,
	}

	info, err := project.FetchProject(tx, "p1", true)
	require.NoError(t, err)
	require.NotNil(t, info)

	err = project.AllowInstanceCreation(*info, req)
	assert.EqualError(t, err, `Reached maximum number of instances in project "p1"`)
}

// If a direct targeting is blocked, the check fails.
func TestCheckClusterTargetRestriction_RestrictedTrue(t *testing.T) {
	tx, cleanup := db.NewTestClusterTx(t)
	defer cleanup()

	ctx := context.Background()
	id, err := cluster.CreateProject(ctx, tx.Tx(), cluster.Project{Name: "p1"})
	require.NoError(t, err)

	err = cluster.CreateProjectConfig(ctx, tx.Tx(), id, map[string]string{"restricted": "true", "restricted.cluster.target": "block"})
	require.NoError(t, err)

	dbProject, err := cluster.GetProject(ctx, tx.Tx(), "p1")
	require.NoError(t, err)

	p, err := dbProject.ToAPI(ctx, tx.Tx())
	require.NoError(t, err)

	req := &http.Request{}
	authorizer, err := auth.LoadAuthorizer("tls", nil, nil, nil)
	require.NoError(t, err)

	err = project.CheckClusterTargetRestriction(authorizer, req, p, "n1")
	assert.EqualError(t, err, "This project doesn't allow cluster member targeting")
}

// If a direct targeting is allowed, the check passes.
func TestCheckClusterTargetRestriction_RestrictedFalse(t *testing.T) {
	tx, cleanup := db.NewTestClusterTx(t)
	defer cleanup()

	ctx := context.Background()
	id, err := cluster.CreateProject(ctx, tx.Tx(), cluster.Project{Name: "p1"})
	require.NoError(t, err)

	err = cluster.CreateProjectConfig(ctx, tx.Tx(), id, map[string]string{"restricted": "false", "restricted.cluster.target": "block"})
	require.NoError(t, err)

	dbProject, err := cluster.GetProject(ctx, tx.Tx(), "p1")
	require.NoError(t, err)

	p, err := dbProject.ToAPI(ctx, tx.Tx())
	require.NoError(t, err)

	req := &http.Request{}
	authorizer, err := auth.LoadAuthorizer("tls", nil, nil, nil)
	require.NoError(t, err)

	err = project.CheckClusterTargetRestriction(authorizer, req, p, "n1")
	assert.NoError(t, err)
}

// A nil req.Config (as used when restoring a volume snapshot) must fall back to the
// volume's current config, rather than dropping its "size" contribution to the aggregate.
func TestAllowVolumeUpdate_NilConfigFallsBackToCurrentConfig(t *testing.T) {
	c, cleanup := db.NewTestCluster(t)
	defer cleanup()

	ctx := context.Background()
	err := c.Transaction(ctx, func(ctx context.Context, tx *db.ClusterTx) error {
		id, err := cluster.CreateProject(ctx, tx.Tx(), cluster.Project{Name: "p1"})
		if err != nil {
			return err
		}

		return cluster.CreateProjectConfig(ctx, tx.Tx(), id, map[string]string{"limits.disk": "10MiB"})
	})
	require.NoError(t, err)

	poolID, err := c.CreateStoragePool("pool1", "", "dir", nil)
	require.NoError(t, err)

	currentConfig := map[string]string{"size": "5MiB"}
	_, err = c.CreateStoragePoolVolume("p1", "vol1", "", db.StoragePoolVolumeTypeCustom, poolID, currentConfig, db.StoragePoolVolumeContentTypeFS)
	require.NoError(t, err)

	err = c.Transaction(ctx, func(ctx context.Context, tx *db.ClusterTx) error {
		return project.AllowVolumeUpdate(tx, "p1", "pool1", "vol1", api.StorageVolumePut{}, currentConfig)
	})
	assert.NoError(t, err)
}

// A nil req.Config must still enforce limits.disk using the volume's current config,
// rather than silently skipping the volume's own contribution to the aggregate.
func TestAllowVolumeUpdate_NilConfigStillEnforcesLimit(t *testing.T) {
	c, cleanup := db.NewTestCluster(t)
	defer cleanup()

	ctx := context.Background()
	err := c.Transaction(ctx, func(ctx context.Context, tx *db.ClusterTx) error {
		id, err := cluster.CreateProject(ctx, tx.Tx(), cluster.Project{Name: "p1"})
		if err != nil {
			return err
		}

		return cluster.CreateProjectConfig(ctx, tx.Tx(), id, map[string]string{"limits.disk": "10MiB"})
	})
	require.NoError(t, err)

	poolID, err := c.CreateStoragePool("pool1", "", "dir", nil)
	require.NoError(t, err)

	currentConfig := map[string]string{"size": "8MiB"}
	_, err = c.CreateStoragePoolVolume("p1", "vol1", "", db.StoragePoolVolumeTypeCustom, poolID, currentConfig, db.StoragePoolVolumeContentTypeFS)
	require.NoError(t, err)

	_, err = c.CreateStoragePoolVolume("p1", "vol2", "", db.StoragePoolVolumeTypeCustom, poolID, map[string]string{"size": "8MiB"}, db.StoragePoolVolumeContentTypeFS)
	require.NoError(t, err)

	err = c.Transaction(ctx, func(ctx context.Context, tx *db.ClusterTx) error {
		return project.AllowVolumeUpdate(tx, "p1", "pool1", "vol1", api.StorageVolumePut{}, currentConfig)
	})
	assert.EqualError(t, err, `Failed checking if volume update allowed: Reached maximum aggregate value "10MiB" for "limits.disk" in project "p1"`)
}

// Updating a custom volume in one pool must not overwrite the config of a same-named
// custom volume in another pool when computing aggregate disk limits.
func TestAllowVolumeUpdate_SameNameDifferentPool(t *testing.T) {
	c, cleanup := db.NewTestCluster(t)
	defer cleanup()

	ctx := context.Background()
	err := c.Transaction(ctx, func(ctx context.Context, tx *db.ClusterTx) error {
		id, err := cluster.CreateProject(ctx, tx.Tx(), cluster.Project{Name: "p1"})
		if err != nil {
			return err
		}

		return cluster.CreateProjectConfig(ctx, tx.Tx(), id, map[string]string{"limits.disk": "10MiB"})
	})
	require.NoError(t, err)

	pool1ID, err := c.CreateStoragePool("pool1", "", "dir", nil)
	require.NoError(t, err)

	pool2ID, err := c.CreateStoragePool("pool2", "", "dir", nil)
	require.NoError(t, err)

	_, err = c.CreateStoragePoolVolume("p1", "shared", "", db.StoragePoolVolumeTypeCustom, pool1ID, map[string]string{"size": "8MiB"}, db.StoragePoolVolumeContentTypeFS)
	require.NoError(t, err)

	pool2Config := map[string]string{"size": "1MiB"}
	_, err = c.CreateStoragePoolVolume("p1", "shared", "", db.StoragePoolVolumeTypeCustom, pool2ID, pool2Config, db.StoragePoolVolumeContentTypeFS)
	require.NoError(t, err)

	// Shrinking pool2/shared to 3MiB would leave 8MiB + 3MiB = 11MiB > 10MiB.
	// If pool1/shared were also overwritten to 3MiB, the sum would falsely drop to 6MiB and pass.
	err = c.Transaction(ctx, func(ctx context.Context, tx *db.ClusterTx) error {
		return project.AllowVolumeUpdate(tx, "p1", "pool2", "shared", api.StorageVolumePut{Config: map[string]string{"size": "3MiB"}}, pool2Config)
	})
	assert.EqualError(t, err, `Failed checking if volume update allowed: Reached maximum aggregate value "10MiB" for "limits.disk" in project "p1"`)
}

// A same-project move to a different pool must not double-count the volume being moved:
// relocating its pre-move (pool, name) entry replaces its aggregate contribution instead
// of adding a second entry for it.
func TestAllowVolumeMove_SameProjectAvoidsDoubleCounting(t *testing.T) {
	c, cleanup := db.NewTestCluster(t)
	defer cleanup()

	ctx := context.Background()
	err := c.Transaction(ctx, func(ctx context.Context, tx *db.ClusterTx) error {
		id, err := cluster.CreateProject(ctx, tx.Tx(), cluster.Project{Name: "p1"})
		if err != nil {
			return err
		}

		return cluster.CreateProjectConfig(ctx, tx.Tx(), id, map[string]string{"limits.disk": "10MiB"})
	})
	require.NoError(t, err)

	srcPoolID, err := c.CreateStoragePool("src", "", "dir", nil)
	require.NoError(t, err)

	_, err = c.CreateStoragePool("dst", "", "dir", nil)
	require.NoError(t, err)

	_, err = c.CreateStoragePoolVolume("p1", "vol1", "", db.StoragePoolVolumeTypeCustom, srcPoolID, map[string]string{"size": "10MiB"}, db.StoragePoolVolumeContentTypeFS)
	require.NoError(t, err)

	req := api.StorageVolumesPost{
		StorageVolumePut: api.StorageVolumePut{
			Config: map[string]string{"size": "10MiB"},
		},
		Name: "vol1",
	}

	// Relocating the volume's pre-move (pool, name) entry rather than duplicating it
	// keeps the project's total usage unchanged, so the same-project move is allowed
	// even though the pre-move and post-move sizes together would exceed the quota.
	err = c.Transaction(ctx, func(ctx context.Context, tx *db.ClusterTx) error {
		return project.AllowVolumeMove(tx, "p1", "src", "vol1", "p1", "dst", req)
	})
	assert.NoError(t, err)
}

// A cross-project move must be checked as a plain creation in the target project and
// must not have its aggregate contribution cancelled out by a coincidentally
// same-named volume already present in the target project (regression test for a
// quota bypass via name collision).
func TestAllowVolumeMove_CrossProjectDoesNotCancelTargetVolume(t *testing.T) {
	c, cleanup := db.NewTestCluster(t)
	defer cleanup()

	ctx := context.Background()
	err := c.Transaction(ctx, func(ctx context.Context, tx *db.ClusterTx) error {
		_, err := cluster.CreateProject(ctx, tx.Tx(), cluster.Project{Name: "src-proj"})
		if err != nil {
			return err
		}

		dstID, err := cluster.CreateProject(ctx, tx.Tx(), cluster.Project{Name: "dst-proj"})
		if err != nil {
			return err
		}

		return cluster.CreateProjectConfig(ctx, tx.Tx(), dstID, map[string]string{"limits.disk": "100MiB"})
	})
	require.NoError(t, err)

	poolID, err := c.CreateStoragePool("pool1", "", "dir", nil)
	require.NoError(t, err)

	// Source volume "vol" in src-proj, and a coincidentally same-named "vol" already
	// in dst-proj that consumes most of the target project's quota.
	_, err = c.CreateStoragePoolVolume("src-proj", "vol", "", db.StoragePoolVolumeTypeCustom, poolID, map[string]string{"size": "50MiB"}, db.StoragePoolVolumeContentTypeFS)
	require.NoError(t, err)

	_, err = c.CreateStoragePoolVolume("dst-proj", "vol", "", db.StoragePoolVolumeTypeCustom, poolID, map[string]string{"size": "90MiB"}, db.StoragePoolVolumeContentTypeFS)
	require.NoError(t, err)

	// Move src-proj:pool1/vol to dst-proj:pool1/vol2 (renamed so it doesn't collide with
	// dst-proj's existing "vol"). The target project would end up with 90MiB + 50MiB, which
	// exceeds its 100MiB quota, so the move must be rejected. The source volume's (pool, name)
	// identity must NOT cancel out dst-proj's own same-named volume.
	req := api.StorageVolumesPost{
		StorageVolumePut: api.StorageVolumePut{
			Config: map[string]string{"size": "50MiB"},
		},
		Name: "vol2",
	}

	err = c.Transaction(ctx, func(ctx context.Context, tx *db.ClusterTx) error {
		return project.AllowVolumeMove(tx, "src-proj", "pool1", "vol", "dst-proj", "pool1", req)
	})
	assert.EqualError(t, err, `Failed checking if volume move allowed: Reached maximum aggregate value "100MiB" for "limits.disk" in project "dst-proj"`)
}

// A profile update that would add forbidden configuration to an instance must be
// rejected for a restricted project that inherits the profile, even though the
// profile's own project is unrestricted (regression test for a cross-project
// restriction bypass through profile propagation).
func TestAllowProfileUpdate_InheritedByRestrictedProject(t *testing.T) {
	tx, cleanup := db.NewTestClusterTx(t)
	defer cleanup()

	ctx := context.Background()

	// A restricted project that inherits the default project's profiles
	// (features.profiles=false).
	restrictedID, err := cluster.CreateProject(ctx, tx.Tx(), cluster.Project{Name: "restricted"})
	require.NoError(t, err)

	err = cluster.CreateProjectConfig(ctx, tx.Tx(), restrictedID, map[string]string{
		"restricted":                      "true",
		"restricted.containers.privilege": "unprivileged",
		"features.profiles":               "false",
	})
	require.NoError(t, err)

	// A container in the restricted project that uses the inherited default profile.
	instID, err := cluster.CreateInstance(ctx, tx.Tx(), cluster.Instance{
		Project:      "restricted",
		Name:         "c1",
		Type:         instancetype.Container,
		Architecture: 1,
		Node:         "none",
	})
	require.NoError(t, err)

	err = cluster.UpdateInstanceProfiles(ctx, tx.Tx(), int(instID), "restricted", []string{"default"})
	require.NoError(t, err)

	req := api.ProfilePut{
		Config: map[string]string{"security.privileged": "true"},
	}

	// The profile's own project ("default") is unrestricted, so checking only it
	// passes and misses the bypass.
	err = project.AllowProfileUpdate(tx, "default", "default", req)
	require.NoError(t, err)

	// Checking the restricted project that inherits the profile rejects the update.
	err = project.AllowProfileUpdate(tx, "restricted", "default", req)
	require.ErrorContains(t, err, "Privileged containers are forbidden")
}

// A restricted project refuses a received snapshot that carries a disk device the project forbids.
func TestAllowSnapshotImport_ForbiddenDisk(t *testing.T) {
	tx, cleanup := db.NewTestClusterTx(t)
	defer cleanup()

	ctx := context.Background()
	id, err := cluster.CreateProject(ctx, tx.Tx(), cluster.Project{Name: "p1"})
	require.NoError(t, err)

	err = cluster.CreateProjectConfig(ctx, tx.Tx(), id, map[string]string{
		"restricted":              "true",
		"restricted.devices.disk": "block",
	})
	require.NoError(t, err)

	info, err := project.FetchProject(tx, "p1", true)
	require.NoError(t, err)
	require.NotNil(t, info)

	snapshot := api.Instance{
		Name: "c1/snap0",
		Type: instancetype.Container.String(),
		Devices: map[string]map[string]string{
			"data": {
				"type":   "disk",
				"pool":   "default",
				"source": "vol1",
				"path":   "/mnt",
			},
		},
	}

	err = project.AllowSnapshotImport(*info, snapshot)
	assert.EqualError(t, err, `Invalid device "data" on container "c1/snap0" of project "p1": Disk devices are forbidden`)
}

// A restricted project refuses a received snapshot that carries a forbidden configuration key.
func TestAllowSnapshotImport_ForbiddenConfig(t *testing.T) {
	tx, cleanup := db.NewTestClusterTx(t)
	defer cleanup()

	ctx := context.Background()
	id, err := cluster.CreateProject(ctx, tx.Tx(), cluster.Project{Name: "p1"})
	require.NoError(t, err)

	err = cluster.CreateProjectConfig(ctx, tx.Tx(), id, map[string]string{
		"restricted": "true",
	})
	require.NoError(t, err)

	info, err := project.FetchProject(tx, "p1", true)
	require.NoError(t, err)
	require.NotNil(t, info)

	snapshot := api.Instance{
		Name: "c1/snap0",
		Type: instancetype.Container.String(),
		Config: map[string]string{
			"security.privileged": "true",
		},
	}

	err = project.AllowSnapshotImport(*info, snapshot)
	assert.EqualError(t, err, `Invalid value "true" for config "security.privileged" on container "c1/snap0" of project "p1": Privileged containers are forbidden`)
}

// A permitted snapshot does not count against the instance limits of a restricted project that
// holds the parent instance.
func TestAllowSnapshotImport_IgnoresInstanceLimits(t *testing.T) {
	tx, cleanup := db.NewTestClusterTx(t)
	defer cleanup()

	ctx := context.Background()
	id, err := cluster.CreateProject(ctx, tx.Tx(), cluster.Project{Name: "p1"})
	require.NoError(t, err)

	err = cluster.CreateProjectConfig(ctx, tx.Tx(), id, map[string]string{
		"restricted":        "true",
		"limits.containers": "1",
		"limits.instances":  "1",
		"limits.memory":     "1GiB",
	})
	require.NoError(t, err)

	instanceID, err := cluster.CreateInstance(ctx, tx.Tx(), cluster.Instance{
		Project:      "p1",
		Name:         "c1",
		Type:         instancetype.Container,
		Architecture: 1,
		Node:         "none",
	})
	require.NoError(t, err)

	err = cluster.CreateInstanceConfig(ctx, tx.Tx(), instanceID, map[string]string{
		"limits.memory": "1GiB",
	})
	require.NoError(t, err)

	info, err := project.FetchProject(tx, "p1", true)
	require.NoError(t, err)
	require.NotNil(t, info)

	snapshot := api.Instance{
		Name: "c1/snap0",
		Type: instancetype.Container.String(),
		Config: map[string]string{
			"limits.memory": "1GiB",
		},
	}

	err = project.AllowSnapshotImport(*info, snapshot)
	assert.NoError(t, err)
}

// If the instance being updated is no longer present in the project (e.g. it
// was renamed or deleted concurrently), AllowInstanceUpdate must return a not
// found error instead of panicking.
func TestAllowInstanceUpdate_InstanceMissing(t *testing.T) {
	tx, cleanup := db.NewTestClusterTx(t)
	defer cleanup()

	ctx := context.Background()
	id, err := cluster.CreateProject(ctx, tx.Tx(), cluster.Project{Name: "p1"})
	require.NoError(t, err)

	err = cluster.CreateProjectConfig(ctx, tx.Tx(), id, map[string]string{"restricted": "true"})
	require.NoError(t, err)

	renamedID, err := cluster.CreateInstance(ctx, tx.Tx(), cluster.Instance{
		Project:      "p1",
		Name:         "c1-renamed",
		Type:         instancetype.Container,
		Architecture: 1,
		Node:         "none",
	})
	require.NoError(t, err)

	require.NotPanics(t, func() {
		err = project.AllowInstanceUpdate(tx, "p1", "c1", int(renamedID), api.InstancePut{})
	})

	require.Error(t, err)
	require.True(t, api.StatusErrorCheck(err, http.StatusNotFound))
}

// If another instance took over the name of the instance being updated (for example through concurrent
// renames), AllowInstanceUpdate must refuse the update instead of checking it against the other instance.
func TestAllowInstanceUpdate_NameReused(t *testing.T) {
	tx, cleanup := db.NewTestClusterTx(t)
	defer cleanup()

	ctx := context.Background()
	id, err := cluster.CreateProject(ctx, tx.Tx(), cluster.Project{Name: "p1"})
	require.NoError(t, err)

	err = cluster.CreateProjectConfig(ctx, tx.Tx(), id, map[string]string{"restricted": "true"})
	require.NoError(t, err)

	containerID, err := cluster.CreateInstance(ctx, tx.Tx(), cluster.Instance{
		Project:      "p1",
		Name:         "c1",
		Type:         instancetype.Container,
		Architecture: 1,
		Node:         "none",
	})
	require.NoError(t, err)

	vmID, err := cluster.CreateInstance(ctx, tx.Tx(), cluster.Instance{
		Project:      "p1",
		Name:         "v1",
		Type:         instancetype.VM,
		Architecture: 1,
		Node:         "none",
	})
	require.NoError(t, err)

	err = project.AllowInstanceUpdate(tx, "p1", "c1", int(containerID), api.InstancePut{})
	require.NoError(t, err)

	// The VM is being updated, but the name it was loaded with now belongs to the container.
	err = project.AllowInstanceUpdate(tx, "p1", "c1", int(vmID), api.InstancePut{Config: map[string]string{"raw.lxc": "lxc.init.cmd=/bin/sh"}})
	require.Error(t, err)
	require.True(t, api.StatusErrorCheck(err, http.StatusConflict))
}

// In a restricted project, volatile.* keys are checked against the recorded config of the instance.
func TestAllowInstanceUpdate_RestrictedVolatileUsesRecordedConfig(t *testing.T) {
	tx, cleanup := db.NewTestClusterTx(t)
	defer cleanup()

	ctx := context.Background()
	id, err := cluster.CreateProject(ctx, tx.Tx(), cluster.Project{Name: "p1"})
	require.NoError(t, err)

	err = cluster.CreateProjectConfig(ctx, tx.Tx(), id, map[string]string{"restricted": "true"})
	require.NoError(t, err)

	id, err = cluster.CreateInstance(ctx, tx.Tx(), cluster.Instance{
		Project:      "p1",
		Name:         "c1",
		Type:         instancetype.Container,
		Architecture: 1,
		Node:         "none",
	})
	require.NoError(t, err)

	err = cluster.CreateInstanceConfig(ctx, tx.Tx(), id, map[string]string{"volatile.idmap.base": "1131072"})
	require.NoError(t, err)

	req := api.InstancePut{Config: map[string]string{"volatile.idmap.base": "1131072"}}
	err = project.AllowInstanceUpdate(tx, "p1", "c1", int(id), req)
	require.NoError(t, err)

	// A value the instance had before, such as one in a copy loaded before the request was read.
	req.Config["volatile.idmap.base"] = "1065536"
	err = project.AllowInstanceUpdate(tx, "p1", "c1", int(id), req)
	require.EqualError(t, err, `Changing "volatile.idmap.base" on container "c1" in project "p1" is forbidden`)
}

func setupRestrictedProfileProject(t *testing.T) (*db.ClusterTx, func()) {
	tx, cleanup := db.NewTestClusterTx(t)

	ctx := context.Background()
	id, err := cluster.CreateProject(ctx, tx.Tx(), cluster.Project{Name: "p1"})
	require.NoError(t, err)

	err = cluster.CreateProjectConfig(ctx, tx.Tx(), id, map[string]string{"restricted": "true", "features.profiles": "true"})
	require.NoError(t, err)

	_, err = cluster.CreateProfile(ctx, tx.Tx(), cluster.Profile{Project: "p1", Name: "q"})
	require.NoError(t, err)

	return tx, cleanup
}

// Updating an existing profile with a restricted key must be rejected.
func TestAllowProfileUpdate_RestrictedKeyRejected(t *testing.T) {
	tx, cleanup := setupRestrictedProfileProject(t)
	defer cleanup()

	req := api.ProfilePut{Config: map[string]string{"raw.lxc": "lxc.init.cmd = /bin/sh"}}
	err := project.AllowProfileUpdate(tx, "p1", "q", req)
	assert.Error(t, err)

	err = project.AllowProfileUpdate(tx, "p1", "q", api.ProfilePut{})
	assert.NoError(t, err)
}

// If the profile being updated cannot be found (e.g. it was concurrently renamed),
// the check must fail closed instead of silently passing.
func TestAllowProfileUpdate_MissingProfileFails(t *testing.T) {
	tx, cleanup := setupRestrictedProfileProject(t)
	defer cleanup()

	req := api.ProfilePut{Config: map[string]string{"raw.lxc": "lxc.init.cmd = /bin/sh"}}
	err := project.AllowProfileUpdate(tx, "p1", "p", req)
	assert.Error(t, err)
	assert.True(t, api.StatusErrorCheck(err, 404))
}

// Creating a profile with a restricted key must be rejected.
func TestAllowProfileCreation_RestrictedKeyRejected(t *testing.T) {
	tx, cleanup := setupRestrictedProfileProject(t)
	defer cleanup()

	req := api.ProfilesPost{Name: "p", ProfilePut: api.ProfilePut{Config: map[string]string{"raw.lxc": "lxc.init.cmd = /bin/sh"}}}
	err := project.AllowProfileCreation(tx, "p1", req)
	assert.Error(t, err)

	req.Config = map[string]string{"user.foo": "bar"}
	err = project.AllowProfileCreation(tx, "p1", req)
	assert.NoError(t, err)
}

// An empty restriction value is the same as an unset key, so the default of the restriction applies.
func TestAllowProjectUpdate_EmptyRestrictionUsesDefault(t *testing.T) {
	tx, cleanup := setupRestrictedProfileProject(t)
	defer cleanup()

	ctx := context.Background()
	instanceID, err := cluster.CreateInstance(ctx, tx.Tx(), cluster.Instance{
		Project:      "p1",
		Name:         "c1",
		Type:         instancetype.Container,
		Architecture: 1,
		Node:         "none",
	})
	require.NoError(t, err)

	devices, err := cluster.APIToDevices(map[string]map[string]string{"host": {"type": "disk", "source": "/srv", "path": "/mnt"}})
	require.NoError(t, err)

	err = cluster.CreateInstanceDevices(ctx, tx.Tx(), instanceID, devices)
	require.NoError(t, err)

	// The default restricted.devices.disk value only allows disks backed by a pool.
	config := map[string]string{"restricted": "true", "features.profiles": "true", "restricted.devices.disk": ""}
	err = project.AllowProjectUpdate(tx, "p1", config, []string{"restricted.devices.disk"})
	assert.Error(t, err)
}

// The space budget is what is left under "limits.disk".
func TestGetSpaceBudget(t *testing.T) {
	c, cleanup := db.NewTestCluster(t)
	defer cleanup()

	ctx := context.Background()
	err := c.Transaction(ctx, func(ctx context.Context, tx *db.ClusterTx) error {
		_, err := cluster.CreateProject(ctx, tx.Tx(), cluster.Project{Name: "p1"})
		return err
	})
	require.NoError(t, err)

	poolID, err := c.CreateStoragePool("pool1", "", "dir", nil)
	require.NoError(t, err)

	_, err = c.CreateStoragePoolVolume("p1", "v1", "", db.StoragePoolVolumeTypeCustom, poolID, map[string]string{"size": "5B"}, db.StoragePoolVolumeContentTypeFS)
	require.NoError(t, err)

	tests := []struct {
		name   string
		config map[string]string
		budget int64
	}{
		{name: "No disk limit", config: map[string]string{"limits.instances": "5"}, budget: -1},
		{name: "Project disk limit", config: map[string]string{"limits.disk": "30B"}, budget: 25},
		{name: "Disk limit used up", config: map[string]string{"limits.disk": "5B"}, budget: 0},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			var budget int64
			err := c.Transaction(ctx, func(ctx context.Context, tx *db.ClusterTx) error {
				err := cluster.UpdateProject(ctx, tx.Tx(), "p1", api.ProjectPut{Config: tt.config})
				if err != nil {
					return err
				}

				budget, err = project.GetSpaceBudget(tx, "p1")
				return err
			})
			require.NoError(t, err)
			assert.Equal(t, tt.budget, budget)
		})
	}
}
