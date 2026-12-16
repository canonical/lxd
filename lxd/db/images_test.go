//go:build linux && cgo && !agent
// +build linux,cgo,!agent

package db_test

import (
	"fmt"
	"net/http"
	"testing"
	"time"

	"github.com/canonical/lxd/lxd/db"
	"github.com/canonical/lxd/shared/api"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestLocateImage(t *testing.T) {
	cluster, cleanup := db.NewTestCluster(t)
	defer cleanup()

	err := cluster.CreateImage(
		"default", "abc", "x.gz", 16, false, false, "amd64", time.Now(), time.Now(), map[string]string{}, "container")
	require.NoError(t, err)

	address, err := cluster.LocateImage("abc")
	require.NoError(t, err)
	assert.Equal(t, "", address)

	// Pretend that the function is being run on another node.
	cluster.NodeID(2)
	address, err = cluster.LocateImage("abc")
	require.NoError(t, err)
	assert.Equal(t, "0.0.0.0", address)

	// Pretend that the target node is down
	err = cluster.Transaction(func(tx *db.ClusterTx) error {
		return tx.SetNodeHeartbeat("0.0.0.0", time.Now().Add(-time.Minute))
	})
	require.NoError(t, err)

	address, err = cluster.LocateImage("abc")
	require.Equal(t, "", address)
	require.EqualError(t, err, "Image not available on any online node")
}

func TestImageExists(t *testing.T) {
	cluster, cleanup := db.NewTestCluster(t)
	defer cleanup()

	exists, err := cluster.ImageExists("default", "abc")
	require.NoError(t, err)

	assert.False(t, exists)

	err = cluster.CreateImage(
		"default", "abc", "x.gz", 16, false, false, "amd64", time.Now(), time.Now(), map[string]string{}, "container")
	require.NoError(t, err)

	exists, err = cluster.ImageExists("default", "abc")
	require.NoError(t, err)

	assert.True(t, exists)
}

func TestGetImage(t *testing.T) {
	cluster, cleanup := db.NewTestCluster(t)
	defer cleanup()
	project := "default"

	// public image with 'default' project
	err := cluster.CreateImage(project, "abcd1", "x.gz", 16, true, false, "amd64", time.Now(), time.Now(), map[string]string{}, "container")
	require.NoError(t, err)

	// 'public' is ignored if 'false'
	id, img, err := cluster.GetImage("a", db.ImageFilter{Project: &project})
	require.NoError(t, err)
	assert.Equal(t, img.Public, true)
	assert.NotEqual(t, id, -1)

	// non-public image with 'default' project
	err = cluster.CreateImage(project, "abcd2", "x.gz", 16, false, false, "amd64", time.Now(), time.Now(), map[string]string{}, "container")
	require.NoError(t, err)

	// empty project fails
	_, _, err = cluster.GetImage("a", db.ImageFilter{})
	require.Error(t, err)

	// 'public' is ignored if 'false', returning both entries
	_, _, err = cluster.GetImage("a", db.ImageFilter{Project: &project})
	require.Error(t, err)

	public := true
	id, img, err = cluster.GetImage("a", db.ImageFilter{Project: &project, Public: &public})
	require.NoError(t, err)
	assert.Equal(t, img.Public, true)
	assert.NotEqual(t, id, -1)
}

// Image property writes above the limit are refused, unless the image already stores as many properties.
func TestImagePropertiesLimit(t *testing.T) {
	cluster, cleanup := db.NewTestCluster(t)
	defer cleanup()

	properties := func(count int, value string) map[string]string {
		properties := make(map[string]string, count)
		for i := 0; i < count; i++ {
			properties[fmt.Sprintf("user.%d", i)] = value
		}

		return properties
	}

	err := cluster.CreateImage("default", "big", "x.gz", 16, false, false, "amd64", time.Now(), time.Now(), properties(1001, "x"), "container")
	assert.True(t, api.StatusErrorCheck(err, http.StatusBadRequest))

	// Properties with an empty value are stored too, so they count toward the limit.
	err = cluster.CreateImage("default", "empty", "x.gz", 16, false, false, "amd64", time.Now(), time.Now(), properties(1001, ""), "container")
	assert.True(t, api.StatusErrorCheck(err, http.StatusBadRequest))

	err = cluster.CreateImage("default", "abc", "x.gz", 16, false, false, "amd64", time.Now(), time.Now(), properties(1000, "x"), "container")
	require.NoError(t, err)

	project := "default"
	id, _, err := cluster.GetImage("abc", db.ImageFilter{Project: &project})
	require.NoError(t, err)

	err = cluster.UpdateImage(id, "x.gz", 16, false, false, "amd64", time.Now(), time.Now(), properties(1001, "x"), "", nil)
	assert.True(t, api.StatusErrorCheck(err, http.StatusBadRequest))

	// An image already storing more properties than the limit can be updated without growing.
	err = cluster.Transaction(func(tx *db.ClusterTx) error {
		_, err := tx.Tx().Exec("INSERT INTO images_properties (image_id, type, key, value) VALUES (?, 0, 'user.extra', 'x')", id)
		return err
	})
	require.NoError(t, err)

	err = cluster.UpdateImage(id, "x.gz", 16, false, false, "amd64", time.Now(), time.Now(), properties(1001, "x"), "", nil)
	require.NoError(t, err)

	err = cluster.UpdateImage(id, "x.gz", 16, false, false, "amd64", time.Now(), time.Now(), properties(1002, "x"), "", nil)
	assert.True(t, api.StatusErrorCheck(err, http.StatusBadRequest))
}
