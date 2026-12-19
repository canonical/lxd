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
