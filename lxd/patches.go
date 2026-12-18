package main

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"sort"
	"strings"
	"time"

	"github.com/google/uuid"
	"golang.org/x/sys/unix"

	"github.com/canonical/lxd/lxd/auth"
	"github.com/canonical/lxd/lxd/backup"
	"github.com/canonical/lxd/lxd/certificate"
	"github.com/canonical/lxd/lxd/cluster"
	clusterConfig "github.com/canonical/lxd/lxd/cluster/config"
	"github.com/canonical/lxd/lxd/db"
	dbCluster "github.com/canonical/lxd/lxd/db/cluster"
	"github.com/canonical/lxd/lxd/db/query"
	"github.com/canonical/lxd/lxd/device"
	"github.com/canonical/lxd/lxd/idmap"
	"github.com/canonical/lxd/lxd/instance"
	"github.com/canonical/lxd/lxd/instance/instancetype"
	"github.com/canonical/lxd/lxd/network"
	"github.com/canonical/lxd/lxd/network/acl"
	"github.com/canonical/lxd/lxd/network/openvswitch"
	"github.com/canonical/lxd/lxd/project"
	"github.com/canonical/lxd/lxd/state"
	storagePools "github.com/canonical/lxd/lxd/storage"
	storageDrivers "github.com/canonical/lxd/lxd/storage/drivers"
	"github.com/canonical/lxd/lxd/storage/filesystem"
	"github.com/canonical/lxd/lxd/util"
	"github.com/canonical/lxd/shared"
	"github.com/canonical/lxd/shared/api"
	"github.com/canonical/lxd/shared/entity"
	"github.com/canonical/lxd/shared/logger"
	"github.com/canonical/lxd/shared/revert"
)

type patchStage int

// Define the stages that patches can run at.
const (
	patchNoStageSet patchStage = iota
	patchPreLoadClusterConfig
	patchPreDaemonStorage
	patchPostDaemonStorage
	patchPostNetworks
	patchPostInstancesLoaded
)

/*
Patches are one-time actions that are sometimes needed to update

	existing container configuration or move things around on the
	filesystem.

	Those patches are applied at startup time after the database schema
	has been fully updated. Patches can therefore assume a working database.

	At the time the patches are applied, the containers aren't started
	yet and the daemon isn't listening to requests.

	DO NOT use this mechanism for database update. Schema updates must be
	done through the separate schema update mechanism.


	Only append to the patches list, never remove entries and never re-order them.
*/
var patches = []patch{
	{name: "storage_lvm_skipactivation", stage: patchPostDaemonStorage, run: patchGenericStorage},
	{name: "clustering_drop_database_role", stage: patchPostDaemonStorage, run: patchClusteringDropDatabaseRole},
	{name: "network_clear_bridge_volatile_hwaddr", stage: patchPostDaemonStorage, run: patchGenericNetwork(patchNetworkClearBridgeVolatileHwaddr)},
	{name: "move_backups_instances", stage: patchPostDaemonStorage, run: patchMoveBackupsInstances},
	{name: "network_ovn_enable_nat", stage: patchPostDaemonStorage, run: patchGenericNetwork(patchNetworkOVNEnableNAT)},
	{name: "network_ovn_remove_routes", stage: patchPostDaemonStorage, run: patchGenericNetwork(patchNetworkOVNRemoveRoutes)},
	{name: "network_fan_enable_nat", stage: patchPostDaemonStorage, run: patchGenericNetwork(patchNetworkFANEnableNAT)},
	{name: "thinpool_typo_fix", stage: patchPostDaemonStorage, run: patchThinpoolTypoFix},
	{name: "vm_rename_uuid_key", stage: patchPostDaemonStorage, run: patchVMRenameUUIDKey},
	{name: "db_nodes_autoinc", stage: patchPreDaemonStorage, run: patchDBNodesAutoInc},
	{name: "network_acl_remove_defaults", stage: patchPostDaemonStorage, run: patchGenericNetwork(patchNetworkACLRemoveDefaults)},
	{name: "clustering_server_cert_trust", stage: patchPreDaemonStorage, run: patchClusteringServerCertTrust},
	{name: "warnings_remove_empty_node", stage: patchPostDaemonStorage, run: patchRemoveWarningsWithEmptyNode},
	{name: "dnsmasq_entries_include_device_name", stage: patchPostDaemonStorage, run: patchDnsmasqEntriesIncludeDeviceName},
	{name: "storage_missing_snapshot_records", stage: patchPostDaemonStorage, run: patchGenericStorage},
	{name: "storage_delete_old_snapshot_records", stage: patchPostDaemonStorage, run: patchGenericStorage},
	{name: "storage_zfs_drop_block_volume_filesystem_extension", stage: patchPostDaemonStorage, run: patchGenericStorage},
	{name: "storage_prefix_bucket_names_with_project", stage: patchPostDaemonStorage, run: patchGenericStorage},
	{name: "storage_move_custom_iso_block_volumes", stage: patchPostDaemonStorage, run: patchStorageRenameCustomISOBlockVolumes},
	{name: "zfs_set_content_type_user_property", stage: patchPostDaemonStorage, run: patchZfsSetContentTypeUserProperty},
	{name: "storage_zfs_unset_invalid_block_settings", stage: patchPostDaemonStorage, run: patchStorageZfsUnsetInvalidBlockSettings},
	{name: "storage_zfs_unset_invalid_block_settings_v2", stage: patchPostDaemonStorage, run: patchStorageZfsUnsetInvalidBlockSettingsV2},
	{name: "storage_unset_invalid_block_settings", stage: patchPostDaemonStorage, run: patchStorageUnsetInvalidBlockSettings},
	{name: "candid_rbac_remove_config_keys", stage: patchPreDaemonStorage, run: patchRemoveCandidRBACConfigKeys},
	{name: "storage_set_volume_uuid", stage: patchPostDaemonStorage, run: patchStorageSetVolumeUUID},
	{name: "storage_set_volume_uuid_v2", stage: patchPostDaemonStorage, run: patchStorageSetVolumeUUIDV2},
	{name: "storage_move_custom_iso_block_volumes_v2", stage: patchPostDaemonStorage, run: patchStorageRenameCustomISOBlockVolumesV2},
	{name: "storage_unset_invalid_block_settings_v2", stage: patchPostDaemonStorage, run: patchStorageUnsetInvalidBlockSettingsV2},
	{name: "entity_type_instance_snapshot_on_delete_trigger_typo_fix", stage: patchPreLoadClusterConfig, run: patchEntityTypeInstanceSnapshotOnDeleteTriggerTypoFix},
	{name: "instance_remove_volatile_last_state_ip_addresses", stage: patchPostDaemonStorage, run: patchInstanceRemoveVolatileLastStateIPAddresses},
	{name: "entity_type_identity_certificate_split", stage: patchPreLoadClusterConfig, run: patchSplitIdentityCertificateEntityTypes},
	{name: "storage_unset_powerflex_sdt_setting", stage: patchPostDaemonStorage, run: patchUnsetPowerFlexSDTSetting},
	{name: "oidc_groups_claim_scope", stage: patchPreLoadClusterConfig, run: patchOIDCGroupsClaimScope},
	{name: "pool_fix_default_permissions", stage: patchPostDaemonStorage, run: patchDefaultStoragePermissions},
	{name: "storage_update_powerflex_snapshot_prefix", stage: patchPostDaemonStorage, run: patchUpdatePowerFlexSnapshotPrefix},
	{name: "event_entitlement_rename", stage: patchPreLoadClusterConfig, run: patchEventEntitlementNames},
	{name: "instance_reattach_shared_devlxd_shmounts", stage: patchPostInstancesLoaded, run: patchReattachSharedDevLXDMounts},
	{name: "instance_restrict_devices_access", stage: patchPostInstancesLoaded, run: patchRestrictInstanceDevicesAccess},
	{name: "instance_migrate_legacy_swtpm_pid_files", stage: patchPostInstancesLoaded, run: patchMigrateLegacyTPMPIDFiles},
	{name: "instance_migrate_legacy_virtfs_proxy_pid_files", stage: patchPostInstancesLoaded, run: patchMigrateLegacyVirtfsProxyHelperPIDFiles},
	{name: "network_ovn_router_policy_uplink_spoofing", stage: patchPostNetworks, run: patchNetworkOVNRouterPolicy},
	{name: "network_ovn_acl_rules", stage: patchPostDaemonStorage, run: patchGenericNetwork(patchNetworkOVNACLRules)},
}

// errRetryNextTime can be returned by a patch to skip marking it applied so it runs again on next startup.
var errRetryNextTime = errors.New("Retry patch on next startup")

type patch struct {
	name  string
	stage patchStage
	run   func(name string, d *Daemon) error
}

func (p *patch) apply(d *Daemon) error {
	err := p.run(p.name, d)
	if errors.Is(err, errRetryNextTime) {
		return nil
	}

	if err != nil {
		return fmt.Errorf("Failed applying patch %q: %w", p.name, err)
	}

	err = d.db.Node.MarkPatchAsApplied(p.name)
	if err != nil {
		return fmt.Errorf("Failed marking patch applied %q: %w", p.name, err)
	}

	return nil
}

// Return the names of all available patches.
func patchesGetNames() []string {
	names := make([]string, len(patches))
	for i, patch := range patches {
		if patch.stage == patchNoStageSet {
			continue // Ignore any patch without explicitly set stage (it is defined incorrectly).
		}

		names[i] = patch.name
	}

	return names
}

// patchesApply applies the patches for the specified stage.
func patchesApply(d *Daemon, stage patchStage) error {
	logger.Debug("Checking for patches", logger.Ctx{"stage": stage})
	appliedPatches, err := d.db.Node.GetAppliedPatches()
	if err != nil {
		return err
	}

	for _, patch := range patches {
		if patch.stage == patchNoStageSet {
			return fmt.Errorf("Patch %q has no stage set: %d", patch.name, patch.stage)
		}

		if patch.stage != stage {
			continue
		}

		if slices.Contains(appliedPatches, patch.name) {
			continue
		}

		logger.Info("Applying patch", logger.Ctx{"name": patch.name, "stage": stage})
		err := patch.apply(d)
		if err != nil {
			return err
		}
	}

	return nil
}

// selectedPatchClusterMember returns true if the current node is eligible to execute a patch.
// Use this function to deterministically coordinate the execution of patches on a single cluster member.
// The member selection isn't based on the raft leader election which allows getting the same
// results even if the raft cluster is currently running any kind of election.
func selectedPatchClusterMember(s *state.State) (bool, error) {
	// If not clustered indicate to apply the patch.
	if !s.ServerClustered {
		return true, nil
	}

	// Get a list of all cluster members.
	var clusterMembers []string
	err := s.DB.Cluster.Transaction(s.ShutdownCtx, func(ctx context.Context, tx *db.ClusterTx) error {
		nodeInfos, err := tx.GetNodes(ctx)
		if err != nil {
			return err
		}

		for _, nodeInfo := range nodeInfos {
			clusterMembers = append(clusterMembers, nodeInfo.Name)
		}

		return nil
	})
	if err != nil {
		return false, err
	}

	if len(clusterMembers) == 0 {
		return false, errors.New("Clustered but no member found")
	}

	// Sort the cluster members by name.
	sort.Strings(clusterMembers)

	// If the first cluster member in the sorted list matches the current node indicate to apply the patch.
	return clusterMembers[0] == s.ServerName, nil
}

// Patches begin here

func patchDnsmasqEntriesIncludeDeviceName(name string, d *Daemon) error {
	err := network.UpdateDNSMasqStatic(d.State(), "")
	if err != nil {
		return err
	}

	return nil
}

func patchRemoveWarningsWithEmptyNode(name string, d *Daemon) error {
	err := d.db.Cluster.Transaction(context.TODO(), func(ctx context.Context, tx *db.ClusterTx) error {
		warnings, err := dbCluster.GetWarnings(ctx, tx.Tx())
		if err != nil {
			return err
		}

		for _, w := range warnings {
			if w.Node == "" {
				err = dbCluster.DeleteWarning(ctx, tx.Tx(), w.UUID)
				if err != nil {
					return err
				}
			}
		}

		return nil
	})
	if err != nil {
		return err
	}

	return nil
}

func patchClusteringServerCertTrust(name string, d *Daemon) error {
	if !d.serverClustered {
		return nil
	}

	var serverName string
	err := d.db.Cluster.Transaction(context.TODO(), func(ctx context.Context, tx *db.ClusterTx) error {
		var err error
		serverName, err = tx.GetLocalNodeName(ctx)
		return err
	})
	if err != nil {
		return err
	}

	// Add our server cert to DB trust store.
	serverCert, err := util.LoadServerCert(d.os.VarDir)
	if err != nil {
		return err
	}
	// Update our own entry in the nodes table.
	logger.Infof("Adding local server certificate to global trust store for %q patch", name)
	err = d.db.Cluster.Transaction(context.TODO(), func(ctx context.Context, tx *db.ClusterTx) error {
		return cluster.EnsureServerCertificateTrusted(serverName, serverCert, tx)
	})
	if err != nil {
		return err
	}

	logger.Infof("Added local server certificate to global trust store for %q patch", name)

	// Check all other members have done the same.
	for {
		var err error
		var dbCerts []dbCluster.Certificate
		err = d.db.Cluster.Transaction(context.TODO(), func(ctx context.Context, tx *db.ClusterTx) error {
			dbCerts, err = dbCluster.GetCertificates(ctx, tx.Tx())
			return err
		})
		if err != nil {
			return err
		}

		trustedServerCerts := make(map[string]dbCluster.Certificate)

		for _, c := range dbCerts {
			if c.Type == certificate.TypeServer {
				trustedServerCerts[c.Name] = c
			}
		}

		var members []db.NodeInfo
		err = d.db.Cluster.Transaction(context.TODO(), func(ctx context.Context, tx *db.ClusterTx) error {
			members, err = tx.GetNodes(ctx)
			if err != nil {
				return fmt.Errorf("Failed getting cluster members: %w", err)
			}

			return nil
		})
		if err != nil {
			return err
		}

		missingCerts := false
		for _, member := range members {
			_, found := trustedServerCerts[member.Name]
			if !found {
				logger.Warnf("Missing trusted server certificate for cluster member %q", member.Name)
				missingCerts = true
				break
			}
		}

		if missingCerts {
			logger.Warnf("Waiting for %q patch to be applied on all cluster members", name)
			time.Sleep(time.Second)
			continue
		}

		logger.Info("Trusted server certificates found in trust store for all cluster members")
		break
	}

	// Now switch to using our server certificate for intra-cluster communication and load the trusted server
	// certificates for the other members into the in-memory trusted cache.
	logger.Infof("Set client certificate to server certificate %v", serverCert.Fingerprint())
	d.serverCertInt = serverCert
	updateIdentityCache(d)

	return nil
}

// patchNetworkACLRemoveDefaults removes the "default.action" and "default.logged" settings from network ACLs.
// It was decided that the user experience of having the default actions at the ACL level was confusing when using
// multiple ACLs, and that the interplay between conflicting default actions on multiple ACLs was difficult to
// understand. Instead it will be replace with a network and NIC level defaults settings.
func patchNetworkACLRemoveDefaults(name string, d *Daemon) error {
	var err error
	var projectNames []string

	// Get projects.
	err = d.db.Cluster.Transaction(context.TODO(), func(ctx context.Context, tx *db.ClusterTx) error {
		projectNames, err = dbCluster.GetProjectNames(ctx, tx.Tx())
		return err
	})
	if err != nil {
		return err
	}

	err = d.db.Cluster.Transaction(context.TODO(), func(ctx context.Context, tx *db.ClusterTx) error {
		// Get ACLs in projects.
		for _, projectName := range projectNames {
			aclNames, err := tx.GetNetworkACLs(ctx, projectName)
			if err != nil {
				return err
			}

			for _, aclName := range aclNames {
				aclID, acl, err := tx.GetNetworkACL(ctx, projectName, aclName)
				if err != nil {
					return err
				}

				modified := false

				// Remove the offending keys if found.
				_, found := acl.Config["default.action"]
				if found {
					delete(acl.Config, "default.action")
					modified = true
				}

				_, found = acl.Config["default.logged"]
				if found {
					delete(acl.Config, "default.logged")
					modified = true
				}

				// Write back modified config if needed.
				if modified {
					err = tx.UpdateNetworkACL(ctx, aclID, acl.Writable())
					if err != nil {
						return fmt.Errorf("Failed updating network ACL %d: %w", aclID, err)
					}
				}
			}
		}

		return nil
	})
	if err != nil {
		return err
	}

	return nil
}

// patchDBNodesAutoInc re-creates the nodes table id column as AUTOINCREMENT.
// Its done as a patch rather than a schema update so we can use PRAGMA foreign_keys = OFF without a transaction.
func patchDBNodesAutoInc(name string, d *Daemon) error {
	for {
		// Get state on every iteration in case of change, since this loop can run indefinitely.
		s := d.State()

		// Only apply patch if schema needs it.
		var schemaSQL string
		row := s.DB.Cluster.DB().QueryRow("SELECT sql FROM sqlite_master WHERE name = 'nodes'")
		err := row.Scan(&schemaSQL)
		if err != nil {
			return err
		}

		if strings.Contains(schemaSQL, "id INTEGER PRIMARY KEY AUTOINCREMENT NOT NULL") {
			logger.Debugf(`Skipping %q patch as "nodes" table id column already AUTOINCREMENT`, name)
			return nil // Nothing to do.
		}

		leaderInfo, err := s.LeaderInfo()
		if err != nil {
			return err
		}

		if leaderInfo.Leader {
			break // Apply change on leader node (or standalone node).
		}

		logger.Warnf("Waiting for %q patch to be applied on leader cluster member", name)
		time.Sleep(time.Second)
	}

	// Apply patch.
	_, err := d.State().DB.Cluster.DB().Exec(`
PRAGMA foreign_keys=OFF; -- So that integrity doesn't get in the way for now.
PRAGMA legacy_alter_table = ON; -- So that views referencing this table don't block change.

CREATE TABLE nodes_new (
	id INTEGER PRIMARY KEY AUTOINCREMENT NOT NULL,
	name TEXT NOT NULL,
	description TEXT DEFAULT '',
	address TEXT NOT NULL,
	schema INTEGER NOT NULL,
	api_extensions INTEGER NOT NULL,
	heartbeat DATETIME DEFAULT CURRENT_TIMESTAMP,
	state INTEGER NOT NULL DEFAULT 0,
	arch INTEGER NOT NULL DEFAULT 0 CHECK (arch > 0),
	failure_domain_id INTEGER DEFAULT NULL REFERENCES nodes_failure_domains (id) ON DELETE SET NULL,
	UNIQUE (name),
	UNIQUE (address)
);

INSERT INTO nodes_new (id, name, description, address, schema, api_extensions, heartbeat, state, arch, failure_domain_id)
	SELECT id, name, description, address, schema, api_extensions, heartbeat, state, arch, failure_domain_id FROM nodes;

DROP TABLE nodes;
ALTER TABLE nodes_new RENAME TO nodes;

PRAGMA foreign_keys=ON; -- Make sure we turn integrity checks back on.
PRAGMA legacy_alter_table = OFF; -- So views check integrity again.
`)

	return err
}

// patchVMRenameUUIDKey renames the volatile.vm.uuid key to volatile.uuid in instance and snapshot configs.
func patchVMRenameUUIDKey(name string, d *Daemon) error {
	oldUUIDKey := "volatile.vm.uuid"
	newUUIDKey := "volatile.uuid"

	s := d.State()

	return s.DB.Cluster.Transaction(context.TODO(), func(ctx context.Context, tx *db.ClusterTx) error {
		return tx.InstanceList(ctx, func(inst db.InstanceArgs, p api.Project) error {
			if inst.Type != instancetype.VM {
				return nil
			}

			uuid := inst.Config[oldUUIDKey]
			if uuid != "" {
				changes := map[string]string{
					oldUUIDKey: "",
					newUUIDKey: uuid,
				}

				logger.Debugf("Renaming config key %q to %q for VM %q (project %q)", oldUUIDKey, newUUIDKey, inst.Name, inst.Project)
				err := tx.UpdateInstanceConfig(inst.ID, changes)
				if err != nil {
					return fmt.Errorf("Failed renaming config key %q to %q for VM %q (project %q): %w", oldUUIDKey, newUUIDKey, inst.Name, inst.Project, err)
				}
			}

			snaps, err := tx.GetInstanceSnapshotsWithName(ctx, inst.Project, inst.Name)
			if err != nil {
				return err
			}

			for _, snap := range snaps {
				config, err := dbCluster.GetInstanceSnapshotConfig(ctx, tx.Tx(), snap.ID)
				if err != nil {
					return err
				}

				uuid := config[oldUUIDKey]
				if uuid != "" {
					changes := map[string]string{
						oldUUIDKey: "",
						newUUIDKey: uuid,
					}

					logger.Debugf("Renaming config key %q to %q for VM %q (project %q)", oldUUIDKey, newUUIDKey, snap.Name, snap.Project)
					err = tx.UpdateInstanceSnapshotConfig(snap.ID, changes)
					if err != nil {
						return fmt.Errorf("Failed renaming config key %q to %q for VM %q (project %q): %w", oldUUIDKey, newUUIDKey, snap.Name, snap.Project, err)
					}
				}
			}

			return nil
		})
	})
}

// patchThinpoolTypoFix renames any config incorrectly set config file entries due to the lvm.thinpool_name typo.
func patchThinpoolTypoFix(name string, d *Daemon) error {
	revert := revert.New()
	defer revert.Fail()

	// Setup a transaction.
	tx, err := d.db.Cluster.Begin()
	if err != nil {
		return fmt.Errorf("Failed to begin transaction: %w", err)
	}

	revert.Add(func() { _ = tx.Rollback() })

	// Fetch the IDs of all existing nodes.
	nodeIDs, err := query.SelectIntegers(context.TODO(), tx, "SELECT id FROM nodes")
	if err != nil {
		return fmt.Errorf("Failed to get IDs of current nodes: %w", err)
	}

	// Fetch the IDs of all existing lvm pools.
	poolIDs, err := query.SelectIntegers(context.TODO(), tx, "SELECT id FROM storage_pools WHERE driver='lvm'")
	if err != nil {
		return fmt.Errorf("Failed to get IDs of current lvm pools: %w", err)
	}

	for _, poolID := range poolIDs {
		// Fetch the config for this lvm pool and check if it has the lvm.thinpool_name.
		config, err := query.SelectConfig(context.TODO(), tx, "storage_pools_config", "storage_pool_id=? AND node_id IS NULL", poolID)
		if err != nil {
			return fmt.Errorf("Failed to fetch of lvm pool config: %w", err)
		}

		value, ok := config["lvm.thinpool_name"]
		if !ok {
			continue
		}

		// Delete the current key
		_, err = tx.Exec(`
DELETE FROM storage_pools_config WHERE key='lvm.thinpool_name' AND storage_pool_id=? AND node_id IS NULL
`, poolID)
		if err != nil {
			return fmt.Errorf("Failed to delete lvm.thinpool_name config: %w", err)
		}

		// Add the config entry for each node
		for _, nodeID := range nodeIDs {
			_, err := tx.Exec(`
INSERT INTO storage_pools_config(storage_pool_id, node_id, key, value)
  VALUES(?, ?, 'lvm.thinpool_name', ?)
`, poolID, nodeID, value)
			if err != nil {
				return fmt.Errorf("Failed to create lvm.thinpool_name node config: %w", err)
			}
		}
	}

	err = tx.Commit()
	if err != nil {
		return fmt.Errorf("Failed to commit transaction: %w", err)
	}

	revert.Success()
	return nil
}

// patchNetworkFANEnableNAT sets "ipv4.nat=true" on fan bridges that are missing the "ipv4.nat" setting.
// This prevents outbound connectivity breaking on existing fan networks now that the default behaviour of not
// having "ipv4.nat" set is to disable NAT (bringing in line with the non-fan bridge behavior and docs).
func patchNetworkFANEnableNAT(name string, d *Daemon) error {
	err := d.db.Cluster.Transaction(context.TODO(), func(ctx context.Context, tx *db.ClusterTx) error {
		projectNetworks, err := tx.GetCreatedNetworks(ctx)
		if err != nil {
			return err
		}

		for projectName, networks := range projectNetworks {
			for networkID, network := range networks {
				if network.Type != "bridge" {
					continue
				}

				if network.Config["bridge.mode"] != "fan" {
					continue
				}

				modified := false

				// Enable ipv4.nat if setting not specified.
				_, found := network.Config["ipv4.nat"]
				if !found {
					modified = true
					network.Config["ipv4.nat"] = "true"
				}

				if modified {
					err = tx.UpdateNetwork(ctx, projectName, network.Name, network.Description, network.Config)
					if err != nil {
						return fmt.Errorf("Failed setting ipv4.nat=true for fan network %q (%d): %w", network.Name, networkID, err)
					}

					logger.Debugf("Set ipv4.nat=true for fan network %q (%d)", network.Name, networkID)
				}
			}
		}

		return nil
	})
	if err != nil {
		return err
	}

	return nil
}

// patchNetworkOVNRemoveRoutes removes the "ipv4.routes.external" and "ipv6.routes.external" settings from OVN
// networks. It was decided that the OVN NIC level equivalent settings were sufficient.
func patchNetworkOVNRemoveRoutes(name string, d *Daemon) error {
	err := d.db.Cluster.Transaction(context.TODO(), func(ctx context.Context, tx *db.ClusterTx) error {
		projectNetworks, err := tx.GetCreatedNetworks(ctx)
		if err != nil {
			return err
		}

		for projectName, networks := range projectNetworks {
			for networkID, network := range networks {
				if network.Type != "ovn" {
					continue
				}

				modified := false

				// Ensure existing behaviour of having NAT enabled if IP address was set.
				_, found := network.Config["ipv4.routes.external"]
				if found {
					modified = true
					delete(network.Config, "ipv4.routes.external")
				}

				_, found = network.Config["ipv6.routes.external"]
				if found {
					modified = true
					delete(network.Config, "ipv6.routes.external")
				}

				if modified {
					err = tx.UpdateNetwork(ctx, projectName, network.Name, network.Description, network.Config)
					if err != nil {
						return fmt.Errorf("Failed removing OVN external route settings for %q (%d): %w", network.Name, networkID, err)
					}

					logger.Debugf("Removing external route settings for OVN network %q (%d)", network.Name, networkID)
				}
			}
		}

		return nil
	})
	if err != nil {
		return err
	}

	return nil
}

// patchNetworkOVNEnableNAT adds "ipv4.nat" and "ipv6.nat" keys set to "true" to OVN networks if not present.
// This is to ensure existing networks retain the old behaviour of always having NAT enabled as we introduce
// the new NAT settings which default to disabled if not specified.
// patchNetworkCearBridgeVolatileHwaddr removes the unsupported `volatile.bridge.hwaddr` config key from networks.
func patchNetworkOVNEnableNAT(name string, d *Daemon) error {
	err := d.db.Cluster.Transaction(context.TODO(), func(ctx context.Context, tx *db.ClusterTx) error {
		projectNetworks, err := tx.GetCreatedNetworks(ctx)
		if err != nil {
			return err
		}

		for projectName, networks := range projectNetworks {
			for networkID, network := range networks {
				if network.Type != "ovn" {
					continue
				}

				modified := false

				// Ensure existing behaviour of having NAT enabled if IP address was set.
				if network.Config["ipv4.address"] != "" && network.Config["ipv4.nat"] == "" {
					modified = true
					network.Config["ipv4.nat"] = "true"
				}

				if network.Config["ipv6.address"] != "" && network.Config["ipv6.nat"] == "" {
					modified = true
					network.Config["ipv6.nat"] = "true"
				}

				if modified {
					err = tx.UpdateNetwork(ctx, projectName, network.Name, network.Description, network.Config)
					if err != nil {
						return fmt.Errorf("Failed saving OVN NAT settings for %q (%d): %w", network.Name, networkID, err)
					}

					logger.Debugf("Enabling NAT for OVN network %q (%d)", network.Name, networkID)
				}
			}
		}

		return nil
	})
	if err != nil {
		return err
	}

	return nil
}

// Moves backups from shared.VarPath("backups") to shared.VarPath("backups", "instances").
func patchMoveBackupsInstances(name string, d *Daemon) error {
	backupsPathBase := d.State().BackupsStoragePath()
	if !shared.PathExists(backupsPathBase) {
		return nil // Nothing to do, no backups directory.
	}

	backupsPath := filepath.Join(backupsPathBase, "instances")

	err := os.MkdirAll(backupsPath, 0700)
	if err != nil {
		return fmt.Errorf("Failed creating instances backup directory %q: %w", backupsPath, err)
	}

	backups, err := os.ReadDir(backupsPathBase)
	if err != nil {
		return fmt.Errorf("Failed listing existing backup directory %q: %w", backupsPathBase, err)
	}

	for _, backupDir := range backups {
		if backupDir.Name() == "instances" || strings.HasPrefix(backupDir.Name(), backup.WorkingDirPrefix) {
			continue // Don't try and move our new instances directory or temporary directories.
		}

		oldPath := filepath.Join(backupsPathBase, backupDir.Name())
		newPath := filepath.Join(backupsPath, backupDir.Name())
		logger.Debugf("Moving backup from %q to %q", oldPath, newPath)
		err = os.Rename(oldPath, newPath)
		if err != nil {
			return fmt.Errorf("Failed moving backup from %q to %q: %w", oldPath, newPath, err)
		}
	}

	return nil
}

func patchGenericStorage(name string, d *Daemon) error {
	return storagePools.Patch(d.State(), name)
}

func patchGenericNetwork(f func(name string, d *Daemon) error) func(name string, d *Daemon) error {
	return func(name string, d *Daemon) error {
		err := network.PatchPreCheck()
		if err != nil {
			return err
		}

		return f(name, d)
	}
}

func patchClusteringDropDatabaseRole(name string, d *Daemon) error {
	return d.State().DB.Cluster.Transaction(context.TODO(), func(ctx context.Context, tx *db.ClusterTx) error {
		members, err := tx.GetNodes(ctx)
		if err != nil {
			return fmt.Errorf("Failed getting cluster members: %w", err)
		}

		for _, member := range members {
			err := tx.UpdateNodeRoles(member.ID, nil)
			if err != nil {
				return err
			}
		}
		return nil
	})
}

// patchNetworkClearBridgeVolatileHwaddr removes the unsupported `volatile.bridge.hwaddr` config key from networks.
func patchNetworkClearBridgeVolatileHwaddr(name string, d *Daemon) error {
	// Use api.ProjectDefaultName, as bridge networks don't support projects.
	projectName := api.ProjectDefaultName

	err := d.db.Cluster.Transaction(context.TODO(), func(ctx context.Context, tx *db.ClusterTx) error {
		// Get the list of networks.
		networks, err := tx.GetNetworks(ctx, projectName)
		if err != nil {
			return fmt.Errorf("Failed loading networks for network_clear_bridge_volatile_hwaddr patch: %w", err)
		}

		for _, networkName := range networks {
			_, net, _, err := tx.GetNetworkInAnyState(ctx, projectName, networkName)
			if err != nil {
				return fmt.Errorf("Failed loading network %q for network_clear_bridge_volatile_hwaddr patch: %w", networkName, err)
			}

			if net.Config["volatile.bridge.hwaddr"] != "" {
				delete(net.Config, "volatile.bridge.hwaddr")
				err = tx.UpdateNetwork(ctx, projectName, net.Name, net.Description, net.Config)
				if err != nil {
					return fmt.Errorf("Failed updating network %q for network_clear_bridge_volatile_hwaddr patch: %w", networkName, err)
				}
			}
		}

		return nil
	})
	if err != nil {
		return err
	}

	return nil
}

// patchStorageRenameCustomISOBlockVolumes renames existing custom ISO volumes by adding the ".iso" suffix so they can be distinguished from regular custom block volumes.
// This patch doesn't use the patchGenericStorage function because the storage drivers themselves aren't aware of custom ISO volumes.
func patchStorageRenameCustomISOBlockVolumes(name string, d *Daemon) error {
	// Superseded by patchStorageRenameCustomISOBlockVolumesV2.
	return nil
}

// patchZfsSetContentTypeUserProperty adds the `lxd:content_type` user property to custom storage volumes. In case of recovery, this allows for proper detection of block-mode enabled volumes.
func patchZfsSetContentTypeUserProperty(name string, d *Daemon) error {
	s := d.State()

	var pools []string

	err := s.DB.Cluster.Transaction(context.TODO(), func(ctx context.Context, tx *db.ClusterTx) error {
		var err error

		// Get all storage pool names.
		pools, err = tx.GetStoragePoolNames(ctx)

		return err
	})
	if err != nil {
		// Skip the rest of the patch if no storage pools were found.
		if api.StatusErrorCheck(err, http.StatusNotFound) {
			return nil
		}

		return fmt.Errorf("Failed getting storage pool names: %w", err)
	}

	volTypeCustom := dbCluster.StoragePoolVolumeTypeCustom
	customPoolVolumes := make(map[string][]*db.StorageVolume, 0)

	err = s.DB.Cluster.Transaction(s.ShutdownCtx, func(ctx context.Context, tx *db.ClusterTx) error {
		for _, pool := range pools {
			// Get storage pool ID.
			poolID, err := tx.GetStoragePoolID(ctx, pool)
			if err != nil {
				return fmt.Errorf("Failed getting storage pool ID of pool %q: %w", pool, err)
			}

			// Get the pool's custom storage volumes.
			customVolumes, err := tx.GetStorageVolumes(ctx, false, db.StorageVolumeFilter{Type: &volTypeCustom, PoolID: &poolID})
			if err != nil {
				return fmt.Errorf("Failed getting custom storage volumes of pool %q: %w", pool, err)
			}

			if customPoolVolumes[pool] == nil {
				customPoolVolumes[pool] = []*db.StorageVolume{}
			}

			customPoolVolumes[pool] = append(customPoolVolumes[pool], customVolumes...)
		}

		return nil
	})
	if err != nil {
		return err
	}

	for poolName, volumes := range customPoolVolumes {
		// Load storage pool.
		p, err := storagePools.LoadByName(s, poolName)
		if err != nil {
			return fmt.Errorf("Failed loading pool %q: %w", poolName, err)
		}

		if p.Driver().Info().Name != "zfs" {
			continue
		}

		for _, vol := range volumes {
			// Only consider volumes local to this server.
			if s.ServerClustered && vol.Location != s.ServerName {
				continue
			}

			zfsPoolName := p.Driver().Config()["zfs.pool_name"]
			if zfsPoolName != "" {
				poolName = zfsPoolName
			}

			zfsVolName := fmt.Sprintf("%s/%s/%s", poolName, storageDrivers.VolumeTypeCustom, project.StorageVolume(vol.Project, vol.Name))

			_, err = shared.RunCommandContext(d.shutdownCtx, "zfs", "set", "lxd:content_type="+vol.ContentType, zfsVolName)
			if err != nil {
				logger.Debug("Failed setting lxd:content_type property", logger.Ctx{"name": zfsVolName, "err": err})
			}
		}
	}

	return nil
}

// patchStorageZfsUnsetInvalidBlockSettings removes invalid block settings from volumes.
func patchStorageZfsUnsetInvalidBlockSettings(_ string, d *Daemon) error {
	// Superseded by patchStorageZfsUnsetInvalidBlockSettingsV2.
	return nil
}

// patchStorageZfsUnsetInvalidBlockSettingsV2 removes invalid block settings from volumes.
// This patch fixes the previous one.
// - Handle non-clusted environments correctly.
// - Always remove block.* settings from VMs.
func patchStorageZfsUnsetInvalidBlockSettingsV2(_ string, d *Daemon) error {
	s := d.State()

	var pools []string

	err := s.DB.Cluster.Transaction(context.TODO(), func(ctx context.Context, tx *db.ClusterTx) error {
		var err error

		// Get all storage pool names.
		pools, err = tx.GetStoragePoolNames(ctx)

		return err
	})
	if err != nil {
		// Skip the rest of the patch if no storage pools were found.
		if api.StatusErrorCheck(err, http.StatusNotFound) {
			return nil
		}

		return fmt.Errorf("Failed getting storage pool names: %w", err)
	}

	volTypeCustom := dbCluster.StoragePoolVolumeTypeCustom
	volTypeVM := dbCluster.StoragePoolVolumeTypeVM

	poolIDNameMap := make(map[int64]string, 0)
	poolVolumes := make(map[int64][]*db.StorageVolume, 0)

	err = s.DB.Cluster.Transaction(s.ShutdownCtx, func(ctx context.Context, tx *db.ClusterTx) error {
		for _, pool := range pools {
			// Get storage pool ID.
			poolID, err := tx.GetStoragePoolID(ctx, pool)
			if err != nil {
				return fmt.Errorf("Failed getting storage pool ID of pool %q: %w", pool, err)
			}

			driverName, err := tx.GetStoragePoolDriver(ctx, poolID)
			if err != nil {
				return fmt.Errorf("Failed getting storage pool driver of pool %q: %w", pool, err)
			}

			if driverName != "zfs" {
				continue
			}

			// Get the pool's custom storage volumes.
			volumes, err := tx.GetStorageVolumes(ctx, false, db.StorageVolumeFilter{Type: &volTypeCustom, PoolID: &poolID}, db.StorageVolumeFilter{Type: &volTypeVM, PoolID: &poolID})
			if err != nil {
				return fmt.Errorf("Failed getting custom storage volumes of pool %q: %w", pool, err)
			}

			if poolVolumes[poolID] == nil {
				poolVolumes[poolID] = []*db.StorageVolume{}
			}

			poolIDNameMap[poolID] = pool
			poolVolumes[poolID] = append(poolVolumes[poolID], volumes...)
		}

		return nil
	})
	if err != nil {
		return err
	}

	var volType dbCluster.StoragePoolVolumeType

	for pool, volumes := range poolVolumes {
		for _, vol := range volumes {
			// Only consider volumes local to this server.
			if s.ServerClustered && vol.Location != s.ServerName {
				continue
			}

			config := vol.Config

			// Only check zfs.block_mode for custom volumes. VMs should never have any block.* settings
			// regardless of the zfs.block_mode setting.
			if shared.IsTrue(config["zfs.block_mode"]) && vol.Type == dbCluster.StoragePoolVolumeTypeNameCustom {
				continue
			}

			update := false
			for _, k := range []string{"block.filesystem", "block.mount_options"} {
				_, found := config[k]
				if found {
					delete(config, k)
					update = true
				}
			}

			if !update {
				continue
			}

			switch vol.Type {
			case dbCluster.StoragePoolVolumeTypeNameVM:
				volType = volTypeVM
			case dbCluster.StoragePoolVolumeTypeNameCustom:
				volType = volTypeCustom
			default:
				continue
			}

			err = s.DB.Cluster.Transaction(context.TODO(), func(ctx context.Context, tx *db.ClusterTx) error {
				return tx.UpdateStoragePoolVolume(ctx, vol.Project, vol.Name, volType, pool, vol.Description, config)
			})
			if err != nil {
				return fmt.Errorf("Failed updating volume %q in project %q on pool %q: %w", vol.Name, vol.Project, poolIDNameMap[pool], err)
			}
		}
	}

	return nil
}

// patchStorageUnsetInvalidBlockSettings removes invalid block settings from LVM and Ceph RBD volumes.
func patchStorageUnsetInvalidBlockSettings(_ string, d *Daemon) error {
	// This patch is superseded by patchStorageUnsetInvalidBlockSettingsV2.
	// In its earlier version the patch might not have been applied due to leader election.
	return nil
}

// patchRemoveCandidRBACConfigKeys removes all Candid and RBAC related configuration from the database.
func patchRemoveCandidRBACConfigKeys(_ string, d *Daemon) error {
	s := d.State()
	err := s.DB.Cluster.Transaction(s.ShutdownCtx, func(ctx context.Context, tx *db.ClusterTx) error {
		return tx.UpdateClusterConfig(map[string]string{
			"candid.api.url":         "",
			"candid.api.key":         "",
			"candid.expiry":          "",
			"candid.domains":         "",
			"rbac.api.url":           "",
			"rbac.api.key":           "",
			"rbac.expiry":            "",
			"rbac.agent.url":         "",
			"rbac.agent.username":    "",
			"rbac.agent.private_key": "",
			"rbac.agent.public_key":  "",
		})
	})
	if err != nil {
		return fmt.Errorf("Failed to remove RBAC and Candid configuration keys: %w", err)
	}

	return nil
}

// patchStorageSetVolumeUUID sets a unique volatile.uuid field for each volume and its snapshots.
func patchStorageSetVolumeUUID(_ string, d *Daemon) error {
	// This patch is superseded by patchStorageSetVolumeUUIDV2.
	// In its earlier version the patch might not have been applied due to leader election.
	return nil
}

// patchStorageSetVolumeUUIDV2 sets a unique volatile.uuid field for each volume and its snapshots using an idempotent SQL query.
func patchStorageSetVolumeUUIDV2(_ string, d *Daemon) error {
	type volumeConfigEntry struct {
		id    string
		value *string
	}

	// Gets a list of `volatile.uuid` settings for all storage volumes.
	getVolumeUUIDs := func(volumesTable string, volumesConfigTable string, volumesConfigTableID string) ([]volumeConfigEntry, error) {
		rows, err := d.State().DB.Cluster.DB().QueryContext(d.shutdownCtx, fmt.Sprintf(`
SELECT %[1]s.id, %[2]s.value
FROM %[1]s
	LEFT JOIN %[2]s
		ON %[2]s.%[3]s = %[1]s.id
		AND %[2]s.key = "volatile.uuid"
		`, volumesTable, volumesConfigTable, volumesConfigTableID))
		if err != nil {
			return nil, err
		}

		defer func() { _ = rows.Close() }()

		var volumeUUIDs []volumeConfigEntry

		for rows.Next() {
			var r volumeConfigEntry
			err = rows.Scan(&r.id, &r.value)
			if err != nil {
				return nil, fmt.Errorf("Failed to scan row into struct: %w", err)
			}

			volumeUUIDs = append(volumeUUIDs, r)
		}

		return volumeUUIDs, nil
	}

	// Sets a volume's `volatile.uuid` config setting.
	setVolumeUUID := func(volumeID string, volumesConfigTable string, volumesConfigTableID string) error {
		_, err := d.State().DB.Cluster.DB().ExecContext(d.shutdownCtx, fmt.Sprintf(`
INSERT OR IGNORE INTO %s (%s, key, value) VALUES (?, "volatile.uuid", ?)
	`, volumesConfigTable, volumesConfigTableID), volumeID, uuid.New().String())
		return err
	}

	// Get the "volatile.uuid" setting of all storage volumes.
	volumeUUIDs, err := getVolumeUUIDs("storage_volumes", "storage_volumes_config", "storage_volume_id")
	if err != nil {
		return err
	}

	// Set a new "volatile.uuid" for all volumes which are missing the config key.
	for _, volumeUUID := range volumeUUIDs {
		if volumeUUID.value == nil {
			err := setVolumeUUID(volumeUUID.id, "storage_volumes_config", "storage_volume_id")
			if err != nil {
				return err
			}
		}
	}

	// Get the "volatile.uuid" setting of all storage volume snapshots.
	volumeSnapshotsUUIDs, err := getVolumeUUIDs("storage_volumes_snapshots", "storage_volumes_snapshots_config", "storage_volume_snapshot_id")
	if err != nil {
		return err
	}

	// Set a new "volatile.uuid" for all volumes which are missing the config key.
	for _, volumeSnapshotUUID := range volumeSnapshotsUUIDs {
		if volumeSnapshotUUID.value == nil {
			err := setVolumeUUID(volumeSnapshotUUID.id, "storage_volumes_snapshots_config", "storage_volume_snapshot_id")
			if err != nil {
				return err
			}
		}
	}

	// Get the "volatile.uuid" setting of all storage buckets.
	bucketUUIDs, err := getVolumeUUIDs("storage_buckets", "storage_buckets_config", "storage_bucket_id")
	if err != nil {
		return err
	}

	// Set a new "volatile.uuid" for all buckets which are missing the config key.
	for _, bucketUUID := range bucketUUIDs {
		if bucketUUID.value == nil {
			err := setVolumeUUID(bucketUUID.id, "storage_buckets_config", "storage_bucket_id")
			if err != nil {
				return err
			}
		}
	}

	return nil
}

// patchStorageRenameCustomISOBlockVolumesV2 renames existing custom ISO volumes by adding the ".iso" suffix so they can be distinguished from regular custom block volumes.
// This patch doesn't use the patchGenericStorage function because the storage drivers themselves aren't aware of custom ISO volumes.
func patchStorageRenameCustomISOBlockVolumesV2(name string, d *Daemon) error {
	s := d.State()

	var pools []string

	err := s.DB.Cluster.Transaction(context.TODO(), func(ctx context.Context, tx *db.ClusterTx) error {
		var err error

		// Get all storage pool names.
		pools, err = tx.GetStoragePoolNames(ctx)

		return err
	})
	if err != nil {
		// Skip the rest of the patch if no storage pools were found.
		if api.StatusErrorCheck(err, http.StatusNotFound) {
			return nil
		}

		return fmt.Errorf("Failed getting storage pool names: %w", err)
	}

	volTypeCustom := dbCluster.StoragePoolVolumeTypeCustom
	customPoolVolumes := make(map[string][]*db.StorageVolume, 0)

	err = s.DB.Cluster.Transaction(s.ShutdownCtx, func(ctx context.Context, tx *db.ClusterTx) error {
		for _, pool := range pools {
			// Get storage pool ID.
			poolID, err := tx.GetStoragePoolID(ctx, pool)
			if err != nil {
				return fmt.Errorf("Failed getting storage pool ID of pool %q: %w", pool, err)
			}

			// Get the pool's custom storage volumes.
			customVolumes, err := tx.GetStorageVolumes(ctx, false, db.StorageVolumeFilter{Type: &volTypeCustom, PoolID: &poolID})
			if err != nil {
				return fmt.Errorf("Failed getting custom storage volumes of pool %q: %w", pool, err)
			}

			if customPoolVolumes[pool] == nil {
				customPoolVolumes[pool] = []*db.StorageVolume{}
			}

			customPoolVolumes[pool] = append(customPoolVolumes[pool], customVolumes...)
		}

		return nil
	})
	if err != nil {
		return err
	}

	isSelectedPatchMember, err := selectedPatchClusterMember(s)
	if err != nil {
		return err
	}

	for poolName, volumes := range customPoolVolumes {
		// Load storage pool.
		p, err := storagePools.LoadByName(s, poolName)
		if err != nil {
			return fmt.Errorf("Failed loading pool %q: %w", poolName, err)
		}

		isRemotePool := p.Driver().Info().Remote

		// Ensure the renaming is done only on the selected patch cluster member for remote storage pools.
		if isRemotePool && !isSelectedPatchMember {
			continue
		}

		for _, vol := range volumes {
			// Skip volumes on local pools that are on other servers.
			if !isRemotePool && s.ServerClustered && vol.Location != s.ServerName {
				continue
			}

			// Exclude non-ISO custom volumes.
			if vol.ContentType != dbCluster.StoragePoolVolumeContentTypeNameISO {
				continue
			}

			// The existing volume using the actual *.iso suffix has ContentTypeISO.
			existingVol := storageDrivers.NewVolume(p.Driver(), p.Name(), storageDrivers.VolumeTypeCustom, storageDrivers.ContentTypeISO, project.StorageVolume(vol.Project, vol.Name), nil, nil)

			hasVol, err := p.Driver().HasVolume(existingVol)
			if err != nil {
				return fmt.Errorf("Failed to check if volume %q exists in pool %q: %w", existingVol.Name(), p.Name(), err)
			}

			// patchStorageRenameCustomISOBlockVolumes might have already set the *.iso suffix.
			// Check if the storage volume isn't already renamed.
			if hasVol {
				continue
			}

			// We need to use ContentTypeBlock here in order for the driver to figure out the correct (old) location.
			oldVol := storageDrivers.NewVolume(p.Driver(), p.Name(), storageDrivers.VolumeTypeCustom, storageDrivers.ContentTypeBlock, project.StorageVolume(vol.Project, vol.Name), nil, nil)

			err = p.Driver().RenameVolume(oldVol, oldVol.Name()+".iso", nil)
			if err != nil {
				return fmt.Errorf("Failed to rename volume %q in pool %q: %w", oldVol.Name(), p.Name(), err)
			}
		}
	}

	return nil
}

// patchStorageUnsetInvalidBlockSettingsV2 removes invalid block settings from LVM and Ceph RBD volumes.
// Its using an idempotent SQL query.
func patchStorageUnsetInvalidBlockSettingsV2(_ string, d *Daemon) error {
	// Use a subquery to get all volumes matching the criteria
	// as dqlite doesn't understand the `DELETE FROM xyz JOIN ...` syntax.
	_, err := d.State().DB.Cluster.DB().ExecContext(d.shutdownCtx, `
DELETE FROM storage_volumes_config
	WHERE storage_volumes_config.storage_volume_id IN (
		SELECT storage_volumes.id FROM storage_volumes
			LEFT JOIN storage_pools ON storage_pools.id = storage_volumes.storage_pool_id
				WHERE storage_volumes.type = 2
				AND storage_volumes.content_type = 1
				AND storage_pools.driver IN ("lvm", "ceph")
	)
	AND storage_volumes_config.key IN ("block.filesystem", "block.mount_options")
	`)
	return err
}

// patchEntityTypeInstanceSnapshotOnDeleteTriggerTypoFix drops the misspelled on_instance_snaphot_delete trigger on all cluster members, if it exists.
func patchEntityTypeInstanceSnapshotOnDeleteTriggerTypoFix(_ string, d *Daemon) error {
	var err error
	s := d.State()
	err = s.DB.Cluster.Transaction(s.ShutdownCtx, func(ctx context.Context, tx *db.ClusterTx) error {
		_, err = tx.Tx().Exec(`DROP TRIGGER IF EXISTS on_instance_snaphot_delete`)
		return err
	})
	if err != nil {
		return fmt.Errorf("Failed to remove trigger: %w", err)
	}

	return nil
}

// patchInstanceRemoveVolatileLastStateIPAddresses removes the volatile.*.last_state.ip_addresses config key from instances.
func patchInstanceRemoveVolatileLastStateIPAddresses(_ string, d *Daemon) error {
	s := d.State()

	err := s.DB.Cluster.Transaction(s.ShutdownCtx, func(ctx context.Context, tx *db.ClusterTx) error {
		_, err := tx.Tx().ExecContext(ctx, `
			DELETE FROM instances_config WHERE id IN(
				SELECT instances_config.id
				FROM instances_config
				JOIN instances ON instances.id = instances_config.instance_id
				JOIN nodes ON nodes.id = instances.node_id
				WHERE key LIKE 'volatile.%.last_state.ip_addresses'
				AND nodes.name = ?
			)
		`, s.ServerName)
		if err != nil {
			return err
		}

		_, err = tx.Tx().ExecContext(ctx, `
			DELETE FROM instances_snapshots_config WHERE id IN(
				SELECT instances_snapshots_config.id
				FROM instances_snapshots_config
				JOIN instances_snapshots ON instances_snapshots.id = instances_snapshots_config.instance_snapshot_id
				JOIN instances ON instances.id = instances_snapshots.instance_id
				JOIN nodes ON nodes.id = instances.node_id
				WHERE key LIKE 'volatile.%.last_state.ip_addresses'
				AND nodes.name = ?
			)
		`, s.ServerName)
		if err != nil {
			return err
		}

		return nil
	})
	if err != nil {
		return fmt.Errorf("Failed removing volatile.*.last_state.ip_addresses config keys: %w", err)
	}

	return nil
}

func patchSplitIdentityCertificateEntityTypes(_ string, d *Daemon) error {
	s := d.State()
	err := s.DB.Cluster.Transaction(s.ShutdownCtx, func(ctx context.Context, tx *db.ClusterTx) error {
		// Notes:
		// - We don't need to handle warnings, there are no warnings for identities.
		// - No permissions have been created for OIDC identities against the certificate entity type, because the database
		//   definition for the certificate entity type ensures that the authentication method is TLS.
		// - We only need to fix permissions defined with the "identity" entity type that are certificates.

		// Select all permissions with entity type = "identity", that really are certificates (auth_method = "tls")
		// and set their entity type to "certificate" instead. Use "UPDATE OR REPLACE" in case of UNIQUE constraint violation.
		stmt := `
UPDATE OR REPLACE auth_groups_permissions
	SET entity_type = ?
	WHERE id IN (
	    SELECT auth_groups_permissions.id FROM auth_groups_permissions
			JOIN identities ON auth_groups_permissions.entity_id = identities.id
			WHERE auth_groups_permissions.entity_type = ?
			AND identities.auth_method = ?
	)
`

		// Set entity type to:
		certificateEntityTypeCode, _ := dbCluster.EntityType(entity.TypeCertificate).Value()
		// where entity type is:
		identityEntityTypeCode, _ := dbCluster.EntityType(entity.TypeIdentity).Value()
		// and authentication method is:
		tlsAuthMethodCode, _ := dbCluster.AuthMethod(api.AuthenticationMethodTLS).Value()
		_, err := tx.Tx().Exec(stmt, []any{certificateEntityTypeCode, identityEntityTypeCode, tlsAuthMethodCode}...)
		return err
	})
	if err != nil {
		return fmt.Errorf("Failed to redefine certificate and identity entity types: %w", err)
	}

	return nil
}

// patchUnsetPowerFlexSDTSetting unsets the powerflex.sdt setting from all storage pools configs.
// The address used inside the config key was populated for all PowerFlex storage pools using the nvme mode.
// The single address was used together with the "nvme connect-all" command to discover the remaining SDTs to connect to all of them.
// Unsetting this key, discovering all SDTs from PowerFlex REST API and connecting to all of them using
// the "nvme connect" command has the exact same effect.
func patchUnsetPowerFlexSDTSetting(_ string, d *Daemon) error {
	_, err := d.State().DB.Cluster.DB().ExecContext(d.shutdownCtx, `
DELETE FROM storage_pools_config WHERE key = "powerflex.sdt"
	`)
	return err
}

// patchOIDCGroupsClaimScope adds the contents of oidc.groups.claim to the new configuration for oidc.scopes if present.
// The oidc.groups.claim value was initially added to scopes but shouldn't have been. This patch will allow users with
// working identity provider group mappings to continue using them by continuing to request the claim as an additional
// scope.
func patchOIDCGroupsClaimScope(_ string, d *Daemon) error {
	err := d.State().DB.Cluster.Transaction(d.shutdownCtx, func(ctx context.Context, tx *db.ClusterTx) error {
		// Get current configuration.
		globalConfig, err := clusterConfig.Load(ctx, tx)
		if err != nil {
			return err
		}

		// Get the groups claim and scopes (these will just be the default values at the time of the patch)
		_, _, _, scopes, _, groupsClaim, _ := globalConfig.OIDCServer()

		// If the groups claim is not set, or this patch was already run on another member and the groups claim is
		// already present in the list of scopes, then there is nothing to do.
		if groupsClaim == "" || slices.Contains(scopes, groupsClaim) {
			return nil
		}

		// Add the groups claim as an additional scope.
		// The groups claim still needs to be set to extract group values from the token claims or userinfo.
		oidcScopes := append(scopes, groupsClaim)
		_, err = globalConfig.Patch(tx, map[string]any{
			"oidc.scopes": strings.Join(oidcScopes, " "),
		})

		return err
	})
	if err != nil {
		return fmt.Errorf("Failed to configure oidc.groups.claim as an OIDC scope: %w", err)
	}

	return nil
}

// patchDefaultStoragePermissions re-applies the default modes to all storage pools.
func patchDefaultStoragePermissions(_ string, d *Daemon) error {
	s := d.State()

	var pools []string

	err := s.DB.Cluster.Transaction(s.ShutdownCtx, func(ctx context.Context, tx *db.ClusterTx) error {
		var err error

		// Get all storage pool names.
		pools, err = tx.GetStoragePoolNames(ctx)

		return err
	})
	if err != nil {
		// Skip the rest of the patch if no storage pools were found.
		if api.StatusErrorCheck(err, http.StatusNotFound) {
			return nil
		}

		return fmt.Errorf("Failed getting storage pool names: %w", err)
	}

	for _, pool := range pools {
		for _, volEntry := range storageDrivers.BaseDirectories {
			for _, volDir := range volEntry.Paths {
				path := storageDrivers.GetPoolMountPath(pool) + "/" + volDir

				err := os.Chmod(path, volEntry.Mode)
				if err != nil && !errors.Is(err, fs.ErrNotExist) {
					return fmt.Errorf("Failed to set directory mode %q: %w", path, err)
				}
			}
		}
	}

	return nil
}

// patchUpdatePowerFlexSnapshotPrefix adds the snapshot prefix to snapshots which actually belong to
// LXD volumes and were not created through the powerflex.snapshot_copy=true setting.
func patchUpdatePowerFlexSnapshotPrefix(_ string, d *Daemon) error {
	s := d.State()

	isSelectedPatchMember, err := selectedPatchClusterMember(s)
	if err != nil {
		return err
	}

	// Only run the patch on the selected member to ensure the change is only ever performed once on the
	// remote storage which is shared across all cluster members.
	if !isSelectedPatchMember {
		return nil
	}

	// Cache a list of snapshots, by pool and volume.
	poolVolumesSnapshots := make(map[string]map[*db.StorageVolume][]db.StorageVolumeArgs)

	err = d.State().DB.Cluster.Transaction(context.TODO(), func(ctx context.Context, tx *db.ClusterTx) error {
		var err error

		// Get all storage pool names.
		pools, _, err := tx.GetStoragePools(ctx, nil)
		if err != nil {
			// Skip the rest of the patch if no storage pools were found.
			if api.StatusErrorCheck(err, http.StatusNotFound) {
				return nil
			}

			return err
		}

		for poolID, pool := range pools {
			// Skip all pools which don't use the powerflex driver.
			if pool.Driver != "powerflex" {
				continue
			}

			poolVolumesSnapshots[pool.Name] = make(map[*db.StorageVolume][]db.StorageVolumeArgs)

			volumes, err := tx.GetStorageVolumes(ctx, false, db.StorageVolumeFilter{PoolID: &poolID})
			if err != nil {
				return fmt.Errorf("Failed getting storage volumes for pool %q: %w", pool.Name, err)
			}

			for _, volume := range volumes {
				volType, err := dbCluster.StoragePoolVolumeTypeFromName(volume.Type)
				if err != nil {
					return err
				}

				snapshots, err := tx.GetLocalStoragePoolVolumeSnapshotsWithType(ctx, volume.Project, volume.Name, volType, poolID)
				if err != nil {
					return err
				}

				poolVolumesSnapshots[pool.Name][volume] = snapshots
			}
		}

		return nil
	})
	if err != nil {
		return err
	}

	// Iterate over the pools, volumes and snapshots.
	for poolName, volumesSnapshots := range poolVolumesSnapshots {
		p, err := storagePools.LoadByName(s, poolName)
		if err != nil {
			return fmt.Errorf("Failed loading pool %q: %w", poolName, err)
		}

		var snapVols []storageDrivers.Volume

		for volume, snapshots := range volumesSnapshots {
			for _, snapshot := range snapshots {
				snapshotName := storageDrivers.GetSnapshotVolumeName(volume.Name, snapshot.Name)
				snapshotStorageName := project.StorageVolume(volume.Project, snapshotName)

				dbVolType, err := dbCluster.StoragePoolVolumeTypeFromName(volume.Type)
				if err != nil {
					return err
				}

				// Get the right storage level volume type.
				// The volume might either be a container, VM or custom snapshot.
				volType := storagePools.VolumeDBTypeToType(dbVolType)

				snapVol := storageDrivers.NewVolume(p.Driver(), p.Name(), volType, storageDrivers.ContentType(volume.ContentType), snapshotStorageName, snapshot.Config, p.ToAPI().Config)
				snapVols = append(snapVols, snapVol)
			}
		}

		// Invoke the driver level patch function.
		// We are passing a list of volumes which require patching the snapshot prefix.
		err = storageDrivers.PatchUpdatePowerFlexSnapshotPrefix(p.Driver(), snapVols)
		if err != nil {
			return fmt.Errorf("Failed patching volume snapshot prefixes on pool %q: %w", poolName, err)
		}
	}

	return nil
}

func patchEventEntitlementNames(name string, d *Daemon) error {
	s := d.State()
	return s.DB.Cluster.Transaction(d.shutdownCtx, func(ctx context.Context, tx *db.ClusterTx) error {
		q := `UPDATE auth_groups_permissions SET entitlement = ? WHERE entitlement = ? AND entity_type = ?`

		// Rename `can_view_privileged_events` on `server` to `can_view_events`.
		_, err := tx.Tx().ExecContext(ctx, q, auth.EntitlementCanViewEvents, "can_view_privileged_events", dbCluster.EntityType(entity.TypeServer))
		if err != nil {
			return err
		}

		return nil
	})
}

// reattachSharedDevLXDMount re-establishes the devLXD bind-mount that the daemon
// shares with a running container.
//
// /dev/lxd is a bind-mount, made in the container's mount namespace, of a tmpfs
// that LXD mounts in its own. When LXD runs from the snap that per-snap namespace
// is discarded on every refresh, so the incoming daemon can come up with a brand
// new filesystem while a container that survived the refresh still holds a
// bind-mount of the previous one. Such a container ends up with an empty /dev/lxd,
// because the outgoing daemon unlinked the devLXD socket on its way down.
//
// This is a no-op whenever the container's mount and the daemon's current
// filesystem are still backed by the same device ID — the common case once devlxd
// persists across a refresh, or when the container was started by the currently
// running daemon.  See issue #18194.
// The caller is responsible for only passing containers that have devLXD enabled.
func reattachSharedDevLXDMount(inst instance.Container) error {
	pid := inst.InitPID()
	if inst.IsSnapshot() || pid <= 0 {
		return nil
	}

	source := shared.VarPath("devlxd")
	expected, err := filesystem.StatDeviceID(source)
	if err != nil {
		logger.Warn("Skipped re-attaching devLXD mount, cannot stat the source", logger.Ctx{"project": inst.Project().Name, "instance": inst.Name(), "source": source, "err": err})
		return nil
	}

	// Look the mount up in the container's mount namespace rather than our own,
	// which means reading the container's mountinfo and routing the path through
	// /proc/<pid>/root so both describe the same mount tree.
	const target = "/dev/lxd"
	mountinfo := fmt.Sprintf("/proc/%d/mountinfo", pid)
	fields, err := filesystem.GetMountinfo(mountinfo, fmt.Sprintf("/proc/%d/root%s", pid, target))
	if err != nil {
		// Either target does not exist in the container or its mountinfo could
		// not be read or parsed: we don't know what is mounted there, so don't
		// touch it.
		logger.Warn("Skipped re-attaching devLXD mount, cannot look up the container's mount", logger.Ctx{"project": inst.Project().Name, "instance": inst.Name(), "target": target, "mountinfo": mountinfo, "err": err})
		return nil
	}

	if len(fields) < 5 {
		logger.Warn("Skipped re-attaching devLXD mount, mountinfo entry too short", logger.Ctx{"project": inst.Project().Name, "instance": inst.Name(), "target": target, "mountinfo": mountinfo, "fields": len(fields)})
		return nil
	}

	// Field 2 is the device ID of the mount found and field 4 its mount point.
	actual := fields[2]
	if actual == expected {
		return nil
	}

	// The lookup resolves to the mount target lives in, so a mount point other
	// than target itself means nothing is mounted there and there is nothing
	// stale to drop first.
	stale := fields[4] == target

	logCtx := logger.Ctx{"project": inst.Project().Name, "instance": inst.Name(), "source": source, "target": target, "expected": expected, "actual": actual}
	logger.Info("Re-attaching devLXD mount", logCtx)

	if stale {
		// Drop the stale mount first so the new one doesn't end up stacked on it.
		err = inst.RemoveMount(target)
		if err != nil {
			// Not fatal: the new mount shadows whatever is left underneath for
			// path resolution (mountinfo's "last match wins"), and the container
			// needs a working mount more than it needs a clean mount table.
			logger.Warn("Failed dropping the stale devLXD mount; re-attaching over it", logger.Ctx{"project": inst.Project().Name, "instance": inst.Name(), "target": target, "err": err})
		}
	}

	// MoveMount is used rather than the insertMount paths because those hand the
	// mount over to the container through /dev/.lxd-mounts, which the same
	// refresh leaves stale and which this does not repair. move-mount needs no
	// staging area.
	err = inst.MoveMount(source, target, "none", unix.MS_BIND, idmap.IdmapStorageNone)
	if err != nil {
		return fmt.Errorf("Failed re-attaching %q onto %q: %w", source, target, err)
	}

	return nil
}

// patchReattachSharedDevLXDMounts re-establishes the devLXD bind-mount for any container that was
// already running when the daemon started, so containers left holding a mount of a filesystem a
// prior daemon owned (across a snap refresh, before the persistence fix from #18194) get repaired
// once during the upgrade to this version.
//
// This is a soft patch: it never returns an error, so a failure to repair can't stop the daemon
// from starting. The trade-off is that it still counts as applied, so anything left unrepaired
// stays that way rather than being retried on the next start.
func patchReattachSharedDevLXDMounts(name string, d *Daemon) error {
	instances, err := instance.LoadNodeAll(d.State(), instancetype.Container)
	if err != nil {
		logger.Error("Failed loading instances, skipping devLXD mount re-attach", logger.Ctx{"name": name, "err": err})
		return nil
	}

	var attempted int
	var failedIDs []int

	for _, inst := range instances {
		if !inst.IsRunning() {
			continue
		}

		c, isContainer := inst.(instance.Container)
		if !isContainer {
			continue
		}

		// Mirrors the condition under which the devLXD mount entry is added to
		// the container's liblxc config.
		if shared.IsTrueOrEmpty(c.ExpandedConfig()["security.devlxd"]) {
			attempted++

			// Best-effort: a failure here leaves this one instance no worse off
			// than before this repair existed (it just keeps whatever mount it
			// already had), and must not stop the other instances from being
			// repaired.
			err := reattachSharedDevLXDMount(c)
			if err != nil {
				failedIDs = append(failedIDs, inst.ID())
				logger.Warn("Failed re-attaching devLXD mount", logger.Ctx{"id": inst.ID(), "project": inst.Project().Name, "instance": inst.Name(), "err": err})
			}
		}
	}

	if len(failedIDs) > 0 {
		logger.Warn("Patch finished re-attaching devLXD mounts with failures", logger.Ctx{"name": name, "attempted": attempted, "failedInstanceIDs": failedIDs})
	} else {
		logger.Info("Patch finished re-attaching devLXD mounts", logger.Ctx{"name": name, "attempted": attempted})
	}

	return nil
}

// patchRestrictInstanceDevicesAccess keeps other host users away from the disk mounts of existing instances.
// It restricts the devices and shared mounts directories of containers to container root, and sets nosuid and
// nodev on the mounted disk shares of VMs. New starts do the same, so this only covers instances that existed
// before the upgrade.
//
// This is a soft patch: it never returns an error, so a failure cannot stop the daemon from starting.
func patchRestrictInstanceDevicesAccess(name string, d *Daemon) error {
	instances, err := instance.LoadNodeAll(d.State(), instancetype.Any)
	if err != nil {
		logger.Error("Failed loading instances, skipping devices access restriction", logger.Ctx{"name": name, "err": err})
		return nil
	}

	for _, inst := range instances {
		c, isContainer := inst.(instance.Container)
		if isContainer {
			idmapSet, err := c.CurrentIdmap()
			if err != nil {
				logger.Warn("Failed getting container ID map", logger.Ctx{"name": name, "project": inst.Project().Name, "instance": inst.Name(), "err": err})
				continue
			}

			for _, dirPath := range []string{c.DevicesPath(), c.ShmountsPath()} {
				if !shared.PathExists(dirPath) {
					continue
				}

				err = instance.RestrictContainerHostDir(dirPath, idmapSet)
				if err != nil {
					logger.Warn("Failed restricting container directory", logger.Ctx{"name": name, "project": inst.Project().Name, "instance": inst.Name(), "path": dirPath, "err": err})
				}
			}

			continue
		}

		// Check every VM, as one whose monitor is unreachable reports an error state while QEMU still runs.
		// Only the mounted shares below are changed.
		if inst.Type() != instancetype.VM {
			continue
		}

		entries, err := os.ReadDir(inst.DevicesPath())
		if err != nil {
			if !errors.Is(err, fs.ErrNotExist) {
				logger.Warn("Failed listing VM devices directory", logger.Ctx{"name": name, "project": inst.Project().Name, "instance": inst.Name(), "err": err})
			}

			continue
		}

		for _, entry := range entries {
			// Disk shares are mounted at "disk.<device>.<path>".
			if !strings.HasPrefix(entry.Name(), "disk.") {
				continue
			}

			sharePath := filepath.Join(inst.DevicesPath(), entry.Name())
			if !filesystem.IsMountPoint(sharePath) {
				continue
			}

			err = filesystem.SetMountNoSuidNoDev(sharePath)
			if err != nil {
				logger.Warn("Failed restricting VM disk share mount", logger.Ctx{"name": name, "project": inst.Project().Name, "instance": inst.Name(), "path": sharePath, "err": err})
			}
		}
	}

	return nil
}

// patchMigrateLegacyTPMPIDFiles renames the legacy swtpm PID files of instances to the prefixed name.
// An swtpm started before the name was prefixed keeps the old name, so a later Stop cannot find it and
// leaves it running without its AppArmor profile. It checks every instance, as a VM whose monitor is
// unreachable reports an error state while its swtpm still runs. A stale record of a stopped instance is
// harmless, as importing a process checks its boot ID and start time.
//
// This is a soft patch: it never returns an error, so a failure cannot stop the daemon from starting.
func patchMigrateLegacyTPMPIDFiles(name string, d *Daemon) error {
	instances, err := instance.LoadNodeAll(d.State(), instancetype.Any)
	if err != nil {
		logger.Error("Failed loading instances, skipping swtpm PID file migration", logger.Ctx{"name": name, "err": err})
		return nil
	}

	for _, inst := range instances {
		for devName, devConfig := range inst.ExpandedDevices() {
			if devConfig["type"] != "tpm" {
				continue
			}

			err := device.MigrateLegacyTPMPIDFile(inst.DevicesPath(), devName)
			if err != nil {
				logger.Warn("Failed migrating legacy swtpm PID file", logger.Ctx{"name": name, "project": inst.Project().Name, "instance": inst.Name(), "device": devName, "err": err})
			}
		}
	}

	return nil
}

// patchMigrateLegacyVirtfsProxyHelperPIDFiles renames the legacy virtfs-proxy-helper PID files of VM disks to
// the prefixed name. A virtfs-proxy-helper started before the name was prefixed keeps the old name, so stopping
// the disk could not find it and would leave it running. It checks every VM, as a VM whose monitor is
// unreachable reports an error state while its virtfs-proxy-helper still runs.
//
// This is a soft patch: it never returns an error, so a failure cannot stop the daemon from starting.
func patchMigrateLegacyVirtfsProxyHelperPIDFiles(name string, d *Daemon) error {
	instances, err := instance.LoadNodeAll(d.State(), instancetype.VM)
	if err != nil {
		logger.Error("Failed loading instances, skipping virtfs-proxy-helper PID file migration", logger.Ctx{"name": name, "err": err})
		return nil
	}

	for _, inst := range instances {
		for devName, devConfig := range inst.ExpandedDevices() {
			if devConfig["type"] != "disk" {
				continue
			}

			err := device.MigrateLegacyVirtfsProxyHelperPIDFile(inst.DevicesPath(), devName)
			if err != nil {
				logger.Warn("Failed migrating legacy virtfs-proxy-helper PID file", logger.Ctx{"name": name, "project": inst.Project().Name, "instance": inst.Name(), "device": devName, "err": err})
			}
		}
	}

	return nil
}

// patchNetworkOVNRouterPolicy re-applies the OVN logical router policies of all OVN networks.
func patchNetworkOVNRouterPolicy(_ string, d *Daemon) error {
	s := d.State()

	// Only run on a single cluster member as the OVN northbound database is shared.
	isSelectedMember, err := selectedPatchClusterMember(s)
	if err != nil {
		return err
	}

	if !isSelectedMember {
		return nil
	}

	var projectNetworks map[string]map[int64]api.Network
	err = s.DB.Cluster.Transaction(s.ShutdownCtx, func(ctx context.Context, tx *db.ClusterTx) error {
		projectNetworks, err = tx.GetCreatedNetworks(ctx)
		return err
	})
	if err != nil {
		return err
	}

	// Networks whose router policy can't be applied (e.g. as OVN isn't reachable yet) are retried on the next
	// startup, as normal startups don't re-apply router policies. This doesn't prevent the daemon from starting.
	retry := false
	for projectName, networks := range projectNetworks {
		for _, netInfo := range networks {
			if netInfo.Type != "ovn" {
				continue
			}

			n, err := network.LoadByName(s, projectName, netInfo.Name)
			if err != nil {
				logger.Warn("Failed loading OVN network, skipping router policy update", logger.Ctx{"project": projectName, "network": netInfo.Name, "err": err})
				continue
			}

			ovnNet, ok := n.(interface{ RouterPolicySetup() error })
			if !ok {
				continue
			}

			err = ovnNet.RouterPolicySetup()
			if err != nil {
				logger.Warn("Failed applying OVN router policy, retrying on next startup", logger.Ctx{"project": projectName, "network": netInfo.Name, "err": err})
				retry = true
				continue
			}
		}
	}

	if retry {
		return errRetryNextTime
	}

	return nil
}

func patchNetworkOVNACLRules(_ string, d *Daemon) error {
	s := d.State()

	// Only run on a single cluster member to avoid concurrent OVN database updates.
	isSelectedMember, err := selectedPatchClusterMember(s)
	if err != nil {
		return err
	}

	if !isSelectedMember {
		return nil
	}

	reverter := revert.New()
	defer reverter.Fail()

	// Get all created networks across all projects.
	var networks map[string]map[int64]api.Network
	err = s.DB.Cluster.Transaction(context.TODO(), func(ctx context.Context, tx *db.ClusterTx) error {
		var err error

		networks, err = tx.GetCreatedNetworks(ctx)
		return err
	})
	if err != nil {
		return err
	}

	hasOVNNetworks := false
	for _, projectNetworks := range networks {
		for _, netInfo := range projectNetworks {
			if netInfo.Type == "ovn" {
				hasOVNNetworks = true
				break
			}
		}

		if hasOVNNetworks {
			break
		}
	}

	if !hasOVNNetworks {
		return nil
	}

	ovnnb, err := openvswitch.NewOVN(s.GlobalConfig.NetworkOVNNorthboundConnection(), s.GlobalConfig.NetworkOVNSSL)
	if err != nil {
		logger.Error("Failed connecting to OVN northbound database", logger.Ctx{"err": err})

		return errRetryNextTime
	}

	// Update the baseline rules of the existing networks and find those with pre-split instance NIC default rules.
	legacyNetworks := map[int64]string{}
	for _, projectNetworks := range networks {
		for netID, netInfo := range projectNetworks {
			if netInfo.Type != "ovn" {
				continue
			}

			intRouterIPs := []net.IP{}
			for _, key := range []string{"ipv4.address", "ipv6.address"} {
				intRouterIP, _, err := net.ParseCIDR(netInfo.Config[key])
				if err == nil {
					intRouterIPs = append(intRouterIPs, intRouterIP)
				}
			}

			err = acl.OVNUpgradeNetworkBaselineRules(ovnnb, acl.OVNIntSwitchName(netID), acl.OVNIntSwitchRouterPortName(netID), intRouterIPs)
			if api.StatusErrorCheck(err, http.StatusNotFound) {
				continue
			}

			// The egress default rules can't be moved without the from-lport baseline rules.
			if err != nil {
				logger.Error("Failed updating OVN baseline ACL rules", logger.Ctx{"network": netInfo.Name, "err": err})

				return errRetryNextTime
			}

			legacy, err := acl.OVNInstanceNICDefaultRulesNeedUpgrade(ovnnb, netID)
			if api.StatusErrorCheck(err, http.StatusNotFound) {
				continue
			}

			if err != nil {
				logger.Error("Failed checking OVN instance NIC default ACL rules", logger.Ctx{"network": netInfo.Name, "err": err})

				return errRetryNextTime
			}

			if legacy {
				legacyNetworks[netID] = netInfo.Name
			}
		}
	}

	// Get the ACLs of all projects.
	projectACLs := make(map[string]map[string]int64)
	err = s.DB.Cluster.Transaction(context.TODO(), func(ctx context.Context, tx *db.ClusterTx) error {
		projectNames, err := dbCluster.GetProjectNames(ctx, tx.Tx())
		if err != nil {
			return fmt.Errorf("Failed loading projects: %w", err)
		}

		for _, projectName := range projectNames {
			aclNameIDs, err := tx.GetNetworkACLIDsByNames(ctx, projectName)
			if err != nil {
				return fmt.Errorf("Failed loading network ACLs for project %q: %w", projectName, err)
			}

			if len(aclNameIDs) > 0 {
				projectACLs[projectName] = aclNameIDs
			}
		}

		return nil
	})
	if err != nil {
		return err
	}

	var targets []ovnACLMigrationTarget
	for projectName, aclNameIDs := range projectACLs {
		for aclName, aclID := range aclNameIDs {
			// Get networks using this ACL directly or via a NIC.
			aclNets := map[string]acl.NetworkACLUsage{}
			err = acl.NetworkUsage(context.TODO(), s, projectName, []string{aclName}, aclNets)
			if err != nil {
				return fmt.Errorf("Failed getting ACL network usage: %w", err)
			}

			aclOVNNets := map[string]acl.NetworkACLUsage{}
			for k, v := range aclNets {
				if v.Type != "ovn" {
					continue
				}

				aclOVNNets[k] = v
			}

			if len(aclOVNNets) < 1 {
				continue
			}

			targets = append(targets, ovnACLMigrationTarget{
				projectName: projectName,
				aclName:     aclName,
				aclID:       aclID,
				aclNameIDs:  aclNameIDs,
				aclOVNNets:  aclOVNNets,
			})
		}
	}

	return runNetworkOVNACLMigration(reverter, targets, legacyNetworks, ovnACLMigrationOps{
		ensureACL: func(target ovnACLMigrationTarget, transitional bool) (revert.Hook, error) {
			if transitional {
				return acl.OVNEnsureACLsTransitional(context.TODO(), s, logger.AddContext(logger.Ctx{}), ovnnb, target.projectName, target.aclNameIDs, target.aclOVNNets, []string{target.aclName})
			}

			return acl.OVNEnsureACLs(context.TODO(), s, logger.AddContext(logger.Ctx{}), ovnnb, target.projectName, target.aclNameIDs, target.aclOVNNets, []string{target.aclName}, true)
		},
		syncACLNetworkMembers: func(target ovnACLMigrationTarget, aclNet acl.NetworkACLUsage) error {
			return acl.OVNSyncNetworkACLPortGroupMembers(ovnnb, target.aclID, aclNet.ID)
		},
		upgradeNICDefaultRules: func(netID int64, _ string) error {
			return acl.OVNUpgradeInstanceNICDefaultRules(ovnnb, netID)
		},
	})
}

type ovnACLMigrationTarget struct {
	projectName string
	aclName     string
	aclID       int64
	aclNameIDs  map[string]int64
	aclOVNNets  map[string]acl.NetworkACLUsage
}

type ovnACLMigrationOps struct {
	ensureACL              func(target ovnACLMigrationTarget, transitional bool) (revert.Hook, error)
	syncACLNetworkMembers  func(target ovnACLMigrationTarget, aclNet acl.NetworkACLUsage) error
	upgradeNICDefaultRules func(netID int64, netName string) error
}

// runNetworkOVNACLMigration upgrades OVN ACLs and NIC default rules in phases so that all per-network
// ACL port groups are created and populated before NIC defaults move or legacy to-lport rules are removed.
func runNetworkOVNACLMigration(reverter *revert.Reverter, targets []ovnACLMigrationTarget, legacyNetworks map[int64]string, ops ovnACLMigrationOps) error {
	reapplyACLs := func(transitional bool) {
		for _, target := range targets {
			cleanup, err := ops.ensureACL(target, transitional)
			// An ACL that can't be applied mustn't prevent startup.
			if err != nil {
				logger.Warn("Failed ensuring ACL is configured in OVN", logger.Ctx{"project": target.projectName, "networkACL": target.aclName, "err": err})

				continue
			}

			reverter.Add(cleanup)
		}
	}

	// Egress rules and default rules used to be to-lport rules, they are now from-lport ones.
	// To avoid NICs ever being left with a default rule in one direction and their egress rules in the other,
	// or an ACL referencing another ACL's empty per-network destination port group, first apply the
	// transitional rules in both directions, populate all per-network ACL port groups, move the NIC default
	// rules, and only then drop the to-lport egress rules.
	if len(targets) > 0 {
		reapplyACLs(true)

		for _, target := range targets {
			for _, aclNet := range target.aclOVNNets {
				err := ops.syncACLNetworkMembers(target, aclNet)
				if err != nil {
					logger.Error("Failed syncing NIC members into per-network ACL port group", logger.Ctx{"project": target.projectName, "networkACL": target.aclName, "network": aclNet.Name, "err": err})

					// Keep completed updates and retry on the next startup.
					reverter.Success()
					return errRetryNextTime
				}
			}
		}
	}

	for netID, netName := range legacyNetworks {
		err := ops.upgradeNICDefaultRules(netID, netName)
		if err != nil {
			logger.Error("Failed moving OVN instance NIC default ACL rules", logger.Ctx{"network": netName, "err": err})

			// Keep the egress rules in both directions until all NICs are moved.
			reverter.Success()
			return errRetryNextTime
		}
	}

	// Re-apply the final ACL rules on all ACL port groups now that all per-network groups are populated.
	reapplyACLs(false)

	reverter.Success()
	return nil
}

// Patches end here
