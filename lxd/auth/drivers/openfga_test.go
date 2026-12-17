//go:build linux && cgo && !agent

package drivers

import (
	"context"
	"fmt"
	"net/http"
	"testing"

	openfgav1 "github.com/openfga/api/proto/openfga/v1"
	"github.com/openfga/openfga/pkg/storage/memory"
	"github.com/stretchr/testify/require"

	"github.com/canonical/lxd/lxd/auth"
	"github.com/canonical/lxd/lxd/identity"
	"github.com/canonical/lxd/lxd/request"
	"github.com/canonical/lxd/shared/api"
	"github.com/canonical/lxd/shared/entity"
	"github.com/canonical/lxd/shared/logger"
)

// TestEmbeddedOpenFGAPermissionCheckerIsComplete checks that a permission checker allows every entity the caller
// has the entitlement on, including when there are more entities than the default OpenFGA ListObjects limits.
func TestEmbeddedOpenFGAPermissionCheckerIsComplete(t *testing.T) {
	const projectCount = 10_001
	const groupName = "viewers"

	datastore := memory.New()
	defer datastore.Close()

	identityCache := &identity.Cache{}
	err := identityCache.ReplaceAll([]identity.CacheEntry{{
		Identifier:           "jane@example.com",
		AuthenticationMethod: api.AuthenticationMethodOIDC,
		IdentityType:         api.IdentityTypeOIDCClient,
		Groups:               []string{groupName},
	}}, nil)
	require.NoError(t, err)

	authorizer, err := LoadAuthorizer(context.Background(), DriverEmbeddedOpenFGA, logger.Log, identityCache, WithOpenFGADatastore(datastore))
	require.NoError(t, err)

	groupObject := fmt.Sprintf("%s:%s#member", entity.TypeAuthGroup, entity.AuthGroupURL(groupName).String())
	projectURLs := make([]*api.URL, 0, projectCount)
	writes := make([]*openfgav1.TupleKey, 0, datastore.MaxTuplesPerWrite())
	for i := range projectCount {
		projectURL := entity.ProjectURL(fmt.Sprintf("p%d", i))
		projectURLs = append(projectURLs, projectURL)
		writes = append(writes, &openfgav1.TupleKey{
			User:     groupObject,
			Relation: "viewer",
			Object:   fmt.Sprintf("%s:%s", entity.TypeProject, projectURL.String()),
		})

		if len(writes) == datastore.MaxTuplesPerWrite() || i == projectCount-1 {
			err = datastore.Write(context.Background(), dummyDatastoreULID, nil, writes)
			require.NoError(t, err)
			writes = writes[:0]
		}
	}

	r := &http.Request{RemoteAddr: "127.0.0.1:53423"}
	err = request.SetRequestor(r, identityCache, request.RequestorArgs{Trusted: true, Username: "jane@example.com", Protocol: api.AuthenticationMethodOIDC})
	require.NoError(t, err)

	canView, err := authorizer.GetPermissionChecker(r.Context(), auth.EntitlementCanView, entity.TypeProject)
	require.NoError(t, err)

	allowed := 0
	for _, projectURL := range projectURLs {
		if canView(projectURL) {
			allowed++
		}
	}

	require.Equal(t, projectCount, allowed)
	require.False(t, canView(entity.ProjectURL("other")))

	// OpenFGA returns the objects found so far without an error when the context ends.
	ctx, cancel := context.WithCancel(r.Context())
	cancel()
	_, err = authorizer.GetPermissionChecker(ctx, auth.EntitlementCanView, entity.TypeProject)
	require.ErrorIs(t, err, context.Canceled)
}
