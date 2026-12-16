package main

import (
	"context"
	"crypto/rand"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/golang-jwt/jwt/v5"
	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"github.com/zitadel/oidc/v3/pkg/oidc"

	"github.com/canonical/lxd/lxd/auth"
	"github.com/canonical/lxd/lxd/certificate"
	clusterConfig "github.com/canonical/lxd/lxd/cluster/config"
	"github.com/canonical/lxd/lxd/db"
	dbCluster "github.com/canonical/lxd/lxd/db/cluster"
	"github.com/canonical/lxd/lxd/db/query"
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

	var groupID int64
	var certificateID int
	var identityID int
	err := cluster.Transaction(ctx, func(ctx context.Context, tx *db.ClusterTx) error {
		var err error

		// Create a group.
		groupID, err = query.Create(ctx, tx.Tx(), dbCluster.AuthGroupsRow{
			Name: "test-group",
		})
		require.NoError(t, err)

		// Create a certificate
		cert, _, err := shared.GenerateMemCert(true, shared.CertOptions{})
		require.NoError(t, err)
		x509Cert, err := shared.ParseCert(cert)
		require.NoError(t, err)

		certificateIDint64, err := dbCluster.CreateCertificateLegacy(ctx, tx.Tx(), dbCluster.CertificateLegacy{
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
		identityIDint64, err := query.Create(ctx, tx.Tx(), dbCluster.IdentitiesRow{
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

			_, err = conf.Patch(tx, map[string]string{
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

			_, _, _, scopes, _, groupsClaim, _, _ := conf.OIDCServer()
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

			_, err = conf.Patch(tx, map[string]string{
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

			_, _, _, scopes, _, groupsClaim, _, _ := conf.OIDCServer()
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

func Test_patchClusteringEventHubRoleToControlPlane(t *testing.T) {
	cluster, cleanup := db.NewTestCluster(t)
	defer cleanup()

	ctx := cancel.New()
	err := cluster.Transaction(ctx, func(ctx context.Context, tx *db.ClusterTx) error {
		id, err := tx.CreateNode("buzz", "1.2.3.4:666")
		require.NoError(t, err)

		_, err = tx.Tx().Exec("INSERT INTO nodes_roles (node_id, role) VALUES (?, ?)", id, 1)
		require.NoError(t, err)

		return nil
	})
	require.NoError(t, err)

	daemonDB := &db.DB{Cluster: cluster}
	daemon := &Daemon{db: daemonDB, shutdownCtx: ctx}
	err = patchClusteringEventHubRoleToControlPlane("", daemon)
	require.NoError(t, err)

	err = cluster.Transaction(ctx, func(ctx context.Context, tx *db.ClusterTx) error {
		node, err := tx.GetNodeByName(ctx, "buzz")
		require.NoError(t, err)
		assert.Empty(t, node.Roles)

		rows, err := tx.Tx().Query("SELECT role FROM nodes_roles WHERE node_id=?", node.ID)
		require.NoError(t, err)
		defer func() { _ = rows.Close() }()

		assert.False(t, rows.Next(), "expected no rows in nodes_roles after patch")
		require.NoError(t, rows.Err())

		return nil
	})
	require.NoError(t, err)
}

func Test_patchOIDCEntraIDSubjectAndClearSessionTokens(t *testing.T) {
	tenantID := uuid.NewString()
	entraIssuer := "https://login.microsoftonline.com/" + tenantID + "/v2.0"

	secret := make([]byte, 32)
	_, err := rand.Read(secret)
	require.NoError(t, err)

	newIDToken := func(claims jwt.MapClaims) string {
		token, err := jwt.NewWithClaims(jwt.SigningMethodHS256, claims).SignedString(secret)
		require.NoError(t, err)
		return token
	}

	type identity struct {
		email    string
		subject  string
		idTokens []string
	}

	identities := []identity{
		{
			// The newest session contains tid and oid, the older one does not.
			email:   "jane.doe@example.com",
			subject: "jane-sub",
			idTokens: []string{
				newIDToken(jwt.MapClaims{"sub": "jane-sub", "tid": tenantID, "oid": "jane-oid"}),
				newIDToken(jwt.MapClaims{"sub": "jane-sub"}),
			},
		},
		{
			// The newest session does not contain tid and oid, the older one does.
			email:   "john.doe@example.com",
			subject: "john-sub",
			idTokens: []string{
				newIDToken(jwt.MapClaims{"sub": "john-sub", "tid": tenantID}),
				newIDToken(jwt.MapClaims{"sub": "john-sub", "tid": tenantID, "oid": "john-oid"}),
			},
		},
		{
			// No sessions contain both tid and oid.
			email:   "joe.bloggs@example.com",
			subject: "joe-sub",
			idTokens: []string{
				newIDToken(jwt.MapClaims{"sub": "joe-sub", "oid": "joe-oid"}),
			},
		},
		{
			// Sessions with invalid or empty ID tokens are ignored.
			email:    "fred.bloggs@example.com",
			subject:  "fred-sub",
			idTokens: []string{"not-a-jwt", ""},
		},
		{
			// No sessions.
			email:   "alice@example.com",
			subject: "alice-sub",
		},
	}

	entraSubjects := map[string]string{
		"jane.doe@example.com":    tenantID + "/jane-oid",
		"john.doe@example.com":    tenantID + "/john-oid",
		"joe.bloggs@example.com":  "joe-sub",
		"fred.bloggs@example.com": "fred-sub",
		"alice@example.com":       "alice-sub",
	}

	unchangedSubjects := make(map[string]string, len(identities))
	for _, i := range identities {
		unchangedSubjects[i.email] = i.subject
	}

	tests := []struct {
		name             string
		issuer           string
		expectedSubjects map[string]string
	}{
		{
			name:             "Entra ID issuer",
			issuer:           entraIssuer,
			expectedSubjects: entraSubjects,
		},
		{
			name:             "Non Entra ID issuer",
			issuer:           "https://auth.example.com",
			expectedSubjects: unchangedSubjects,
		},
		{
			name:             "No issuer",
			expectedSubjects: unchangedSubjects,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			cluster, cleanup := db.NewTestCluster(t)
			defer cleanup()
			ctx := cancel.New()

			err := cluster.Transaction(ctx, func(ctx context.Context, tx *db.ClusterTx) error {
				if tt.issuer != "" {
					_, err := tx.Tx().ExecContext(ctx, `INSERT INTO config (key, value) VALUES ('oidc.issuer', ?)`, tt.issuer)
					require.NoError(t, err)
				}

				for _, i := range identities {
					metadata, err := json.Marshal(dbCluster.OIDCMetadata{Subject: i.subject, IdentityProviderGroups: []string{"group"}})
					require.NoError(t, err)

					identityID, err := query.Create(ctx, tx.Tx(), dbCluster.IdentitiesRow{
						AuthMethod: api.AuthenticationMethodOIDC,
						Type:       api.IdentityTypeOIDCClient,
						Identifier: i.email,
						Name:       i.email,
						Metadata:   string(metadata),
					})
					require.NoError(t, err)

					// Sessions are listed newest first.
					for j, idToken := range i.idTokens {
						expiry := time.Now().Add(time.Duration(len(i.idTokens)-j) * time.Hour)
						_, err = tx.Tx().ExecContext(ctx, `
INSERT INTO oidc_sessions (uuid, identity_id, id_token, access_token, refresh_token, ip, user_agent, expiry_date)
VALUES (?, ?, ?, 'access', 'refresh', '127.0.0.1', 'test', ?)`, uuid.NewString(), identityID, idToken, expiry)
						require.NoError(t, err)
					}
				}

				return nil
			})
			require.NoError(t, err)

			daemon := &Daemon{db: &db.DB{Cluster: cluster}, shutdownCtx: ctx}

			// Run the patch twice to check that it is idempotent (e.g. when run on multiple cluster members).
			for range 2 {
				err = patchOIDCEntraIDSubjectAndClearSessionTokens("", daemon)
				require.NoError(t, err)
			}

			err = cluster.Transaction(ctx, func(ctx context.Context, tx *db.ClusterTx) error {
				for email, expectedSubject := range tt.expectedSubjects {
					row, err := dbCluster.GetIdentityByAuthenticationMethodAndIdentifier(ctx, tx.Tx(), api.AuthenticationMethodOIDC, email)
					require.NoError(t, err)

					metadata, err := row.OIDCMetadata()
					require.NoError(t, err)
					assert.Equal(t, expectedSubject, metadata.Subject, email)
					assert.Equal(t, []string{"group"}, metadata.IdentityProviderGroups, email)
				}

				tokens, err := query.SelectStrings(ctx, tx.Tx(), `SELECT id_token || access_token || refresh_token FROM oidc_sessions`)
				require.NoError(t, err)
				assert.Len(t, tokens, 7)
				for _, token := range tokens {
					assert.Empty(t, token)
				}

				return nil
			})
			require.NoError(t, err)
		})
	}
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
