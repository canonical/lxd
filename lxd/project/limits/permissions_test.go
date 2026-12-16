package limits_test

import (
	"context"
	"crypto/x509"
	"net/http"
	"net/url"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/canonical/lxd/lxd/auth/drivers"
	"github.com/canonical/lxd/lxd/db"
	"github.com/canonical/lxd/lxd/db/cluster"
	"github.com/canonical/lxd/lxd/identity"
	"github.com/canonical/lxd/lxd/instance/instancetype"
	"github.com/canonical/lxd/lxd/project/limits"
	"github.com/canonical/lxd/lxd/request"
	"github.com/canonical/lxd/shared"
	"github.com/canonical/lxd/shared/api"
	"github.com/canonical/lxd/shared/logger"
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

	info, err := limits.FetchProject(context.Background(), tx, "default", true)
	require.NoError(t, err)
	require.Nil(t, info)

	info, err = limits.FetchProject(context.Background(), tx, "default", false)
	require.NoError(t, err)

	req := api.InstancesPost{
		Name: "c1",
		Type: api.InstanceTypeContainer,
	}

	err = limits.AllowInstanceCreation(nil, *info, req)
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

	info, err := limits.FetchProject(context.Background(), tx, "p1", true)
	require.NoError(t, err)
	require.NotNil(t, info)

	err = limits.AllowInstanceCreation(nil, *info, req)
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

	info, err := limits.FetchProject(context.Background(), tx, "p1", true)
	require.NoError(t, err)
	require.NotNil(t, info)

	err = limits.AllowInstanceCreation(nil, *info, req)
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

	info, err := limits.FetchProject(context.Background(), tx, "p1", true)
	require.NoError(t, err)
	require.NotNil(t, info)

	err = limits.AllowInstanceCreation(nil, *info, req)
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

	info, err := limits.FetchProject(context.Background(), tx, "p1", true)
	require.NoError(t, err)
	require.NotNil(t, info)

	err = limits.AllowInstanceCreation(nil, *info, req)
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

	testKeyPair := shared.TestingKeyPair()
	testCertFingerprint := testKeyPair.Fingerprint()
	testCertX509, err := testKeyPair.PublicKeyX509()
	require.NoError(t, err)

	req := &http.Request{URL: &url.URL{}}

	cacheEntry := &identity.CacheEntry{
		IdentityType:         api.IdentityTypeCertificateClientRestricted,
		AuthenticationMethod: api.AuthenticationMethodTLS,
		Identifier:           testCertFingerprint,
		Name:                 "test certificate",
		Certificate:          testCertX509,
		Projects:             []string{dbProject.Name},
	}

	details := request.RequestorArgs{
		Trusted:  true,
		Username: testCertFingerprint,
		Protocol: api.AuthenticationMethodTLS,
	}

	identityCache := &identity.Cache{}
	err = identityCache.ReplaceAll([]identity.CacheEntry{*cacheEntry}, nil)
	require.NoError(t, err)

	err = request.SetRequestor(req, identityCache, details)
	require.NoError(t, err)

	authorizer, err := drivers.LoadAuthorizer(context.Background(), drivers.DriverTLS, logger.Log, identityCache)
	require.NoError(t, err)

	err = limits.CheckClusterTargetRestriction(req.Context(), authorizer, p, "n1")
	assert.EqualError(t, err, "This project doesn't allow cluster member targeting")
}

// If a direct targeting is blocked but the user can override it, the check passes.
func TestCheckClusterTargetRestriction_RestrictedTrueWithOverride(t *testing.T) {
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

	req := &http.Request{
		URL: &api.NewURL().Path("1.0", "instances").WithQuery("target", "node01").URL,
	}

	cacheEntry := &identity.CacheEntry{
		Identifier:           "my-certificate-fingerprint",
		IdentityType:         api.IdentityTypeCertificateClientUnrestricted,
		AuthenticationMethod: api.AuthenticationMethodTLS,
		// Certificate has to be non-nil for TLS identities.
		Certificate: &x509.Certificate{},
	}

	details := request.RequestorArgs{
		Trusted:  true,
		Username: "my-certificate-fingerprint",
		Protocol: api.AuthenticationMethodTLS,
	}

	identityCache := &identity.Cache{}
	err = identityCache.ReplaceAll([]identity.CacheEntry{*cacheEntry}, nil)
	require.NoError(t, err)

	err = request.SetRequestor(req, identityCache, details)
	require.NoError(t, err)

	authorizer, err := drivers.LoadAuthorizer(context.Background(), drivers.DriverTLS, logger.Log, identityCache)
	require.NoError(t, err)

	// Unrestricted client certificates can override the cluster target restriction.
	err = limits.CheckClusterTargetRestriction(req.Context(), authorizer, p, "n1")
	assert.NoError(t, err)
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
	authorizer, err := drivers.LoadAuthorizer(context.Background(), drivers.DriverTLS, logger.Log, &identity.Cache{})
	require.NoError(t, err)

	err = limits.CheckClusterTargetRestriction(req.Context(), authorizer, p, "n1")
	assert.NoError(t, err)
}

// A nil req.Config (as used when restoring a volume snapshot) must fall back to the
// volume's current config, rather than dropping its "size" contribution to the aggregate.
func TestAllowVolumeUpdate_NilConfigFallsBackToCurrentConfig(t *testing.T) {
	tx, cleanup := db.NewTestClusterTx(t)
	defer cleanup()

	ctx := context.Background()
	id, err := cluster.CreateProject(ctx, tx.Tx(), cluster.Project{Name: "p1"})
	require.NoError(t, err)

	err = cluster.CreateProjectConfig(ctx, tx.Tx(), id, map[string]string{"limits.disk": "10MiB"})
	require.NoError(t, err)

	poolID, err := tx.CreateStoragePool(ctx, "pool1", "", "dir", nil)
	require.NoError(t, err)

	currentConfig := map[string]string{"size": "5MiB"}
	_, err = tx.CreateStoragePoolVolume(ctx, "p1", "vol1", "", cluster.StoragePoolVolumeTypeCustom, poolID, currentConfig, cluster.StoragePoolVolumeContentTypeFS, time.Now())
	require.NoError(t, err)

	err = limits.AllowVolumeUpdate(ctx, nil, tx, "p1", "pool1", "vol1", api.StorageVolumePut{}, currentConfig)
	assert.NoError(t, err)
}

// A nil req.Config must still enforce limits.disk using the volume's current config,
// rather than silently skipping the volume's own contribution to the aggregate.
func TestAllowVolumeUpdate_NilConfigStillEnforcesLimit(t *testing.T) {
	tx, cleanup := db.NewTestClusterTx(t)
	defer cleanup()

	ctx := context.Background()
	id, err := cluster.CreateProject(ctx, tx.Tx(), cluster.Project{Name: "p1"})
	require.NoError(t, err)

	err = cluster.CreateProjectConfig(ctx, tx.Tx(), id, map[string]string{"limits.disk": "10MiB"})
	require.NoError(t, err)

	poolID, err := tx.CreateStoragePool(ctx, "pool1", "", "dir", nil)
	require.NoError(t, err)

	currentConfig := map[string]string{"size": "8MiB"}
	_, err = tx.CreateStoragePoolVolume(ctx, "p1", "vol1", "", cluster.StoragePoolVolumeTypeCustom, poolID, currentConfig, cluster.StoragePoolVolumeContentTypeFS, time.Now())
	require.NoError(t, err)

	_, err = tx.CreateStoragePoolVolume(ctx, "p1", "vol2", "", cluster.StoragePoolVolumeTypeCustom, poolID, map[string]string{"size": "8MiB"}, cluster.StoragePoolVolumeContentTypeFS, time.Now())
	require.NoError(t, err)

	err = limits.AllowVolumeUpdate(ctx, nil, tx, "p1", "pool1", "vol1", api.StorageVolumePut{}, currentConfig)
	assert.EqualError(t, err, `Failed checking if volume update allowed: Reached maximum aggregate value "10MiB" for "limits.disk" in project "p1"`)
}

// Updating a custom volume in one pool must not overwrite the config of a same-named
// custom volume in another pool when computing aggregate disk limits.
func TestAllowVolumeUpdate_SameNameDifferentPool(t *testing.T) {
	tx, cleanup := db.NewTestClusterTx(t)
	defer cleanup()

	ctx := context.Background()
	id, err := cluster.CreateProject(ctx, tx.Tx(), cluster.Project{Name: "p1"})
	require.NoError(t, err)

	err = cluster.CreateProjectConfig(ctx, tx.Tx(), id, map[string]string{"limits.disk": "10MiB"})
	require.NoError(t, err)

	pool1ID, err := tx.CreateStoragePool(ctx, "pool1", "", "dir", nil)
	require.NoError(t, err)

	pool2ID, err := tx.CreateStoragePool(ctx, "pool2", "", "dir", nil)
	require.NoError(t, err)

	_, err = tx.CreateStoragePoolVolume(ctx, "p1", "shared", "", cluster.StoragePoolVolumeTypeCustom, pool1ID, map[string]string{"size": "8MiB"}, cluster.StoragePoolVolumeContentTypeFS, time.Now())
	require.NoError(t, err)

	pool2Config := map[string]string{"size": "1MiB"}
	_, err = tx.CreateStoragePoolVolume(ctx, "p1", "shared", "", cluster.StoragePoolVolumeTypeCustom, pool2ID, pool2Config, cluster.StoragePoolVolumeContentTypeFS, time.Now())
	require.NoError(t, err)

	// Shrinking pool2/shared to 3MiB would leave 8MiB + 3MiB = 11MiB > 10MiB.
	// If pool1/shared were also overwritten to 3MiB, the sum would falsely drop to 6MiB and pass.
	err = limits.AllowVolumeUpdate(ctx, nil, tx, "p1", "pool2", "shared", api.StorageVolumePut{Config: map[string]string{"size": "3MiB"}}, pool2Config)
	assert.EqualError(t, err, `Failed checking if volume update allowed: Reached maximum aggregate value "10MiB" for "limits.disk" in project "p1"`)
}

// A project with only a pool-specific "limits.disk.pool.<name>" quota (and no bare
// "limits.disk") must still have that quota enforced on volume creation.
func TestAllowVolumeCreation_PoolOnlyLimitEnforced(t *testing.T) {
	tx, cleanup := db.NewTestClusterTx(t)
	defer cleanup()

	ctx := context.Background()
	id, err := cluster.CreateProject(ctx, tx.Tx(), cluster.Project{Name: "p1"})
	require.NoError(t, err)

	err = cluster.CreateProjectConfig(ctx, tx.Tx(), id, map[string]string{"limits.disk.pool.pool1": "10MiB"})
	require.NoError(t, err)

	poolID, err := tx.CreateStoragePool(ctx, "pool1", "", "dir", nil)
	require.NoError(t, err)

	_, err = tx.CreateStoragePoolVolume(ctx, "p1", "vol1", "", cluster.StoragePoolVolumeTypeCustom, poolID, map[string]string{"size": "8MiB"}, cluster.StoragePoolVolumeContentTypeFS, time.Now())
	require.NoError(t, err)

	req := api.StorageVolumesPost{
		StorageVolumePut: api.StorageVolumePut{
			Config: map[string]string{"size": "8MiB"},
		},
		Name: "vol2",
	}

	err = limits.AllowVolumeCreation(ctx, nil, tx, "p1", "pool1", req)
	assert.EqualError(t, err, `Failed checking if volume creation allowed: Reached maximum aggregate value "10MiB" for "limits.disk.pool.pool1" in project "p1"`)
}

// A same-project move to a different pool must not double-count the volume being moved:
// relocating its pre-move (pool, name) entry replaces its aggregate contribution instead
// of adding a second entry for it.
func TestAllowVolumeMove_SameProjectAvoidsDoubleCounting(t *testing.T) {
	tx, cleanup := db.NewTestClusterTx(t)
	defer cleanup()

	ctx := context.Background()
	id, err := cluster.CreateProject(ctx, tx.Tx(), cluster.Project{Name: "p1"})
	require.NoError(t, err)

	err = cluster.CreateProjectConfig(ctx, tx.Tx(), id, map[string]string{"limits.disk": "10MiB"})
	require.NoError(t, err)

	srcPoolID, err := tx.CreateStoragePool(ctx, "src", "", "dir", nil)
	require.NoError(t, err)

	_, err = tx.CreateStoragePool(ctx, "dst", "", "dir", nil)
	require.NoError(t, err)

	_, err = tx.CreateStoragePoolVolume(ctx, "p1", "vol1", "", cluster.StoragePoolVolumeTypeCustom, srcPoolID, map[string]string{"size": "10MiB"}, cluster.StoragePoolVolumeContentTypeFS, time.Now())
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
	err = limits.AllowVolumeMove(ctx, nil, tx, "p1", "src", "vol1", "p1", "dst", req)
	assert.NoError(t, err)
}

// A cross-project move must be checked as a plain creation in the target project and
// must not have its aggregate contribution cancelled out by a coincidentally
// same-named volume already present in the target project (regression test for a
// quota bypass via name collision).
func TestAllowVolumeMove_CrossProjectDoesNotCancelTargetVolume(t *testing.T) {
	tx, cleanup := db.NewTestClusterTx(t)
	defer cleanup()

	ctx := context.Background()
	_, err := cluster.CreateProject(ctx, tx.Tx(), cluster.Project{Name: "src-proj"})
	require.NoError(t, err)

	dstID, err := cluster.CreateProject(ctx, tx.Tx(), cluster.Project{Name: "dst-proj"})
	require.NoError(t, err)

	err = cluster.CreateProjectConfig(ctx, tx.Tx(), dstID, map[string]string{"limits.disk": "100MiB"})
	require.NoError(t, err)

	poolID, err := tx.CreateStoragePool(ctx, "pool1", "", "dir", nil)
	require.NoError(t, err)

	// Source volume "vol" in src-proj, and a coincidentally same-named "vol" already
	// in dst-proj that consumes most of the target project's quota.
	_, err = tx.CreateStoragePoolVolume(ctx, "src-proj", "vol", "", cluster.StoragePoolVolumeTypeCustom, poolID, map[string]string{"size": "50MiB"}, cluster.StoragePoolVolumeContentTypeFS, time.Now())
	require.NoError(t, err)

	_, err = tx.CreateStoragePoolVolume(ctx, "dst-proj", "vol", "", cluster.StoragePoolVolumeTypeCustom, poolID, map[string]string{"size": "90MiB"}, cluster.StoragePoolVolumeContentTypeFS, time.Now())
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

	err = limits.AllowVolumeMove(ctx, nil, tx, "src-proj", "pool1", "vol", "dst-proj", "pool1", req)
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
	err = limits.AllowProfileUpdate(ctx, nil, tx, "default", "default", req)
	require.NoError(t, err)

	// Checking the restricted project that inherits the profile rejects the update.
	err = limits.AllowProfileUpdate(ctx, nil, tx, "restricted", "default", req)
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

	info, err := limits.FetchProject(ctx, tx, "p1", true)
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

	err = limits.AllowSnapshotImport(nil, *info, snapshot)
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

	info, err := limits.FetchProject(ctx, tx, "p1", true)
	require.NoError(t, err)
	require.NotNil(t, info)

	snapshot := api.Instance{
		Name: "c1/snap0",
		Type: instancetype.Container.String(),
		Config: map[string]string{
			"security.privileged": "true",
		},
	}

	err = limits.AllowSnapshotImport(nil, *info, snapshot)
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

	info, err := limits.FetchProject(ctx, tx, "p1", true)
	require.NoError(t, err)
	require.NotNil(t, info)

	snapshot := api.Instance{
		Name: "c1/snap0",
		Type: instancetype.Container.String(),
		Config: map[string]string{
			"limits.memory": "1GiB",
		},
	}

	err = limits.AllowSnapshotImport(nil, *info, snapshot)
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
		err = limits.AllowInstanceUpdate(ctx, nil, tx, "p1", "c1", int(renamedID), api.InstancePut{})
	})

	require.Error(t, err)
	require.True(t, api.StatusErrorCheck(err, http.StatusNotFound))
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
	err = limits.AllowInstanceUpdate(ctx, nil, tx, "p1", "c1", int(id), req)
	require.NoError(t, err)

	// A value the instance had before, such as one in a copy loaded before the request was read.
	req.Config["volatile.idmap.base"] = "1065536"
	err = limits.AllowInstanceUpdate(ctx, nil, tx, "p1", "c1", int(id), req)
	require.EqualError(t, err, `Changing "volatile.idmap.base" on container "c1" in project "p1" is forbidden`)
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

	err = limits.AllowInstanceUpdate(ctx, nil, tx, "p1", "c1", int(containerID), api.InstancePut{})
	require.NoError(t, err)

	// The VM is being updated, but the name it was loaded with now belongs to the container.
	err = limits.AllowInstanceUpdate(ctx, nil, tx, "p1", "c1", int(vmID), api.InstancePut{Config: map[string]string{"raw.lxc": "lxc.init.cmd=/bin/sh"}})
	require.Error(t, err)
	require.True(t, api.StatusErrorCheck(err, http.StatusConflict))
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
	err := limits.AllowProfileUpdate(context.Background(), nil, tx, "p1", "q", req)
	assert.Error(t, err)

	err = limits.AllowProfileUpdate(context.Background(), nil, tx, "p1", "q", api.ProfilePut{})
	assert.NoError(t, err)
}

// If the profile being updated cannot be found (e.g. it was concurrently renamed),
// the check must fail closed instead of silently passing.
func TestAllowProfileUpdate_MissingProfileFails(t *testing.T) {
	tx, cleanup := setupRestrictedProfileProject(t)
	defer cleanup()

	req := api.ProfilePut{Config: map[string]string{"raw.lxc": "lxc.init.cmd = /bin/sh"}}
	err := limits.AllowProfileUpdate(context.Background(), nil, tx, "p1", "p", req)
	assert.Error(t, err)
	assert.True(t, api.StatusErrorCheck(err, 404))
}

// Creating a profile with a restricted key must be rejected.
func TestAllowProfileCreation_RestrictedKeyRejected(t *testing.T) {
	tx, cleanup := setupRestrictedProfileProject(t)
	defer cleanup()

	req := api.ProfilesPost{Name: "p", ProfilePut: api.ProfilePut{Config: map[string]string{"raw.lxc": "lxc.init.cmd = /bin/sh"}}}
	err := limits.AllowProfileCreation(context.Background(), nil, tx, "p1", req)
	assert.Error(t, err)

	req.Config = map[string]string{"user.foo": "bar"}
	err = limits.AllowProfileCreation(context.Background(), nil, tx, "p1", req)
	assert.NoError(t, err)
}

// A restricted key recorded since the request was checked, here on an instance, must fail the project check.
func TestCheckProject_Restricted(t *testing.T) {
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

	err = limits.CheckProject(ctx, nil, tx, "p1")
	assert.NoError(t, err)

	err = cluster.CreateInstanceConfig(ctx, tx.Tx(), instanceID, map[string]string{"security.privileged": "true"})
	require.NoError(t, err)

	err = limits.CheckProject(ctx, nil, tx, "p1")
	assert.Error(t, err)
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
	err = limits.AllowProjectUpdate(ctx, nil, tx, "p1", config, []string{"restricted.devices.disk"})
	assert.Error(t, err)
}

// A restricted project cannot use push mode migration, which would make the server connect out.
func TestAllowPushModeMigration_Restricted(t *testing.T) {
	err := limits.AllowPushModeMigration(map[string]string{"restricted": "true"})
	assert.EqualError(t, err, "Restricted projects are not allowed to use push mode migration")
}

// An unrestricted project can use push mode migration.
func TestAllowPushModeMigration_Unrestricted(t *testing.T) {
	assert.NoError(t, limits.AllowPushModeMigration(map[string]string{"restricted": "false"}))
}

// A project without the restricted key can use push mode migration.
func TestAllowPushModeMigration_Unset(t *testing.T) {
	assert.NoError(t, limits.AllowPushModeMigration(map[string]string{}))
}

// Push mode migration is denied when any of the given project configs is restricted.
func TestAllowPushModeMigration_AnyRestricted(t *testing.T) {
	err := limits.AllowPushModeMigration(map[string]string{}, map[string]string{"restricted": "true"})
	assert.EqualError(t, err, "Restricted projects are not allowed to use push mode migration")

	assert.NoError(t, limits.AllowPushModeMigration(map[string]string{}, map[string]string{"restricted": "false"}))
}

// The space budget takes both the project-wide and the pool-specific disk limits into account.
func TestGetSpaceBudget_PoolLimits(t *testing.T) {
	tx, cleanup := db.NewTestClusterTx(t)
	defer cleanup()

	ctx := context.Background()
	_, err := cluster.CreateProject(ctx, tx.Tx(), cluster.Project{Name: "p1"})
	require.NoError(t, err)

	poolID, err := tx.CreateStoragePool(ctx, "fast", "", "dir", nil)
	require.NoError(t, err)

	_, err = tx.CreateStoragePool(ctx, "slow", "", "dir", nil)
	require.NoError(t, err)

	_, err = tx.CreateStoragePoolVolume(ctx, "p1", "v1", "", cluster.StoragePoolVolumeTypeCustom, poolID, map[string]string{"size": "5B"}, cluster.StoragePoolVolumeContentTypeFS, time.Now())
	require.NoError(t, err)

	tests := []struct {
		name    string
		config  map[string]string
		budgets []int64 // No pool, "fast" and "slow".
	}{
		{name: "No disk limit", config: map[string]string{"limits.instances": "5"}, budgets: []int64{-1, -1, -1}},
		{name: "Project disk limit", config: map[string]string{"limits.disk": "30B"}, budgets: []int64{25, 25, 25}},
		{name: "Limit on one pool only", config: map[string]string{"limits.disk.pool.fast": "20B"}, budgets: []int64{-1, 15, -1}},
		{name: "Limit on all pools", config: map[string]string{"limits.disk.pool.fast": "20B", "limits.disk.pool.slow": "50B"}, budgets: []int64{50, 15, 50}},
		{name: "Project and pool limits", config: map[string]string{"limits.disk": "30B", "limits.disk.pool.fast": "20B", "limits.disk.pool.slow": "50B"}, budgets: []int64{25, 15, 25}},
		{name: "Hidden pool", config: map[string]string{"limits.disk.pool.fast": "20B", "limits.disk.pool.slow": "0"}, budgets: []int64{15, 15, 0}},
		{name: "Pool limit used up", config: map[string]string{"limits.disk.pool.fast": "5B"}, budgets: []int64{-1, 0, -1}},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			err := cluster.UpdateProject(ctx, tx.Tx(), "p1", api.ProjectPut{Config: tt.config})
			require.NoError(t, err)

			poolNames := []string{"", "fast", "slow"}
			budgets := make([]int64, 0, len(poolNames))
			for _, poolName := range poolNames {
				budget, err := limits.GetSpaceBudget(ctx, nil, tx, "p1", poolName)
				require.NoError(t, err)

				budgets = append(budgets, budget)
			}

			assert.Equal(t, tt.budgets, budgets)
		})
	}

	t.Run("Unknown pool", func(t *testing.T) {
		err := cluster.UpdateProject(ctx, tx.Tx(), "p1", api.ProjectPut{Config: map[string]string{"limits.disk.pool.fast": "20B"}})
		require.NoError(t, err)

		_, err = limits.GetSpaceBudget(ctx, nil, tx, "p1", "missing")
		assert.True(t, api.StatusErrorCheck(err, http.StatusNotFound))
	})
}
