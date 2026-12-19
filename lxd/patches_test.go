package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"github.com/zitadel/oidc/v3/pkg/oidc"

	"github.com/canonical/lxd/lxd/auth"
	"github.com/canonical/lxd/lxd/certificate"
	clusterConfig "github.com/canonical/lxd/lxd/cluster/config"
	"github.com/canonical/lxd/lxd/db"
	dbCluster "github.com/canonical/lxd/lxd/db/cluster"
	"github.com/canonical/lxd/lxd/network/acl"
	"github.com/canonical/lxd/shared"
	"github.com/canonical/lxd/shared/api"
	"github.com/canonical/lxd/shared/cancel"
	"github.com/canonical/lxd/shared/entity"
	"github.com/canonical/lxd/shared/revert"
)

func Test_patchSplitIdentityCertificateEntityTypes(t *testing.T) {
	// Set up test database.
	cluster, cleanup := db.NewTestCluster(t)
	defer cleanup()
	ctx := cancel.New()

	var groupID int
	var certificateID int
	var identityID int
	err := cluster.Transaction(ctx, func(ctx context.Context, tx *db.ClusterTx) error {
		// Create a group.
		groupIDint64, err := dbCluster.CreateAuthGroup(ctx, tx.Tx(), dbCluster.AuthGroup{
			Name: "test-group",
		})
		require.NoError(t, err)
		groupID = int(groupIDint64)

		// Create a certificate
		cert, _, err := shared.GenerateMemCert(true, shared.CertOptions{})
		require.NoError(t, err)
		x509Cert, err := shared.ParseCert(cert)
		require.NoError(t, err)

		certificateIDint64, err := dbCluster.CreateCertificate(ctx, tx.Tx(), dbCluster.Certificate{
			Fingerprint: shared.CertFingerprint(x509Cert),
			Type:        certificate.TypeClient,
			Name:        "test-cert",
			Certificate: string(cert),
			Restricted:  false,
		})
		require.NoError(t, err)
		certificateID = int(certificateIDint64)

		// Create an OIDC identity
		oidcMetadata, err := json.Marshal(dbCluster.OIDCMetadata{Subject: "test-subject"})
		require.NoError(t, err)
		identityIDint64, err := dbCluster.CreateIdentity(ctx, tx.Tx(), dbCluster.Identity{
			AuthMethod: api.AuthenticationMethodOIDC,
			Type:       api.IdentityTypeOIDCClient,
			Identifier: "jane.doe@example.com",
			Name:       "Jane Doe",
			Metadata:   string(oidcMetadata),
		})
		require.NoError(t, err)
		identityID = int(identityIDint64)

		// Create three permissions for the group.
		err = dbCluster.SetAuthGroupPermissions(ctx, tx.Tx(), groupID, []dbCluster.Permission{
			{
				// This permission has "identity" as the entity type but references a certificate. We expect the entity
				// type to change to "certificate" after the patch.
				Entitlement: auth.EntitlementCanView,
				EntityType:  dbCluster.EntityType(entity.TypeIdentity),
				EntityID:    certificateID,
			},
			{
				// This permission has "certificate" as the entity type. We expect that this will be replaced after the patch.
				Entitlement: auth.EntitlementCanView,
				EntityType:  dbCluster.EntityType(entity.TypeCertificate),
				EntityID:    certificateID,
			},
			{
				// This permission also has "identity" as the entity type and this references an OIDC client. The entity
				// type for this permission should not change.
				Entitlement: auth.EntitlementCanView,
				EntityType:  dbCluster.EntityType(entity.TypeIdentity),
				EntityID:    identityID,
			},
		})
		require.NoError(t, err)
		return nil
	})
	require.NoError(t, err)

	// Run the patch.
	daemonDB := &db.DB{Cluster: cluster}
	daemon := &Daemon{db: daemonDB, shutdownCtx: ctx}
	err = patchSplitIdentityCertificateEntityTypes("", daemon)
	require.NoError(t, err)

	// Get the permissions.
	err = cluster.Transaction(ctx, func(ctx context.Context, tx *db.ClusterTx) error {
		permissions, err := dbCluster.GetPermissionsByAuthGroupID(ctx, tx.Tx(), groupID)
		require.NoError(t, err)

		// The second permission should have been overwritten, so there should now only be two permissions.
		assert.Len(t, permissions, 2)

		// The first permission we created should have the entity type changed to "certificate".
		assert.Equal(t, entity.TypeCertificate, entity.Type(permissions[0].EntityType))

		// The entity type of the third permission should not have changed.
		assert.Equal(t, entity.TypeIdentity, entity.Type(permissions[1].EntityType))
		return nil
	})
	require.NoError(t, err)
}

func Test_patchOIDCGroupsClaimScope(t *testing.T) {
	defaultScopes := []string{oidc.ScopeOpenID, oidc.ScopeEmail, oidc.ScopeProfile, oidc.ScopeOfflineAccess}
	case1 := func() {
		// Set up test database.
		cluster, cleanup := db.NewTestCluster(t)
		defer cleanup()

		// Set the groups claim.
		// Use default values for oidc.scopes
		ctx := cancel.New()
		err := cluster.Transaction(ctx, func(ctx context.Context, tx *db.ClusterTx) error {
			conf, err := clusterConfig.Load(ctx, tx)
			require.NoError(t, err)

			_, err = conf.Patch(tx, map[string]any{
				"oidc.groups.claim": "groups",
			})
			require.NoError(t, err)
			return nil
		})
		require.NoError(t, err)

		// Run the patch.
		daemonDB := &db.DB{Cluster: cluster}
		daemon := &Daemon{db: daemonDB, shutdownCtx: ctx}
		err = patchOIDCGroupsClaimScope("", daemon)
		require.NoError(t, err)

		// Check the result.
		err = cluster.Transaction(ctx, func(ctx context.Context, tx *db.ClusterTx) error {
			conf, err := clusterConfig.Load(ctx, tx)
			require.NoError(t, err)

			_, _, _, scopes, _, groupsClaim, _ := conf.OIDCServer()
			// Expect the groups claim to still be set.
			assert.Equal(t, "groups", groupsClaim)

			// Expect that `oidc.scopes` contains all of the default scopes, plus the groups claim.
			assert.ElementsMatch(t, append(defaultScopes, groupsClaim), scopes)

			return nil
		})
		require.NoError(t, err)
	}

	case2 := func() {
		// Set up test database.
		cluster, cleanup := db.NewTestCluster(t)
		defer cleanup()

		// Set the groups claim.
		// This time set oidc.scopes to already include the groups claim (i.e. this patch was already run on another member).
		ctx := cancel.New()
		err := cluster.Transaction(ctx, func(ctx context.Context, tx *db.ClusterTx) error {
			conf, err := clusterConfig.Load(ctx, tx)
			require.NoError(t, err)

			_, err = conf.Patch(tx, map[string]any{
				"oidc.groups.claim": "groups",
				"oidc.scopes":       strings.Join(append(defaultScopes, "groups"), " "),
			})
			require.NoError(t, err)
			return nil
		})
		require.NoError(t, err)

		// Run the patch.
		daemonDB := &db.DB{Cluster: cluster}
		daemon := &Daemon{db: daemonDB, shutdownCtx: ctx}
		err = patchOIDCGroupsClaimScope("", daemon)
		require.NoError(t, err)

		// Check the result.
		err = cluster.Transaction(ctx, func(ctx context.Context, tx *db.ClusterTx) error {
			conf, err := clusterConfig.Load(ctx, tx)
			require.NoError(t, err)

			_, _, _, scopes, _, groupsClaim, _ := conf.OIDCServer()
			// Expect the groups claim to still be set.
			assert.Equal(t, "groups", groupsClaim)

			// Expect that `oidc.scopes` contains all of the default scopes, plus the groups claim.
			assert.ElementsMatch(t, append(defaultScopes, groupsClaim), scopes)

			return nil
		})
		require.NoError(t, err)
	}

	case1()
	case2()
}

func Test_runNetworkOVNACLMigration(t *testing.T) {
	targets := []ovnACLMigrationTarget{
		{
			projectName: "default",
			aclName:     "acl-a",
			aclID:       1,
			aclOVNNets: map[string]acl.NetworkACLUsage{
				"ovn1": {ID: 10, Name: "ovn1", Type: "ovn"},
			},
		},
		{
			projectName: "default",
			aclName:     "acl-b",
			aclID:       2,
			aclOVNNets: map[string]acl.NetworkACLUsage{
				"ovn1": {ID: 10, Name: "ovn1", Type: "ovn"},
			},
		},
	}

	legacyNetworks := map[int64]string{
		10: "ovn1",
	}

	t.Run("syncs all memberships before moving defaults and removing legacy rules", func(t *testing.T) {
		var steps []string
		reverted := false

		reverter := revert.New()
		defer reverter.Fail()

		err := runNetworkOVNACLMigration(reverter, targets, legacyNetworks, ovnACLMigrationOps{
			ensureACL: func(target ovnACLMigrationTarget, transitional bool) (revert.Hook, error) {
				mode := "final"
				if transitional {
					mode = "transitional"
				}

				steps = append(steps, fmt.Sprintf("ensure:%s:%s", mode, target.aclName))
				return func() { reverted = true }, nil
			},
			syncACLNetworkMembers: func(target ovnACLMigrationTarget, aclNet acl.NetworkACLUsage) error {
				steps = append(steps, fmt.Sprintf("sync:%s:%s", target.aclName, aclNet.Name))
				return nil
			},
			upgradeNICDefaultRules: func(netID int64, netName string) error {
				steps = append(steps, "upgrade-defaults:"+netName)
				return nil
			},
		})
		require.NoError(t, err)
		require.False(t, reverted)
		require.Equal(t, []string{
			"ensure:transitional:acl-a",
			"ensure:transitional:acl-b",
			"sync:acl-a:ovn1",
			"sync:acl-b:ovn1",
			"upgrade-defaults:ovn1",
			"ensure:final:acl-a",
			"ensure:final:acl-b",
		}, steps)
	})

	t.Run("retries next startup and preserves completed updates when membership sync fails", func(t *testing.T) {
		var steps []string
		reverted := false

		reverter := revert.New()
		defer reverter.Fail()

		err := runNetworkOVNACLMigration(reverter, targets, legacyNetworks, ovnACLMigrationOps{
			ensureACL: func(target ovnACLMigrationTarget, transitional bool) (revert.Hook, error) {
				mode := "final"
				if transitional {
					mode = "transitional"
				}

				steps = append(steps, fmt.Sprintf("ensure:%s:%s", mode, target.aclName))
				return func() { reverted = true }, nil
			},
			syncACLNetworkMembers: func(target ovnACLMigrationTarget, aclNet acl.NetworkACLUsage) error {
				steps = append(steps, fmt.Sprintf("sync:%s:%s", target.aclName, aclNet.Name))
				if target.aclName == "acl-b" {
					return errors.New("transient OVN error")
				}

				return nil
			},
			upgradeNICDefaultRules: func(netID int64, netName string) error {
				steps = append(steps, "upgrade-defaults:"+netName)
				return nil
			},
		})
		require.ErrorIs(t, err, errRetryNextTime)
		require.False(t, reverted, "completed transitional updates must be preserved on retry")
		require.Equal(t, []string{
			"ensure:transitional:acl-a",
			"ensure:transitional:acl-b",
			"sync:acl-a:ovn1",
			"sync:acl-b:ovn1",
		}, steps)
	})
}
