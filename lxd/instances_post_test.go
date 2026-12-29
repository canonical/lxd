package main

import (
	"context"
	"net/http"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/canonical/lxd/lxd/db"
	dbCluster "github.com/canonical/lxd/lxd/db/cluster"
	"github.com/canonical/lxd/shared/api"
)

func TestInstanceProfilesFromNames(t *testing.T) {
	tx, cleanup := db.NewTestClusterTx(t)
	defer cleanup()

	ctx := context.Background()

	_, err := dbCluster.CreateProfile(ctx, tx.Tx(), dbCluster.Profile{Project: api.ProjectDefaultName, Name: "extra"})
	require.NoError(t, err)

	profiles, err := instanceProfilesFromNames(ctx, tx, api.ProjectDefaultName, []string{"extra", "default"})
	require.NoError(t, err)
	require.Len(t, profiles, 2)
	assert.Equal(t, "extra", profiles[0].Name)
	assert.Equal(t, "default", profiles[1].Name)

	_, err = instanceProfilesFromNames(ctx, tx, api.ProjectDefaultName, []string{"default", "missing"})
	assert.ErrorContains(t, err, `Profile "missing" not found`)

	_, err = instanceProfilesFromNames(ctx, tx, api.ProjectDefaultName, []string{"default", "extra", "default"})
	assert.True(t, api.StatusErrorCheck(err, http.StatusBadRequest))

	// Duplicates are rejected before the profiles are loaded.
	_, err = instanceProfilesFromNames(ctx, tx, api.ProjectDefaultName, []string{"missing", "missing"})
	assert.True(t, api.StatusErrorCheck(err, http.StatusBadRequest))
}

func TestInstanceProfilesFromNamesProjectFeatures(t *testing.T) {
	tx, cleanup := db.NewTestClusterTx(t)
	defer cleanup()

	ctx := context.Background()

	for name, profiles := range map[string]string{"own": "true", "shared": "false"} {
		id, err := dbCluster.CreateProject(ctx, tx.Tx(), dbCluster.Project{Name: name})
		require.NoError(t, err)

		err = dbCluster.CreateProjectConfig(ctx, tx.Tx(), id, map[string]string{"features.profiles": profiles})
		require.NoError(t, err)
	}

	// A project without "features.profiles" uses the default project's profiles.
	profiles, err := instanceProfilesFromNames(ctx, tx, "shared", []string{"default"})
	require.NoError(t, err)
	require.Len(t, profiles, 1)
	assert.Equal(t, api.ProjectDefaultName, profiles[0].Project)

	// A project with "features.profiles" only uses its own profiles.
	_, err = instanceProfilesFromNames(ctx, tx, "own", []string{"default"})
	assert.ErrorContains(t, err, `Profile "default" not found in project "own"`)
}
