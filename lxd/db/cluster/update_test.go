package cluster

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"testing"
	"time"

	"github.com/mattn/go-sqlite3"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/canonical/lxd/lxd/db/query"
	"github.com/canonical/lxd/lxd/identity"
	"github.com/canonical/lxd/shared"
	"github.com/canonical/lxd/shared/api"
	"github.com/canonical/lxd/shared/osarch"
)

func TestUpdateFromV0(t *testing.T) {
	schema := Schema()
	db, err := schema.ExerciseUpdate(1, nil)
	require.NoError(t, err)

	stmt := "INSERT INTO nodes VALUES (1, 'foo', 'blah', '1.2.3.4:666', 1, 32, ?, 0)"
	_, err = db.Exec(stmt, time.Now())
	require.NoError(t, err)

	// Unique constraint on name
	stmt = "INSERT INTO nodes VALUES (2, 'foo', 'gosh', '5.6.7.8:666', 5, 20, ?, 0)"
	_, err = db.Exec(stmt, time.Now())
	require.Error(t, err)

	// Unique constraint on address
	stmt = "INSERT INTO nodes VALUES (3, 'bar', 'gasp', '1.2.3.4:666', 9, 11, ?, 0)"
	_, err = db.Exec(stmt, time.Now())
	require.Error(t, err)
	var sqliteErr sqlite3.Error
	require.ErrorAs(t, err, &sqliteErr)
	require.Equal(t, sqlite3.ErrConstraintUnique, sqliteErr.ExtendedCode)
}

func TestUpdateFromV1_Certificates(t *testing.T) {
	schema := Schema()
	db, err := schema.ExerciseUpdate(2, nil)
	require.NoError(t, err)

	_, err = db.Exec("INSERT INTO certificates VALUES (1, 'abcd:efgh', 1, 'foo', 'FOO')")
	require.NoError(t, err)

	// Unique constraint on fingerprint.
	_, err = db.Exec("INSERT INTO certificates VALUES (2, 'abcd:efgh', 2, 'bar', 'BAR')")
	require.Error(t, err)
}

func TestUpdateFromV1_Config(t *testing.T) {
	schema := Schema()
	db, err := schema.ExerciseUpdate(2, nil)
	require.NoError(t, err)

	_, err = db.Exec("INSERT INTO config VALUES (1, 'foo', 'blah')")
	require.NoError(t, err)

	// Unique constraint on key.
	_, err = db.Exec("INSERT INTO config VALUES (2, 'foo', 'gosh')")
	require.Error(t, err)
}

func TestUpdateFromV1_Containers(t *testing.T) {
	schema := Schema()
	db, err := schema.ExerciseUpdate(2, nil)
	require.NoError(t, err)

	_, err = db.Exec("INSERT INTO nodes VALUES (1, 'one', '', '1.1.1.1', 666, 999, ?, 0)", time.Now())
	require.NoError(t, err)

	_, err = db.Exec("INSERT INTO nodes VALUES (2, 'two', '', '2.2.2.2', 666, 999, ?, 0)", time.Now())
	require.NoError(t, err)

	_, err = db.Exec(`
INSERT INTO containers VALUES (1, 1, 'jammy', 1, 1, 0, ?, 0, ?, 'Jammy Jellyfish')
`, time.Now(), time.Now())
	require.NoError(t, err)

	// Unique constraint on name
	_, err = db.Exec(`
INSERT INTO containers VALUES (2, 2, 'jammy', 2, 2, 1, ?, 1, ?, 'Ubuntu LTS')
`, time.Now(), time.Now())
	require.Error(t, err)

	// Cascading delete
	_, err = db.Exec("INSERT INTO containers_config VALUES (1, 1, 'thekey', 'thevalue')")
	require.NoError(t, err)
	_, err = db.Exec("DELETE FROM containers")
	require.NoError(t, err)
	result, err := db.Exec("DELETE FROM containers_config")
	require.NoError(t, err)
	n, err := result.RowsAffected()
	require.NoError(t, err)
	assert.Equal(t, int64(0), n) // The row was already deleted by the previous query
}

func TestUpdateFromV1_Network(t *testing.T) {
	schema := Schema()
	db, err := schema.ExerciseUpdate(2, nil)
	require.NoError(t, err)

	_, err = db.Exec("INSERT INTO networks VALUES (1, 'foo', 'blah', 1)")
	require.NoError(t, err)

	// Unique constraint on name.
	_, err = db.Exec("INSERT INTO networks VALUES (2, 'foo', 'gosh', 1)")
	require.Error(t, err)
}

func TestUpdateFromV1_ConfigTables(t *testing.T) {
	testConfigTable(t, "networks", func(db *sql.DB) {
		_, err := db.Exec("INSERT INTO networks VALUES (1, 'foo', 'blah', 1)")
		require.NoError(t, err)
	})
	testConfigTable(t, "storage_pools", func(db *sql.DB) {
		_, err := db.Exec("INSERT INTO storage_pools VALUES (1, 'default', 'dir', '')")
		require.NoError(t, err)
	})
}

func testConfigTable(t *testing.T, table string, setup func(db *sql.DB)) {
	schema := Schema()
	db, err := schema.ExerciseUpdate(2, nil)
	require.NoError(t, err)

	_, err = db.Exec("INSERT INTO nodes VALUES (1, 'one', '', '1.1.1.1', 666, 999, ?, 0)", time.Now())
	require.NoError(t, err)

	_, err = db.Exec("INSERT INTO nodes VALUES (2, 'two', '', '2.2.2.2', 666, 999, ?, 0)", time.Now())
	require.NoError(t, err)

	stmt := func(format string) string {
		return fmt.Sprintf(format, table)
	}

	setup(db)

	_, err = db.Exec(stmt("INSERT INTO %s_config VALUES (1, 1, 1, 'bar', 'baz')"))
	require.NoError(t, err)

	// Unique constraint on <entity>_id/node_id/key.
	_, err = db.Exec(stmt("INSERT INTO %s_config VALUES (2, 1, 1, 'bar', 'egg')"))
	require.Error(t, err)
	_, err = db.Exec(stmt("INSERT INTO %s_config VALUES (3, 1, 2, 'bar', 'egg')"))
	require.NoError(t, err)

	// Reference constraint on <entity>_id.
	_, err = db.Exec(stmt("INSERT INTO %s_config VALUES (4, 2, 1, 'fuz', 'buz')"))
	require.Error(t, err)

	// Reference constraint on node_id.
	_, err = db.Exec(stmt("INSERT INTO %s_config VALUES (5, 1, 3, 'fuz', 'buz')"))
	require.Error(t, err)

	// Cascade deletes on node_id
	result, err := db.Exec("DELETE FROM nodes WHERE id=2")
	require.NoError(t, err)
	n, err := result.RowsAffected()
	require.NoError(t, err)
	assert.Equal(t, int64(1), n)
	result, err = db.Exec(stmt("UPDATE %s_config SET value='yuk'"))
	require.NoError(t, err)
	n, err = result.RowsAffected()
	require.NoError(t, err)
	assert.Equal(t, int64(1), n) // Only one row was affected, since the other got deleted

	// Cascade deletes on <entity>_id
	result, err = db.Exec(stmt("DELETE FROM %s"))
	require.NoError(t, err)
	n, err = result.RowsAffected()
	require.NoError(t, err)
	assert.Equal(t, int64(1), n)
	result, err = db.Exec(stmt("DELETE FROM %s_config"))
	require.NoError(t, err)
	n, err = result.RowsAffected()
	require.NoError(t, err)
	assert.Equal(t, int64(0), n) // The row was already deleted by the previous query
}

func TestUpdateFromV2(t *testing.T) {
	schema := Schema()
	db, err := schema.ExerciseUpdate(3, nil)
	require.NoError(t, err)

	_, err = db.Exec("INSERT INTO nodes VALUES (1, 'one', '', '1.1.1.1', 666, 999, ?, 0)", time.Now())
	require.NoError(t, err)

	_, err = db.Exec("INSERT INTO operations VALUES (1, 'abcd', 1)")
	require.NoError(t, err)

	// Unique constraint on uuid
	_, err = db.Exec("INSERT INTO operations VALUES (2, 'abcd', 1)")
	require.Error(t, err)

	// Cascade delete on node_id
	_, err = db.Exec("DELETE FROM nodes")
	require.NoError(t, err)
	result, err := db.Exec("DELETE FROM operations")
	require.NoError(t, err)
	n, err := result.RowsAffected()
	require.NoError(t, err)
	assert.Equal(t, int64(0), n)
}

func TestUpdateFromV3(t *testing.T) {
	schema := Schema()
	db, err := schema.ExerciseUpdate(4, nil)
	require.NoError(t, err)

	_, err = db.Exec("INSERT INTO nodes VALUES (1, 'c1', '', '1.1.1.1', 666, 999, ?, 0)", time.Now())
	require.NoError(t, err)

	_, err = db.Exec("INSERT INTO storage_pools VALUES (1, 'p1', 'zfs', '', 0)")
	require.NoError(t, err)

	_, err = db.Exec("INSERT INTO storage_pools_nodes VALUES (1, 1, 1)")
	require.NoError(t, err)

	// Unique constraint on storage_pool_id/node_id
	_, err = db.Exec("INSERT INTO storage_pools_nodes VALUES (1, 1, 1)")
	require.Error(t, err)
}

func TestUpdateFromV5(t *testing.T) {
	schema := Schema()
	db, err := schema.ExerciseUpdate(6, func(db *sql.DB) {
		// Create two nodes.
		_, err := db.Exec(
			"INSERT INTO nodes VALUES (1, 'n1', '', '1.2.3.4:666', 1, 32, ?, 0)",
			time.Now())
		require.NoError(t, err)
		_, err = db.Exec(
			"INSERT INTO nodes VALUES (2, 'n2', '', '5.6.7.8:666', 1, 32, ?, 0)",
			time.Now())
		require.NoError(t, err)

		// Create a pool p1 of type zfs.
		_, err = db.Exec("INSERT INTO storage_pools VALUES (1, 'p1', 'zfs', '', 0)")
		require.NoError(t, err)

		// Create a pool p2 of type ceph.
		_, err = db.Exec("INSERT INTO storage_pools VALUES (2, 'p2', 'ceph', '', 0)")

		// Create a volume v1 on pool p1, associated with n1 and a config.
		require.NoError(t, err)
		_, err = db.Exec("INSERT INTO storage_volumes VALUES (1, 'v1', 1, 1, 1, '')")
		require.NoError(t, err)
		_, err = db.Exec("INSERT INTO storage_volumes_config VALUES (1, 1, 'k', 'v')")
		require.NoError(t, err)

		// Create a volume v1 on pool p2, associated with n1 and a config.
		require.NoError(t, err)
		_, err = db.Exec("INSERT INTO storage_volumes VALUES (2, 'v1', 2, 1, 1, '')")
		require.NoError(t, err)
		_, err = db.Exec("INSERT INTO storage_volumes_config VALUES (2, 2, 'k', 'v')")
		require.NoError(t, err)

		// Create a volume v2 on pool p2, associated with n2 and no config.
		require.NoError(t, err)
		_, err = db.Exec("INSERT INTO storage_volumes VALUES (3, 'v2', 2, 2, 1, '')")
		require.NoError(t, err)
	})
	require.NoError(t, err)

	// Check that a volume row for n2 was added for v1 on p2.
	tx, err := db.Begin()
	require.NoError(t, err)
	defer func() { _ = tx.Rollback() }()
	nodeIDs, err := query.SelectIntegers(context.Background(), tx, `
SELECT node_id FROM storage_volumes WHERE storage_pool_id=2 AND name='v1' ORDER BY node_id
`)
	require.NoError(t, err)
	require.Equal(t, []int{1, 2}, nodeIDs)

	// Check that a volume row for n1 was added for v2 on p2.
	nodeIDs, err = query.SelectIntegers(context.Background(), tx, `
SELECT node_id FROM storage_volumes WHERE storage_pool_id=2 AND name='v2' ORDER BY node_id
`)
	require.NoError(t, err)
	require.Equal(t, []int{1, 2}, nodeIDs)

	// Check that the config for volume v1 on p2 was duplicated.
	volumeIDs, err := query.SelectIntegers(context.Background(), tx, `
SELECT id FROM storage_volumes WHERE storage_pool_id=2 AND name='v1' ORDER BY id
`)
	require.NoError(t, err)
	require.Equal(t, []int{2, 4}, volumeIDs)
	config1, err := query.SelectConfig(context.Background(), tx, "storage_volumes_config", "storage_volume_id=?", volumeIDs[0])
	require.NoError(t, err)
	config2, err := query.SelectConfig(context.Background(), tx, "storage_volumes_config", "storage_volume_id=?", volumeIDs[1])
	require.NoError(t, err)
	require.Equal(t, config1, config2)
}

func TestUpdateFromV6(t *testing.T) {
	schema := Schema()
	db, err := schema.ExerciseUpdate(7, func(db *sql.DB) {
		// Create two nodes.
		_, err := db.Exec(
			"INSERT INTO nodes VALUES (1, 'n1', '', '1.2.3.4:666', 1, 32, ?, 0)",
			time.Now())
		require.NoError(t, err)
		_, err = db.Exec(
			"INSERT INTO nodes VALUES (2, 'n2', '', '5.6.7.8:666', 1, 32, ?, 0)",
			time.Now())
		require.NoError(t, err)

		// Create a pool p1 of type zfs.
		_, err = db.Exec("INSERT INTO storage_pools VALUES (1, 'p1', 'zfs', '', 0)")
		require.NoError(t, err)

		// Create a pool p2 of type zfs.
		_, err = db.Exec("INSERT INTO storage_pools VALUES (2, 'p2', 'zfs', '', 0)")
		require.NoError(t, err)

		// Create a zfs.pool_name config for p1.
		_, err = db.Exec(`
INSERT INTO storage_pools_config(storage_pool_id, node_id, key, value)
  VALUES(1, NULL, 'zfs.pool_name', 'my-pool')
`)
		require.NoError(t, err)

		// Create a zfs.clone_copy config for p2.
		_, err = db.Exec(`
INSERT INTO storage_pools_config(storage_pool_id, node_id, key, value)
  VALUES(2, NULL, 'zfs.clone_copy', 'true')
`)
		require.NoError(t, err)
	})
	require.NoError(t, err)

	tx, err := db.Begin()
	require.NoError(t, err)
	defer func() { _ = tx.Rollback() }()

	// Check the zfs.pool_name config is now node-specific.
	for _, nodeID := range []int{1, 2} {
		config, err := query.SelectConfig(context.Background(),
			tx, "storage_pools_config", "storage_pool_id=1 AND node_id=?", nodeID)
		require.NoError(t, err)
		assert.Equal(t, map[string]string{"zfs.pool_name": "my-pool"}, config)
	}

	// Check the zfs.clone_copy is still global
	config, err := query.SelectConfig(context.Background(),
		tx, "storage_pools_config", "storage_pool_id=2 AND node_id IS NULL")
	require.NoError(t, err)
	assert.Equal(t, map[string]string{"zfs.clone_copy": "true"}, config)
}

func TestUpdateFromV9(t *testing.T) {
	schema := Schema()
	db, err := schema.ExerciseUpdate(10, func(db *sql.DB) {
		// Create a node.
		_, err := db.Exec(
			"INSERT INTO nodes VALUES (1, 'n1', '', '1.2.3.4:666', 1, 32, ?, 0)",
			time.Now())
		require.NoError(t, err)

		// Create an operation.
		_, err = db.Exec("INSERT INTO operations VALUES (1, 'op1', 1)")
		require.NoError(t, err)
	})
	require.NoError(t, err)

	// Check that a type column has been added and that existing rows get type 0.
	tx, err := db.Begin()
	require.NoError(t, err)

	defer func() { _ = tx.Rollback() }()

	types, err := query.SelectIntegers(context.Background(), tx, `SELECT type FROM operations`)
	require.NoError(t, err)
	require.Equal(t, []int{0}, types)
}

func TestUpdateFromV11(t *testing.T) {
	schema := Schema()
	db, err := schema.ExerciseUpdate(12, func(db *sql.DB) {
		// Insert a node.
		_, err := db.Exec(
			"INSERT INTO nodes VALUES (1, 'n1', '', '1.2.3.4:666', 1, 32, ?, 0)",
			time.Now())
		require.NoError(t, err)

		// Insert a container.
		_, err = db.Exec(`
INSERT INTO containers VALUES (1, 1, 'bionic', 1, 1, 0, ?, 0, ?, 'Bionic Beaver')
`, time.Now(), time.Now())
		require.NoError(t, err)

		// Insert an image.
		_, err = db.Exec(`
INSERT INTO images VALUES (1, 'abcd', 'img.tgz', 123, 0, 0, NULL, NULL, ?, 0, NULL, 0)
`, time.Now())
		require.NoError(t, err)

		// Insert an image alias.
		_, err = db.Exec(`
INSERT INTO images_aliases VALUES (1, 'my-img', 1, NULL)
`, time.Now())
		require.NoError(t, err)

		// Insert some profiles.
		_, err = db.Exec(`
INSERT INTO profiles VALUES (1, 'default', NULL);
INSERT INTO profiles VALUES(2, 'users', '');
INSERT INTO profiles_config VALUES(2, 2, 'boot.autostart', 'false');
INSERT INTO profiles_config VALUES(3, 2, 'limits.cpu.allowance', '50%');
INSERT INTO profiles_devices VALUES(1, 1, 'eth0', 1);
INSERT INTO profiles_devices VALUES(2, 1, 'root', 1);
INSERT INTO profiles_devices_config VALUES(1, 1, 'nictype', 'bridged');
INSERT INTO profiles_devices_config VALUES(2, 1, 'parent', 'lxdbr0');
INSERT INTO profiles_devices_config VALUES(3, 2, 'path', '/');
INSERT INTO profiles_devices_config VALUES(4, 2, 'pool', 'default');
`, time.Now())
		require.NoError(t, err)
	})
	require.NoError(t, err)

	tx, err := db.Begin()
	require.NoError(t, err)

	defer func() { _ = tx.Rollback() }()

	// Check that a project_id column has been added to the various talbles
	// and that existing rows default to 1 (the ID of the default project).
	for _, table := range []string{"containers", "images", "images_aliases"} {
		count, err := query.Count(context.Background(), tx, table, "")
		require.NoError(t, err)
		assert.Equal(t, 1, count)

		stmt := "SELECT project_id FROM " + table
		ids, err := query.SelectIntegers(context.Background(), tx, stmt)
		require.NoError(t, err)
		assert.Equal(t, []int{1}, ids)
	}

	// Create a new project.
	_, err = tx.Exec(`
INSERT INTO projects (id, name, description) VALUES (2, 'staging', 'Staging environment')`)
	require.NoError(t, err)

	// Check that it's possible to have two containers with the same name
	// as long as they are in different projects.
	_, err = tx.Exec(`
INSERT INTO containers VALUES (2, 1, 'xenial', 1, 1, 0, ?, 0, ?, 'Xenial Xerus', 1)
`, time.Now(), time.Now())
	require.NoError(t, err)

	_, err = tx.Exec(`
INSERT INTO containers VALUES (3, 1, 'xenial', 1, 1, 0, ?, 0, ?, 'Xenial Xerus', 2)
`, time.Now(), time.Now())
	require.NoError(t, err)

	// Check that it's not possible to have two containers with the same name
	// in the same project.

	_, err = tx.Exec(`
INSERT INTO containers VALUES (4, 1, 'xenial', 1, 1, 0, ?, 0, ?, 'Xenial Xerus', 1)
`, time.Now(), time.Now())
	assert.EqualError(t, err, "UNIQUE constraint failed: containers.project_id, containers.name")
}

func TestUpdateFromV14(t *testing.T) {
	schema := Schema()
	db, err := schema.ExerciseUpdate(15, func(db *sql.DB) {
		// Insert a node.
		_, err := db.Exec(
			"INSERT INTO nodes VALUES (1, 'n1', '', '1.2.3.4:666', 1, 32, ?, 0)",
			time.Now())
		require.NoError(t, err)

		// Insert a container.
		_, err = db.Exec(`
INSERT INTO containers VALUES (1, 1, 'eoan', 1, 1, 0, ?, 0, ?, 'Eoan Ermine', 1, NULL)
`, time.Now(), time.Now())
		require.NoError(t, err)
	})

	require.NoError(t, err)

	tx, err := db.Begin()
	require.NoError(t, err)

	defer func() { _ = tx.Rollback() }()

	// Check that the new instances table can be queried.
	count, err := query.Count(context.Background(), tx, "instances", "")
	require.NoError(t, err)
	assert.Equal(t, 1, count)
}

func TestUpdateFromV15(t *testing.T) {
	schema := Schema()
	db, err := schema.ExerciseUpdate(16, func(db *sql.DB) {
		// Insert a node.
		_, err := db.Exec(
			"INSERT INTO nodes VALUES (1, 'n1', '', '1.2.3.4:666', 1, 32, ?, 0)",
			time.Now())
		require.NoError(t, err)

		// Insert an instance.
		_, err = db.Exec(`
INSERT INTO instances VALUES (1, 1, 'eoan', 2, 0, 0, ?, 0, ?, NULL, 1, ?)
`, time.Now(), time.Now(), time.Now())
		require.NoError(t, err)
		_, err = db.Exec("INSERT INTO instances_config VALUES (1, 1, 'key', 'value2')")
		require.NoError(t, err)
		_, err = db.Exec("INSERT INTO instances_devices VALUES (1, 1, 'dev', 0)")
		require.NoError(t, err)
		_, err = db.Exec("INSERT INTO instances_devices_config VALUES (1, 1, 'k', 'v')")
		require.NoError(t, err)

		// Insert an instance snapshot.
		expiryDate := time.Date(2019, 8, 14, 11, 9, 0, 0, time.UTC)
		_, err = db.Exec(`
INSERT INTO instances VALUES (2, 1, 'eoan/snap', 2, 1, 0, ?, 0, ?, 'Eoan Ermine Snapshot', 1, ?)
`, time.Now(), time.Now(), expiryDate)
		require.NoError(t, err)
		_, err = db.Exec("INSERT INTO instances_config VALUES (2, 2, 'key', 'value1')")
		require.NoError(t, err)
		_, err = db.Exec("INSERT INTO instances_devices VALUES (2, 2, 'dev', 0)")
		require.NoError(t, err)
		_, err = db.Exec("INSERT INTO instances_devices_config VALUES (2, 2, 'k', 'v')")
		require.NoError(t, err)
	})

	require.NoError(t, err)

	tx, err := db.Begin()
	require.NoError(t, err)

	defer func() { _ = tx.Rollback() }()

	// Check that snapshots were migrated to the new tables.
	count, err := query.Count(context.Background(), tx, "instances", "")
	require.NoError(t, err)
	assert.Equal(t, 1, count)

	count, err = query.Count(context.Background(), tx, "instances_config", "")
	require.NoError(t, err)
	assert.Equal(t, 1, count)

	count, err = query.Count(context.Background(), tx, "instances_devices", "")
	require.NoError(t, err)
	assert.Equal(t, 1, count)

	count, err = query.Count(context.Background(), tx, "instances_devices_config", "")
	require.NoError(t, err)
	assert.Equal(t, 1, count)

	count, err = query.Count(context.Background(), tx, "instances_snapshots", "")
	require.NoError(t, err)
	assert.Equal(t, 1, count)

	count, err = query.Count(context.Background(), tx, "instances_snapshots_config", "")
	require.NoError(t, err)
	assert.Equal(t, 1, count)

	count, err = query.Count(context.Background(), tx, "instances_snapshots_devices", "")
	require.NoError(t, err)
	assert.Equal(t, 1, count)

	count, err = query.Count(context.Background(), tx, "instances_snapshots_devices_config", "")
	require.NoError(t, err)
	assert.Equal(t, 1, count)

	config, err := query.SelectConfig(context.Background(), tx, "instances_config", "id = 1")
	require.NoError(t, err)
	assert.Equal(t, map[string]string{"key": "value2"}, config)

	config, err = query.SelectConfig(context.Background(), tx, "instances_snapshots_config", "id = 1")
	require.NoError(t, err)
	assert.Equal(t, map[string]string{"key": "value1"}, config)

	config, err = query.SelectConfig(context.Background(), tx, "instances_devices_config", "id = 1")
	require.NoError(t, err)
	assert.Equal(t, map[string]string{"k": "v"}, config)

	config, err = query.SelectConfig(context.Background(), tx, "instances_snapshots_devices_config", "id = 1")
	require.NoError(t, err)
	assert.Equal(t, map[string]string{"k": "v"}, config)
}

func TestUpdateFromV19(t *testing.T) {
	schema := Schema()
	db, err := schema.ExerciseUpdate(20, func(db *sql.DB) {
		// Insert a node.
		_, err := db.Exec(
			"INSERT INTO nodes VALUES (1, 'n1', '', '1.2.3.4:666', 1, 32, ?, 0)",
			time.Now())
		require.NoError(t, err)
	})
	require.NoError(t, err)
	defer func() { _ = db.Close() }()

	expectedArch, err := osarch.ArchitectureGetLocalID()
	require.NoError(t, err)

	row := db.QueryRow("SELECT arch FROM nodes")
	arch := 0
	err = row.Scan(&arch)
	require.NoError(t, err)

	assert.Equal(t, expectedArch, arch)

	// Trying to create a row without specififying the architecture results
	// in an error.
	_, err = db.Exec(`
INSERT INTO nodes(id, name, description, address, schema, api_extensions, heartbeat, pending)
VALUES (2, 'n2', '', '2.2.3.4:666', 1, 32, ?, 0)`, time.Now())
	if err == nil {
		t.Fatal("expected insertion to fail")
	}

	sqliteErr, ok := err.(sqlite3.Error)
	require.True(t, ok)
	assert.Equal(t, sqliteErr.Code, sqlite3.ErrConstraint)
}

func TestUpdateFromV25(t *testing.T) {
	schema := Schema()
	db, err := schema.ExerciseUpdate(26, func(db *sql.DB) {
		// Insert a node.
		_, err := db.Exec(
			"INSERT INTO nodes VALUES (1, 'n1', '', '1.2.3.4:666', 1, 32, ?, 0, 1)",
			time.Now())
		require.NoError(t, err)

		// Insert a pool
		_, err = db.Exec("INSERT INTO storage_pools VALUES (1, 'p1', 'zfs', '', 0)")
		require.NoError(t, err)

		// Create a volume v1 on pool p1, associated with n1 and a config.
		_, err = db.Exec("INSERT INTO storage_volumes VALUES (1, 'v1', 1, 1, 1, '', 0, 1)")
		require.NoError(t, err)
		_, err = db.Exec("INSERT INTO storage_volumes_config VALUES (1, 1, 'k', 'v')")
		require.NoError(t, err)

		// Create a snapshot v1/snap0 with a config.
		_, err = db.Exec("INSERT INTO storage_volumes VALUES (2, 'v1/snap0', 1, 1, 1, '', 1, 1)")
		require.NoError(t, err)
		_, err = db.Exec("INSERT INTO storage_volumes_config VALUES (2, 2, 'k', 'v-old')")
		require.NoError(t, err)
	})
	require.NoError(t, err)
	defer func() { _ = db.Close() }()

	tx, err := db.Begin()
	require.NoError(t, err)

	defer func() { _ = tx.Rollback() }()

	// Check that regular volumes were kept.
	count, err := query.Count(context.Background(), tx, "storage_volumes", "")
	require.NoError(t, err)
	assert.Equal(t, 1, count)
	count, err = query.Count(context.Background(), tx, "storage_volumes_config", "")
	require.NoError(t, err)
	assert.Equal(t, 1, count)

	// Check that volume snapshots were migrated.
	count, err = query.Count(context.Background(), tx, "storage_volumes_snapshots", "")
	require.NoError(t, err)
	assert.Equal(t, 1, count)

	config, err := query.SelectConfig(context.Background(), tx, "storage_volumes_snapshots_config", "")
	require.NoError(t, err)
	assert.Len(t, config, 1)
	assert.Equal(t, "v-old", config["k"])
}

func TestUpdateFromV26_WithoutVolumes(t *testing.T) {
	schema := Schema()
	db, err := schema.ExerciseUpdate(27, func(_ *sql.DB) {})
	require.NoError(t, err)
	defer func() { _ = db.Close() }()
}

func TestUpdateFromV26_WithVolumes(t *testing.T) {
	schema := Schema()
	db, err := schema.ExerciseUpdate(27, func(db *sql.DB) {
		// Insert a node.
		_, err := db.Exec(
			"INSERT INTO nodes VALUES (1, 'n1', '', '1.2.3.4:666', 1, 32, ?, 0, 1)",
			time.Now())
		require.NoError(t, err)

		// Insert a pool
		_, err = db.Exec("INSERT INTO storage_pools VALUES (1, 'p1', 'zfs', '', 0)")
		require.NoError(t, err)

		// Create a volume v1 on pool p1
		_, err = db.Exec("INSERT INTO storage_volumes VALUES (1, 'v1', 1, 1, 1, '', 1)")
		require.NoError(t, err)

		// Create a snapshot snap0.
		_, err = db.Exec("INSERT INTO storage_volumes_snapshots VALUES (2, 1, 'snap0', '')")
		require.NoError(t, err)

		// Mess up the sqlite_sequence value.
		_, err = db.Exec("UPDATE sqlite_sequence SET seq = 1 WHERE name = 'storage_volumes'")
		require.NoError(t, err)
	})
	require.NoError(t, err)
	defer func() { _ = db.Close() }()

	tx, err := db.Begin()
	require.NoError(t, err)

	defer func() { _ = tx.Rollback() }()
	ids, err := query.SelectIntegers(context.Background(), tx, "SELECT seq FROM sqlite_sequence WHERE name = 'storage_volumes'")
	require.NoError(t, err)

	assert.Equal(t, 2, ids[0])
}

func TestUpdateFromV34(t *testing.T) {
	schema := Schema()
	db, err := schema.ExerciseUpdate(35, func(db *sql.DB) {
		// Insert two nodes.
		_, err := db.Exec(
			"INSERT INTO nodes VALUES (1, 'n1', '', '1.2.3.4:666', 1, 32, ?, 0, 1, NULL)",
			time.Now())
		require.NoError(t, err)

		_, err = db.Exec(
			"INSERT INTO nodes VALUES (2, 'n2', '', '5.6.7.8:666', 1, 32, ?, 0, 1, NULL)",
			time.Now())
		require.NoError(t, err)

		// Insert a storage pool.
		_, err = db.Exec("INSERT INTO storage_pools VALUES (1, 'p1', 'ceph', NULL, 0)")
		require.NoError(t, err)

		// Create two rows for the same volume on different nodes.
		_, err = db.Exec("INSERT INTO storage_volumes VALUES (1, 'v1', 1, 1, 1, NULL, 1, 0)")
		require.NoError(t, err)

		_, err = db.Exec("INSERT INTO storage_volumes VALUES (2, 'v1', 1, 2, 1, NULL, 1, 0)")
		require.NoError(t, err)
	})
	require.NoError(t, err)
	defer func() { _ = db.Close() }()

	tx, err := db.Begin()
	require.NoError(t, err)
	defer func() { _ = tx.Rollback() }()

	// Only one volume is left and it's node ID is set to NULL.
	count, err := query.Count(context.Background(), tx, "storage_volumes", "")
	require.NoError(t, err)

	assert.Equal(t, 1, count)

	row := tx.QueryRow("SELECT id, node_id FROM storage_volumes")
	var id int
	var nodeID any
	require.NoError(t, row.Scan(&id, &nodeID))
	assert.Equal(t, 2, id)
	assert.Nil(t, nodeID)
}

func TestUpdateFromV69(t *testing.T) {
	c1 := string(shared.TestingKeyPair().PublicKey())
	c2 := string(shared.TestingAltKeyPair().PublicKey())

	schema := Schema()
	db, err := schema.ExerciseUpdate(70, func(db *sql.DB) {
		_, err := db.Exec(`
INSERT INTO certificates (fingerprint, type, name, certificate, restricted) VALUES ('eeef45f0570ce713864c86ec60c8d88f60b4844d3a8849b262c77cb18e88394d', 1, 'restricted-client', ?, 1);
INSERT INTO certificates (fingerprint, type, name, certificate, restricted) VALUES ('86ec60c8d88f60b4844d3a8849b262c77cb18e88394deeef45f0570ce713864c', 1, 'unrestricted-client', ?, 0);
INSERT INTO certificates (fingerprint, type, name, certificate, restricted) VALUES ('49b262c77cb18e88394d8e6ec60c8d8eef45f0570ce713864c8f60b4844d3a88', 2, 'server', ?, 0);
INSERT INTO certificates (fingerprint, type, name, certificate, restricted) VALUES ('60c8d8eef45f0570ce713864c8f60b4844d3a8849b262c77cb18e88394d8e6ec', 3, 'metrics', ?, 1);
INSERT INTO certificates (fingerprint, type, name, certificate, restricted) VALUES ('47c88da8fd0cb9a8d44768a445e6c27aee44e078ce74cbaec0726de427bac056', 3, 'metrics', ?, 0);
INSERT INTO projects (name, description) VALUES ('p1', '');
INSERT INTO projects (name, description) VALUES ('p2', '');
INSERT INTO projects (name, description) VALUES ('p3', '');
INSERT INTO certificates_projects (certificate_id, project_id) VALUES (1, 2);
INSERT INTO certificates_projects (certificate_id, project_id) VALUES (1, 3);
INSERT INTO certificates_projects (certificate_id, project_id) VALUES (1, 4);
`, c1, c2, c1, c2, c2)
		require.NoError(t, err)
	})
	require.NoError(t, err)

	getTLSIdentityByFingerprint := func(fingerprint string) IdentitiesRow {
		identity := IdentitiesRow{}
		row := db.QueryRow(`SELECT id, auth_method, type, identifier, name, metadata FROM identities WHERE auth_method = ? AND identifier = ?`, AuthMethod(api.AuthenticationMethodTLS), fingerprint)
		require.NoError(t, row.Err())
		err = row.Scan(&identity.ID, &identity.AuthMethod, &identity.Type, &identity.Identifier, &identity.Name, &identity.Metadata)
		require.NoError(t, row.Err())
		return identity
	}

	identity := getTLSIdentityByFingerprint("eeef45f0570ce713864c86ec60c8d88f60b4844d3a8849b262c77cb18e88394d")
	assert.Equal(t, api.IdentityTypeCertificateClientRestricted, string(identity.Type))
	assert.Equal(t, "restricted-client", identity.Name)
	var metadata map[string]string
	err = json.Unmarshal([]byte(identity.Metadata), &metadata)
	require.NoError(t, err)
	assert.Equal(t, c1, metadata["cert"])

	rows, err := db.Query(`SELECT projects.name FROM identities_projects JOIN projects ON identities_projects.project_id = projects.id WHERE identity_id = ?`, identity.ID)
	require.NoError(t, err)
	var projectNames []string
	for rows.Next() {
		var projectName string
		err = rows.Scan(&projectName)
		require.NoError(t, err)
		projectNames = append(projectNames, projectName)
	}

	assert.ElementsMatch(t, []string{"p1", "p2", "p3"}, projectNames)

	identity = getTLSIdentityByFingerprint("86ec60c8d88f60b4844d3a8849b262c77cb18e88394deeef45f0570ce713864c")
	assert.Equal(t, api.IdentityTypeCertificateClientUnrestricted, string(identity.Type))
	assert.Equal(t, "unrestricted-client", identity.Name)
	err = json.Unmarshal([]byte(identity.Metadata), &metadata)
	require.NoError(t, err)
	assert.Equal(t, c2, metadata["cert"])

	identity = getTLSIdentityByFingerprint("49b262c77cb18e88394d8e6ec60c8d8eef45f0570ce713864c8f60b4844d3a88")
	assert.Equal(t, api.IdentityTypeCertificateServer, string(identity.Type))
	assert.Equal(t, "server", identity.Name)
	err = json.Unmarshal([]byte(identity.Metadata), &metadata)
	require.NoError(t, err)
	assert.Equal(t, c1, metadata["cert"])

	identity = getTLSIdentityByFingerprint("60c8d8eef45f0570ce713864c8f60b4844d3a8849b262c77cb18e88394d8e6ec")
	assert.Equal(t, api.IdentityTypeCertificateMetricsRestricted, string(identity.Type))
	assert.Equal(t, "metrics", identity.Name)
	err = json.Unmarshal([]byte(identity.Metadata), &metadata)
	require.NoError(t, err)
	assert.Equal(t, c2, metadata["cert"])

	identity = getTLSIdentityByFingerprint("47c88da8fd0cb9a8d44768a445e6c27aee44e078ce74cbaec0726de427bac056")
	assert.Equal(t, api.IdentityTypeCertificateMetricsUnrestricted, string(identity.Type))
	assert.Equal(t, "metrics", identity.Name)
	err = json.Unmarshal([]byte(identity.Metadata), &metadata)
	require.NoError(t, err)
	assert.Equal(t, c2, metadata["cert"])
}

func TestUpdateFromV81(t *testing.T) {
	cert1 := shared.TestingKeyPair()
	cert1PEM := string(cert1.PublicKey())
	cert1Fingerprint := cert1.Fingerprint()
	cert1Metadata, err := json.Marshal(map[string]string{
		"cert": cert1PEM,
	})
	require.NoError(t, err)

	cert2 := shared.TestingAltKeyPair()
	cert2PEM := string(cert2.PublicKey())
	cert2Fingerprint := cert2.Fingerprint()
	cert2Metadata, err := json.Marshal(map[string]string{
		"cert": cert2PEM,
	})
	require.NoError(t, err)

	pendingTLSClientSecret, err := shared.RandomCryptoString()
	require.NoError(t, err)
	pendingTLSMetadata := PendingTLSMetadata{
		Secret: pendingTLSClientSecret,
	}

	pendingTLSClientMetadataBytes, err := json.Marshal(pendingTLSMetadata)
	require.NoError(t, err)

	schema := Schema()
	db, err := schema.ExerciseUpdate(82, func(db *sql.DB) {
		_, err := db.Exec(`
INSERT INTO identities (identifier, auth_method, type, name, metadata) VALUES (?, ?, ?, ?, ?);
INSERT INTO identities (identifier, auth_method, type, name, metadata) VALUES (?, ?, ?, ?, ?);
-- Initial UI identity with no metadata
INSERT INTO identities (identifier, auth_method, type, name, metadata) VALUES ('019d6c49-4909-7e85-bac0-ae9b5b230cc0', 3, 11, 'initial-ui-access', '');
-- Bearer identity with no metadata
INSERT INTO identities (identifier, auth_method, type, name, metadata) VALUES ('019d6c4f-bf62-7bb8-a1d2-a07808b64143', 3, 10, 'api-token-bearer', '');
-- OIDC identity with metadata
INSERT INTO identities (identifier, auth_method, type, name, metadata) VALUES ('jane.doe@example.com', 2, 5, 'Jane Doe', '{"subject": "019d6c52-5b4e-70e3-8758-cb71d6c829ec", "identity_provider_groups":["admins"]}');
-- Pending TLS identity with metadata
INSERT INTO identities (identifier, auth_method, type, name, metadata) VALUES ('019d6c92-f1a2-77bf-98d9-ca867f80ad28', 1, 8, 'pending-tls-client', ?);
`,
			cert1Fingerprint, authMethodTLS, identity.CertificateClientUnrestricted{}.Code(), "unrestricted", string(cert1Metadata),
			cert2Fingerprint, authMethodTLS, identity.CertificateClient{}.Code(), "fine-grained", string(cert2Metadata),
			string(pendingTLSClientMetadataBytes),
		)
		require.NoError(t, err)
	})
	require.NoError(t, err)

	baseQ := `SELECT certificates.fingerprint, certificates.certificate, identities.identifier, identities.metadata
FROM identities
    JOIN identities_certificates ON identities.id = identities_certificates.identity_id
	JOIN certificates ON identities_certificates.certificate_id = certificates.id `
	row := db.QueryRowContext(t.Context(), baseQ+"WHERE identities.name = ?", "unrestricted")
	var fingerprint, certificate, identifier, metadata string
	require.NoError(t, row.Scan(&fingerprint, &certificate, &identifier, &metadata))
	require.Equal(t, fingerprint, identifier)
	require.Equal(t, cert1Fingerprint, fingerprint)
	require.Equal(t, cert1PEM, certificate)
	require.Empty(t, metadata)

	row = db.QueryRowContext(t.Context(), baseQ+"WHERE identities.name = ?", "fine-grained")
	require.NoError(t, row.Scan(&fingerprint, &certificate, &identifier, &metadata))
	require.Equal(t, fingerprint, identifier)
	require.Equal(t, cert2Fingerprint, fingerprint)
	require.Equal(t, cert2PEM, certificate)
	require.Empty(t, metadata)

	q := `SELECT identifier, auth_method, type, name, metadata FROM identities WHERE identifier = ?`
	row = db.QueryRowContext(t.Context(), q, "019d6c49-4909-7e85-bac0-ae9b5b230cc0")
	var authMethod AuthMethod
	var identityType IdentityType
	var name string
	require.NoError(t, row.Scan(&identifier, &authMethod, &identityType, &name, &metadata))
	require.Equal(t, AuthMethod(api.AuthenticationMethodBearer), authMethod)
	require.Equal(t, IdentityType(api.IdentityTypeBearerTokenInitialUI), identityType)
	require.Equal(t, "initial-ui-access", name)
	require.Empty(t, metadata)

	row = db.QueryRowContext(t.Context(), q, "jane.doe@example.com")
	require.NoError(t, row.Scan(&identifier, &authMethod, &identityType, &name, &metadata))
	require.Equal(t, AuthMethod(api.AuthenticationMethodOIDC), authMethod)
	require.Equal(t, IdentityType(api.IdentityTypeOIDCClient), identityType)
	require.Equal(t, "Jane Doe", name)
	var oidcMetadata OIDCMetadata
	err = json.Unmarshal([]byte(metadata), &oidcMetadata)
	require.NoError(t, err)
	require.Equal(t, "019d6c52-5b4e-70e3-8758-cb71d6c829ec", oidcMetadata.Subject)
	require.Len(t, oidcMetadata.IdentityProviderGroups, 1)
	require.Equal(t, "admins", oidcMetadata.IdentityProviderGroups[0])

	row = db.QueryRowContext(t.Context(), q, "019d6c92-f1a2-77bf-98d9-ca867f80ad28")
	require.NoError(t, row.Scan(&identifier, &authMethod, &identityType, &name, &metadata))
	require.Equal(t, AuthMethod(api.AuthenticationMethodTLS), authMethod)
	require.Equal(t, IdentityType(api.IdentityTypeCertificateClientPending), identityType)
	require.Equal(t, "pending-tls-client", name)
	var gotPendingTLSMetadata PendingTLSMetadata
	err = json.Unmarshal([]byte(metadata), &gotPendingTLSMetadata)
	require.NoError(t, err)
	require.Equal(t, pendingTLSMetadata, gotPendingTLSMetadata)
}

func TestUpdateFromV89(t *testing.T) {
	// Identity type codes:
	// 9:  DevLXD token bearer
	// 10: Client token bearer
	// 11: Initial UI token bearer
	//
	// Entity type codes:
	// 24: Identity entities
	//
	// Secret type codes:
	// 2:  Bearer signing keys
	schema := Schema()
	db, err := schema.ExerciseUpdate(90, func(db *sql.DB) {
		_, err := db.Exec(`
-- Client bearer identity without a signing key (should become pending).
INSERT INTO identities (identifier, auth_method, type, name, metadata) VALUES ('019d6c4f-bf62-7bb8-a1d2-000000000001', 3, 10, 'client-no-token', '');
 -- Client bearer identity with a signing key and an expired token (should stay active).
 INSERT INTO identities (identifier, auth_method, type, name, metadata) VALUES ('019d6c4f-bf62-7bb8-a1d2-000000000002', 3, 10, 'client-with-token', '{"token_expiry":"2020-01-01T00:00:00Z"}');
-- DevLXD bearer identity without a signing key (should become pending).
INSERT INTO identities (identifier, auth_method, type, name, metadata) VALUES ('019d6c4f-bf62-7bb8-a1d2-000000000003', 3, 9, 'devlxd-no-token', '');
-- DevLXD bearer identity with a signing key (should stay active).
INSERT INTO identities (identifier, auth_method, type, name, metadata) VALUES ('019d6c4f-bf62-7bb8-a1d2-000000000004', 3, 9, 'devlxd-with-token', '{"token_expiry":"2035-01-01T00:00:00Z"}');
-- Initial UI identity without a signing key (should become pending).
INSERT INTO identities (identifier, auth_method, type, name, metadata) VALUES ('019d6c4f-bf62-7bb8-a1d2-000000000005', 3, 11, 'initial-ui', '');

-- Add signing keys for the two identities that have an issued token.
INSERT INTO secrets (entity_type, entity_id, type, value) SELECT 24, id, 2, 'client-signing-key' FROM identities WHERE identifier = '019d6c4f-bf62-7bb8-a1d2-000000000002';
INSERT INTO secrets (entity_type, entity_id, type, value) SELECT 24, id, 2, 'devlxd-signing-key' FROM identities WHERE identifier = '019d6c4f-bf62-7bb8-a1d2-000000000004';
`)
		require.NoError(t, err)
	})
	require.NoError(t, err)

	assertType := func(identifier string, expected string) {
		t.Helper()
		var identityType IdentityType
		err := db.QueryRowContext(t.Context(), `SELECT type FROM identities WHERE identifier = ?`, identifier).Scan(&identityType)
		require.NoError(t, err)
		require.Equal(t, IdentityType(expected), identityType)
	}

	// Tokenless client and DevLXD identities are demoted to their pending type.
	assertType("019d6c4f-bf62-7bb8-a1d2-000000000001", api.IdentityTypeBearerTokenClientPending)
	assertType("019d6c4f-bf62-7bb8-a1d2-000000000003", api.IdentityTypeBearerTokenDevLXDPending)

	// Identities that still hold a signing key keep their active type.
	assertType("019d6c4f-bf62-7bb8-a1d2-000000000002", api.IdentityTypeBearerTokenClient)
	assertType("019d6c4f-bf62-7bb8-a1d2-000000000004", api.IdentityTypeBearerTokenDevLXD)

	assertType("019d6c4f-bf62-7bb8-a1d2-000000000005", api.IdentityTypeBearerTokenInitialUIPending)

	// There is only ever one initial UI identity, whether it is active or pending, so a second one of either type
	// must collide with the pending one that is already present.
	_, err = db.ExecContext(t.Context(), `INSERT INTO identities (identifier, auth_method, type, name, metadata) VALUES ('019d6c4f-bf62-7bb8-a1d2-000000000006', 3, 11, 'initial-ui-active', '')`)
	require.ErrorContains(t, err, "UNIQUE constraint failed")

	_, err = db.ExecContext(t.Context(), `INSERT INTO identities (identifier, auth_method, type, name, metadata) VALUES ('019d6c4f-bf62-7bb8-a1d2-000000000007', 3, 16, 'initial-ui-pending', '')`)
	require.ErrorContains(t, err, "UNIQUE constraint failed")
}

func TestUpdateFromV89InitialUIWithSigningKey(t *testing.T) {
	// The initial UI identity is subject to the same rule as the other bearer identities, it keeps its active type
	// while it holds a signing key. It gets its own test because the index that predates this update permits only
	// one initial UI identity in the fixture.
	schema := Schema()
	db, err := schema.ExerciseUpdate(90, func(db *sql.DB) {
		_, err := db.Exec(`
INSERT INTO identities (identifier, auth_method, type, name, metadata) VALUES ('019d6c4f-bf62-7bb8-a1d2-000000000008', 3, 11, 'initial-ui', '{"token_expiry":"2035-01-01T00:00:00Z"}');
INSERT INTO secrets (entity_type, entity_id, type, value) SELECT 24, id, 2, 'initial-ui-signing-key' FROM identities WHERE identifier = '019d6c4f-bf62-7bb8-a1d2-000000000008';
`)
		require.NoError(t, err)
	})
	require.NoError(t, err)

	var identityType IdentityType
	err = db.QueryRowContext(t.Context(), `SELECT type FROM identities WHERE identifier = ?`, "019d6c4f-bf62-7bb8-a1d2-000000000008").Scan(&identityType)
	require.NoError(t, err)
	require.Equal(t, IdentityType(api.IdentityTypeBearerTokenInitialUI), identityType)
}

func TestUpdateFromV91(t *testing.T) {
	// This migration moves the legacy images_source table (server/protocol/certificate) to reference
	// an image registry via image_registry_id. SimpleStreams sources match an existing registry
	// (including the built-ins seeded at the previous version) by normalized URL, otherwise a
	// dedicated SimpleStreams registry is auto-created. LXD sources with a pinned certificate are
	// migrated to a public LXD image registry backed by an auto-created public cluster link that
	// pins the legacy certificate. LXD sources without a usable certificate and deprecated "direct"
	// sources are dropped, keeping the cached image but discarding its source record and disabling
	// auto-update for it (there is no source left to refresh from).
	//
	// Legacy images_source.protocol codes used in the fixture below: lxd = 0, direct = 1,
	// simplestreams = 2.
	certPEM := string(shared.TestingKeyPair().PublicKey())
	altCertPEM := string(shared.TestingAltKeyPair().PublicKey())

	schema := Schema()
	db, err := schema.ExerciseUpdate(92, func(db *sql.DB) {
		_, err := db.Exec(fmt.Sprintf(`
INSERT INTO projects (name, description) VALUES ('migration-test', '');

-- One cached image per source below.
INSERT INTO images (fingerprint, filename, size, architecture, upload_date, cached, project_id)
	VALUES ('ss-builtin', 'img.tgz', 1, 2, '2024-01-01T00:00:00Z', 1, (SELECT id FROM projects WHERE name='migration-test'));
INSERT INTO images (fingerprint, filename, size, architecture, upload_date, cached, project_id)
	VALUES ('ss-builtin-slash', 'img.tgz', 1, 2, '2024-01-01T00:00:00Z', 1, (SELECT id FROM projects WHERE name='migration-test'));
INSERT INTO images (fingerprint, filename, size, architecture, upload_date, cached, project_id)
	VALUES ('ss-custom-1', 'img.tgz', 1, 2, '2024-01-01T00:00:00Z', 1, (SELECT id FROM projects WHERE name='migration-test'));
INSERT INTO images (fingerprint, filename, size, architecture, upload_date, cached, project_id)
	VALUES ('ss-custom-2', 'img.tgz', 1, 2, '2024-01-01T00:00:00Z', 1, (SELECT id FROM projects WHERE name='migration-test'));
INSERT INTO images (fingerprint, filename, size, architecture, upload_date, cached, auto_update, project_id)
	VALUES ('lxd-source', 'img.tgz', 1, 2, '2024-01-01T00:00:00Z', 1, 1, (SELECT id FROM projects WHERE name='migration-test'));
INSERT INTO images (fingerprint, filename, size, architecture, upload_date, cached, auto_update, project_id)
	VALUES ('lxd-source-same', 'img.tgz', 1, 2, '2024-01-01T00:00:00Z', 1, 1, (SELECT id FROM projects WHERE name='migration-test'));
INSERT INTO images (fingerprint, filename, size, architecture, upload_date, cached, auto_update, project_id)
	VALUES ('lxd-source-altcert', 'img.tgz', 1, 2, '2024-01-01T00:00:00Z', 1, 1, (SELECT id FROM projects WHERE name='migration-test'));
INSERT INTO images (fingerprint, filename, size, architecture, upload_date, cached, auto_update, project_id)
	VALUES ('lxd-source-nocert', 'img.tgz', 1, 2, '2024-01-01T00:00:00Z', 1, 1, (SELECT id FROM projects WHERE name='migration-test'));
INSERT INTO images (fingerprint, filename, size, architecture, upload_date, cached, auto_update, project_id)
	VALUES ('lxd-source-badcert', 'img.tgz', 1, 2, '2024-01-01T00:00:00Z', 1, 1, (SELECT id FROM projects WHERE name='migration-test'));
INSERT INTO images (fingerprint, filename, size, architecture, upload_date, cached, auto_update, project_id)
	VALUES ('direct-source', 'img.tgz', 1, 2, '2024-01-01T00:00:00Z', 1, 1, (SELECT id FROM projects WHERE name='migration-test'));

-- SimpleStreams source matching the built-in "images" registry URL exactly.
INSERT INTO images_source (image_id, server, protocol, certificate, alias)
	VALUES ((SELECT id FROM images WHERE fingerprint='ss-builtin'), 'https://images.lxd.canonical.com', 2, '', 'jammy');
-- SimpleStreams source matching the same built-in via a trailing slash (normalization).
INSERT INTO images_source (image_id, server, protocol, certificate, alias)
	VALUES ((SELECT id FROM images WHERE fingerprint='ss-builtin-slash'), 'https://images.lxd.canonical.com/', 2, '', 'noble');
-- Two SimpleStreams sources with the same custom URL should share a single auto-created registry.
INSERT INTO images_source (image_id, server, protocol, certificate, alias)
	VALUES ((SELECT id FROM images WHERE fingerprint='ss-custom-1'), 'https://simplestreams.example.com', 2, '', 'custom');
INSERT INTO images_source (image_id, server, protocol, certificate, alias)
	VALUES ((SELECT id FROM images WHERE fingerprint='ss-custom-2'), 'https://simplestreams.example.com', 2, '', 'custom2');
-- LXD source with a pinned certificate migrates to a public LXD image registry.
INSERT INTO images_source (image_id, server, protocol, certificate, alias)
	VALUES ((SELECT id FROM images WHERE fingerprint='lxd-source'), 'https://lxd.example.com:8443', 0, '%[1]s', 'lxd-alias');
-- LXD source for the same address pinning the same certificate shares the auto-created link and registry.
INSERT INTO images_source (image_id, server, protocol, certificate, alias)
	VALUES ((SELECT id FROM images WHERE fingerprint='lxd-source-same'), 'https://lxd.example.com:8443', 0, '%[1]s', 'lxd-alias-2');
-- LXD source for the same address pinning a different certificate gets its own link and registry.
INSERT INTO images_source (image_id, server, protocol, certificate, alias)
	VALUES ((SELECT id FROM images WHERE fingerprint='lxd-source-altcert'), 'https://lxd.example.com:8443', 0, '%[2]s', 'lxd-alias-3');
-- LXD sources without a usable certificate are dropped.
INSERT INTO images_source (image_id, server, protocol, certificate, alias)
	VALUES ((SELECT id FROM images WHERE fingerprint='lxd-source-nocert'), 'https://nocert.example.com:8443', 0, '', 'nocert-alias');
INSERT INTO images_source (image_id, server, protocol, certificate, alias)
	VALUES ((SELECT id FROM images WHERE fingerprint='lxd-source-badcert'), 'https://badcert.example.com:8443', 0, 'CERTPEM', 'badcert-alias');
-- Deprecated direct sources are dropped.
INSERT INTO images_source (image_id, server, protocol, certificate, alias)
	VALUES ((SELECT id FROM images WHERE fingerprint='direct-source'), 'https://direct.example.com', 1, '', 'direct-alias');
`, certPEM, altCertPEM))
		require.NoError(t, err)
	})
	require.NoError(t, err)

	ctx := t.Context()

	// registryIDForImage returns the image_registry_id linked to the cached image with the given
	// fingerprint, or -1 if the image has no source row after migration.
	registryIDForImage := func(fingerprint string) int64 {
		t.Helper()
		var registryID int64
		err := db.QueryRowContext(ctx, `
SELECT images_source.image_registry_id
FROM images_source
JOIN images ON images.id = images_source.image_id
WHERE images.fingerprint = ?`, fingerprint).Scan(&registryID)
		if errors.Is(err, sql.ErrNoRows) {
			return -1
		}

		require.NoError(t, err)
		return registryID
	}

	registryName := func(id int64) string {
		t.Helper()
		var name string
		require.NoError(t, db.QueryRowContext(ctx, `SELECT name FROM image_registries WHERE id = ?`, id).Scan(&name))
		return name
	}

	// The built-in "images" registry id, matched by its seeded URL.
	var builtinImagesID int64
	require.NoError(t, db.QueryRowContext(ctx, `
SELECT r.id FROM image_registries r
JOIN image_registries_config c ON c.image_registry_id = r.id AND c.key = 'url'
WHERE c.value = 'https://images.lxd.canonical.com'`).Scan(&builtinImagesID))

	// SimpleStreams sources matching a built-in URL (with or without a trailing slash) link to it.
	require.Equal(t, builtinImagesID, registryIDForImage("ss-builtin"))
	require.Equal(t, builtinImagesID, registryIDForImage("ss-builtin-slash"))

	// The two custom SimpleStreams sources share a single auto-created registry.
	customID := registryIDForImage("ss-custom-1")
	require.Positive(t, customID)
	require.Equal(t, customID, registryIDForImage("ss-custom-2"))
	require.NotEqual(t, builtinImagesID, customID)

	// The auto-created registry is a non-built-in SimpleStreams registry named "auto-migrated-001".
	require.Equal(t, "auto-migrated-001", registryName(customID))

	var protocol int64
	var builtin int64
	require.NoError(t, db.QueryRowContext(ctx, `SELECT protocol, builtin FROM image_registries WHERE id = ?`, customID).Scan(&protocol, &builtin))
	require.Equal(t, int64(0), protocol) // image_registries protocol encoding: simplestreams = 0.
	require.Equal(t, int64(0), builtin)

	// It has exactly one config key, "url", set to the source server, and no derived "public" or
	// "source_project" keys.
	configRows, err := db.QueryContext(ctx, `SELECT key, value FROM image_registries_config WHERE image_registry_id = ?`, customID)
	require.NoError(t, err)

	defer func() { _ = configRows.Close() }()

	config := map[string]string{}
	for configRows.Next() {
		var key, value string
		require.NoError(t, configRows.Scan(&key, &value))
		config[key] = value
	}

	require.NoError(t, configRows.Err())
	require.Equal(t, map[string]string{"url": "https://simplestreams.example.com"}, config)

	// registryConfig returns the config map of the image registry with the given ID.
	registryConfig := func(id int64) map[string]string {
		t.Helper()
		rows, err := db.QueryContext(ctx, `SELECT key, value FROM image_registries_config WHERE image_registry_id = ?`, id)
		require.NoError(t, err)

		defer func() { _ = rows.Close() }()

		config := map[string]string{}
		for rows.Next() {
			var key, value string
			require.NoError(t, rows.Scan(&key, &value))
			config[key] = value
		}

		require.NoError(t, rows.Err())
		return config
	}

	// The LXD source migrates to a non-built-in LXD image registry whose config references a public
	// cluster link of the same generated name, with the default source project.
	lxdID := registryIDForImage("lxd-source")
	require.Positive(t, lxdID)
	require.Equal(t, "auto-migrated-002", registryName(lxdID))
	require.Equal(t, map[string]string{"cluster": "auto-migrated-002", "source_project": "default"}, registryConfig(lxdID))

	var lxdProtocol int64
	var lxdBuiltin int64
	require.NoError(t, db.QueryRowContext(ctx, `SELECT protocol, builtin FROM image_registries WHERE id = ?`, lxdID).Scan(&lxdProtocol, &lxdBuiltin))
	require.Equal(t, int64(1), lxdProtocol) // image_registries protocol encoding: lxd = 1.
	require.Equal(t, int64(0), lxdBuiltin)

	// The backing cluster link is public, has no identity, and records the canonical address.
	var linkType int64
	var identityID *int64
	require.NoError(t, db.QueryRowContext(ctx, `SELECT type, identity_id FROM cluster_links WHERE name = ?`, "auto-migrated-002").Scan(&linkType, &identityID))
	require.Equal(t, int64(2), linkType) // cluster_links type encoding: public = 2.
	require.Nil(t, identityID)

	var addresses string
	require.NoError(t, db.QueryRowContext(ctx, `
SELECT c.value FROM cluster_links_config c
JOIN cluster_links l ON l.id = c.cluster_link_id
WHERE l.name = ? AND c.key = 'volatile.addresses'`, "auto-migrated-002").Scan(&addresses))
	require.Equal(t, "lxd.example.com:8443", addresses)

	// The certificate pinned by the legacy source is stored and associated with the link.
	var storedCert string
	require.NoError(t, db.QueryRowContext(ctx, `
SELECT certs.certificate FROM certificates certs
JOIN cluster_links_certificates clc ON certs.id = clc.certificate_id
JOIN cluster_links l ON l.id = clc.cluster_link_id
WHERE l.name = ?`, "auto-migrated-002").Scan(&storedCert))
	require.Equal(t, certPEM, storedCert)

	// A source for the same address pinning the same certificate shares the link and registry,
	// while one pinning a different certificate gets its own link and registry.
	require.Equal(t, lxdID, registryIDForImage("lxd-source-same"))

	lxdAltID := registryIDForImage("lxd-source-altcert")
	require.Positive(t, lxdAltID)
	require.NotEqual(t, lxdID, lxdAltID)
	require.Equal(t, "auto-migrated-003", registryName(lxdAltID))
	require.Equal(t, map[string]string{"cluster": "auto-migrated-003", "source_project": "default"}, registryConfig(lxdAltID))

	// Exactly two cluster links were auto-created.
	var linkCount int
	require.NoError(t, db.QueryRowContext(ctx, `SELECT count(*) FROM cluster_links`).Scan(&linkCount))
	require.Equal(t, 2, linkCount)

	// LXD sources without a usable certificate and deprecated direct sources are dropped: their
	// cached images remain but have no source.
	require.Equal(t, int64(-1), registryIDForImage("lxd-source-nocert"))
	require.Equal(t, int64(-1), registryIDForImage("lxd-source-badcert"))
	require.Equal(t, int64(-1), registryIDForImage("direct-source"))

	// autoUpdateForImage returns the auto_update flag of the cached image with the given fingerprint.
	autoUpdateForImage := func(fingerprint string) int64 {
		t.Helper()
		var autoUpdate int64
		require.NoError(t, db.QueryRowContext(ctx, `SELECT auto_update FROM images WHERE fingerprint = ?`, fingerprint).Scan(&autoUpdate))
		return autoUpdate
	}

	// A migrated source keeps auto-update enabled, while dropping the source of an auto-updating
	// image also disables auto-update so the updater does not keep failing to resolve a source
	// that no longer exists.
	require.Equal(t, int64(1), autoUpdateForImage("lxd-source"))
	require.Equal(t, int64(1), autoUpdateForImage("lxd-source-same"))
	require.Equal(t, int64(1), autoUpdateForImage("lxd-source-altcert"))
	require.Equal(t, int64(0), autoUpdateForImage("lxd-source-nocert"))
	require.Equal(t, int64(0), autoUpdateForImage("lxd-source-badcert"))
	require.Equal(t, int64(0), autoUpdateForImage("direct-source"))
}

func TestUpdateFromV91SameCertificateMultipleAddresses(t *testing.T) {
	// The same LXD server is commonly added as a remote under several addresses (hostname, IP,
	// loopback), so legacy LXD sources can pin the same certificate under different addresses. A
	// certificate can only be associated with a single cluster link, so those sources must share one
	// auto-created link listing every address, rather than failing the whole schema update.
	certPEM := string(shared.TestingKeyPair().PublicKey())

	schema := Schema()
	db, err := schema.ExerciseUpdate(92, func(db *sql.DB) {
		_, err := db.Exec(fmt.Sprintf(`
INSERT INTO projects (name, description) VALUES ('migration-test', '');

INSERT INTO images (fingerprint, filename, size, architecture, upload_date, cached, auto_update, project_id)
	VALUES ('lxd-hostname', 'img.tgz', 1, 2, '2024-01-01T00:00:00Z', 1, 1, (SELECT id FROM projects WHERE name='migration-test'));
INSERT INTO images (fingerprint, filename, size, architecture, upload_date, cached, auto_update, project_id)
	VALUES ('lxd-loopback', 'img.tgz', 1, 2, '2024-01-01T00:00:00Z', 1, 1, (SELECT id FROM projects WHERE name='migration-test'));
INSERT INTO images (fingerprint, filename, size, architecture, upload_date, cached, auto_update, project_id)
	VALUES ('lxd-ip', 'img.tgz', 1, 2, '2024-01-01T00:00:00Z', 1, 1, (SELECT id FROM projects WHERE name='migration-test'));
INSERT INTO images (fingerprint, filename, size, architecture, upload_date, cached, auto_update, project_id)
	VALUES ('lxd-hostname-again', 'img.tgz', 1, 2, '2024-01-01T00:00:00Z', 1, 1, (SELECT id FROM projects WHERE name='migration-test'));
INSERT INTO images (fingerprint, filename, size, architecture, upload_date, cached, auto_update, project_id)
	VALUES ('lxd-ipv6', 'img.tgz', 1, 2, '2024-01-01T00:00:00Z', 1, 1, (SELECT id FROM projects WHERE name='migration-test'));
INSERT INTO images (fingerprint, filename, size, architecture, upload_date, cached, auto_update, project_id)
	VALUES ('lxd-ipv6-port', 'img.tgz', 1, 2, '2024-01-01T00:00:00Z', 1, 1, (SELECT id FROM projects WHERE name='migration-test'));
INSERT INTO images (fingerprint, filename, size, architecture, upload_date, cached, auto_update, project_id)
	VALUES ('lxd-http', 'img.tgz', 1, 2, '2024-01-01T00:00:00Z', 1, 1, (SELECT id FROM projects WHERE name='migration-test'));

INSERT INTO images_source (image_id, server, protocol, certificate, alias)
	VALUES ((SELECT id FROM images WHERE fingerprint='lxd-hostname'), 'https://lxd.example.com:8443', 0, '%[1]s', 'a');
INSERT INTO images_source (image_id, server, protocol, certificate, alias)
	VALUES ((SELECT id FROM images WHERE fingerprint='lxd-loopback'), 'https://127.0.0.1:8443/', 0, '%[1]s', 'b');
INSERT INTO images_source (image_id, server, protocol, certificate, alias)
	VALUES ((SELECT id FROM images WHERE fingerprint='lxd-ip'), 'https://10.0.0.1', 0, '%[1]s', 'c');
INSERT INTO images_source (image_id, server, protocol, certificate, alias)
	VALUES ((SELECT id FROM images WHERE fingerprint='lxd-hostname-again'), 'https://lxd.example.com:8443', 0, '%[1]s', 'd');
INSERT INTO images_source (image_id, server, protocol, certificate, alias)
	VALUES ((SELECT id FROM images WHERE fingerprint='lxd-ipv6'), 'https://[fd00::1]', 0, '%[1]s', 'e');
INSERT INTO images_source (image_id, server, protocol, certificate, alias)
	VALUES ((SELECT id FROM images WHERE fingerprint='lxd-ipv6-port'), 'https://[fd00::2]:8443/', 0, '%[1]s', 'f');
INSERT INTO images_source (image_id, server, protocol, certificate, alias)
	VALUES ((SELECT id FROM images WHERE fingerprint='lxd-http'), 'http://plain.example.com:8443', 0, '%[1]s', 'g');
`, certPEM))
		require.NoError(t, err)
	})
	require.NoError(t, err)

	ctx := t.Context()

	// A single public cluster link is created, listing every distinct canonical address, sorted.
	var linkCount int
	require.NoError(t, db.QueryRowContext(ctx, `SELECT count(*) FROM cluster_links`).Scan(&linkCount))
	require.Equal(t, 1, linkCount)

	var addresses string
	require.NoError(t, db.QueryRowContext(ctx, `
SELECT c.value FROM cluster_links_config c
JOIN cluster_links l ON l.id = c.cluster_link_id
WHERE l.name = 'auto-migrated-001' AND c.key = 'volatile.addresses'`).Scan(&addresses))
	require.Equal(t, "10.0.0.1:8443,127.0.0.1:8443,[fd00::1]:8443,[fd00::2]:8443,lxd.example.com:8443", addresses)

	// The certificate is stored once and associated with that link only.
	var certCount int
	require.NoError(t, db.QueryRowContext(ctx, `SELECT count(*) FROM certificates`).Scan(&certCount))
	require.Equal(t, 1, certCount)

	var associationCount int
	require.NoError(t, db.QueryRowContext(ctx, `SELECT count(*) FROM cluster_links_certificates`).Scan(&associationCount))
	require.Equal(t, 1, associationCount)

	var storedCert string
	require.NoError(t, db.QueryRowContext(ctx, `
SELECT certs.certificate FROM certificates certs
JOIN cluster_links_certificates clc ON certs.id = clc.certificate_id
JOIN cluster_links l ON l.id = clc.cluster_link_id
WHERE l.name = 'auto-migrated-001'`).Scan(&storedCert))
	require.Equal(t, certPEM, storedCert)

	// Every source references the single auto-created registry backed by that link.
	var registryCount int
	require.NoError(t, db.QueryRowContext(ctx, `SELECT count(*) FROM image_registries WHERE builtin = 0`).Scan(&registryCount))
	require.Equal(t, 1, registryCount)

	for _, fingerprint := range []string{"lxd-hostname", "lxd-loopback", "lxd-ip", "lxd-hostname-again", "lxd-ipv6", "lxd-ipv6-port"} {
		var name string
		require.NoError(t, db.QueryRowContext(ctx, `
SELECT r.name FROM images_source s
JOIN images i ON i.id = s.image_id
JOIN image_registries r ON r.id = s.image_registry_id
WHERE i.fingerprint = ?`, fingerprint).Scan(&name))
		require.Equal(t, "auto-migrated-001", name, fingerprint)
	}

	var sourceCount int
	require.NoError(t, db.QueryRowContext(ctx, `SELECT count(*) FROM images_source`).Scan(&sourceCount))
	require.Equal(t, 6, sourceCount)

	// The non-HTTPS source cannot be migrated, so it is dropped and its auto-update disabled.
	var autoUpdate int64
	require.NoError(t, db.QueryRowContext(ctx, `SELECT auto_update FROM images WHERE fingerprint = 'lxd-http'`).Scan(&autoUpdate))
	require.Equal(t, int64(0), autoUpdate)
}
