package project_test

import (
	"net/http"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/canonical/lxd/lxd/db"
	"github.com/canonical/lxd/lxd/instance/instancetype"
	"github.com/canonical/lxd/lxd/project"
	"github.com/canonical/lxd/shared/api"
)

// If there's no limit configured on the project, the check passes.
func TestAllowInstanceCreation_NotConfigured(t *testing.T) {
	tx, cleanup := db.NewTestClusterTx(t)
	defer cleanup()

	req := api.InstancesPost{
		Name: "c1",
		Type: api.InstanceTypeContainer,
	}
	err := project.AllowInstanceCreation(tx, "default", req)
	assert.NoError(t, err)
}

// If a limit is configured and the current number of instances is below it, the check passes.
func TestAllowInstanceCreation_Below(t *testing.T) {
	tx, cleanup := db.NewTestClusterTx(t)
	defer cleanup()

	_, err := tx.CreateProject(db.Project{
		Name: "p1",
		Config: map[string]string{
			"limits.containers": "5",
		},
	})
	require.NoError(t, err)

	_, err = tx.CreateInstance(db.Instance{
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

	err = project.AllowInstanceCreation(tx, "p1", req)
	assert.NoError(t, err)
}

// If a limit is configured and it matches the current number of instances, the
// check fails.
func TestAllowInstanceCreation_Above(t *testing.T) {
	tx, cleanup := db.NewTestClusterTx(t)
	defer cleanup()

	_, err := tx.CreateProject(db.Project{
		Name: "p1",
		Config: map[string]string{
			"limits.containers": "1",
		},
	})
	require.NoError(t, err)

	_, err = tx.CreateInstance(db.Instance{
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

	err = project.AllowInstanceCreation(tx, "p1", req)
	assert.EqualError(t, err, `Reached maximum number of instances of type "container" in project "p1"`)
}

// If a limit is configured, but for a different instance type, the check
// passes.
func TestAllowInstanceCreation_DifferentType(t *testing.T) {
	tx, cleanup := db.NewTestClusterTx(t)
	defer cleanup()

	_, err := tx.CreateProject(db.Project{
		Name: "p1",
		Config: map[string]string{
			"limits.containers": "1",
		},
	})
	require.NoError(t, err)

	_, err = tx.CreateInstance(db.Instance{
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

	err = project.AllowInstanceCreation(tx, "p1", req)
	assert.NoError(t, err)
}

// If the instance being updated is no longer present in the project (e.g. it
// was renamed or deleted concurrently), AllowInstanceUpdate must return a not
// found error instead of panicking.
func TestAllowInstanceUpdate_InstanceMissing(t *testing.T) {
	tx, cleanup := db.NewTestClusterTx(t)
	defer cleanup()

	_, err := tx.CreateProject(db.Project{
		Name:   "p1",
		Config: map[string]string{"restricted": "true"},
	})
	require.NoError(t, err)

	_, err = tx.CreateInstance(db.Instance{
		Project:      "p1",
		Name:         "c1-renamed",
		Type:         instancetype.Container,
		Architecture: 1,
		Node:         "none",
	})
	require.NoError(t, err)

	require.NotPanics(t, func() {
		err = project.AllowInstanceUpdate(tx, "p1", "c1", api.InstancePut{}, map[string]string{})
	})

	require.Error(t, err)
	require.True(t, api.StatusErrorCheck(err, http.StatusNotFound))
}

func setupRestrictedProfileProject(t *testing.T) (*db.ClusterTx, func()) {
	tx, cleanup := db.NewTestClusterTx(t)

	_, err := tx.CreateProject(db.Project{
		Name:   "p1",
		Config: map[string]string{"restricted": "true", "features.profiles": "true"},
	})
	require.NoError(t, err)

	_, err = tx.CreateProfile(db.Profile{Project: "p1", Name: "q"})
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
