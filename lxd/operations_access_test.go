package main

import (
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/x509"
	"crypto/x509/pkix"
	"errors"
	"math/big"
	"net/http"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/canonical/lxd/lxd/auth"
	"github.com/canonical/lxd/lxd/identity"
	"github.com/canonical/lxd/lxd/request"
	"github.com/canonical/lxd/shared"
	"github.com/canonical/lxd/shared/api"
	"github.com/canonical/lxd/shared/entity"
)

// newTestCertificateUntil returns a self-signed client certificate that is valid until notAfter.
func newTestCertificateUntil(t *testing.T, notAfter time.Time) *x509.Certificate {
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	require.NoError(t, err)

	template := &x509.Certificate{
		SerialNumber: big.NewInt(1),
		Subject:      pkix.Name{CommonName: "client"},
		NotBefore:    notAfter.Add(-24 * time.Hour),
		NotAfter:     notAfter,
		ExtKeyUsage:  []x509.ExtKeyUsage{x509.ExtKeyUsageClientAuth},
	}

	der, err := x509.CreateCertificate(rand.Reader, template, template, &key.PublicKey, key)
	require.NoError(t, err)

	cert, err := x509.ParseCertificate(der)
	require.NoError(t, err)

	return cert
}

// fakeRevocableOperation is a revocableOperation that records its cancellation.
type fakeRevocableOperation struct {
	requestor       *request.RequestorAuditor
	accessChecks    []auth.AccessCheck
	expiresAt       *time.Time
	authenticatedAt time.Time
	finished        bool
	cancelled       bool
}

func (o *fakeRevocableOperation) ID() string                           { return "op" }
func (o *fakeRevocableOperation) Requestor() *request.RequestorAuditor { return o.requestor }
func (o *fakeRevocableOperation) AccessChecks() []auth.AccessCheck     { return o.accessChecks }
func (o *fakeRevocableOperation) CredentialExpiresAt() *time.Time      { return o.expiresAt }
func (o *fakeRevocableOperation) RequestorAuthenticatedAt() time.Time  { return o.authenticatedAt }
func (o *fakeRevocableOperation) IsRunning() bool                      { return !o.finished }
func (o *fakeRevocableOperation) Cancel() error {
	o.cancelled = true
	return nil
}

// fakeAuthorizer is an auth.Authorizer that returns a fixed result for each entitlement.
type fakeAuthorizer struct {
	results map[auth.Entitlement]error
}

func (a *fakeAuthorizer) Driver() string { return "fake" }

func (a *fakeAuthorizer) CheckPermission(ctx context.Context, entityURL *api.URL, entitlement auth.Entitlement) error {
	_, err := request.GetRequestor(ctx)
	if err != nil {
		return err
	}

	return a.results[entitlement]
}

func (a *fakeAuthorizer) GetPermissionChecker(ctx context.Context, entitlement auth.Entitlement, entityType entity.Type) (auth.PermissionChecker, error) {
	return nil, errors.New("Not implemented")
}

func (a *fakeAuthorizer) CheckContextualPermission(ctx context.Context, entityURL *api.URL, entitlement auth.Entitlement, permissions []api.Permission) (bool, error) {
	return false, errors.New("Not implemented")
}

func TestOperationAccessRevokerSweep(t *testing.T) {
	identityType := func(name string) identity.Type {
		idType, err := identity.New(name)
		require.NoError(t, err)
		return idType
	}

	now := time.Now()
	activeCert := newTestCertificateUntil(t, now.Add(24*time.Hour))
	expiredCert := newTestCertificateUntil(t, now.Add(-time.Hour))
	activeFingerprint := shared.CertFingerprint(activeCert)
	expiredFingerprint := shared.CertFingerprint(expiredCert)

	// Identities as stored in the database, keyed by identifier, with the ID of each bearer identity.
	identities := map[string]identity.Type{
		activeFingerprint:   identityType(api.IdentityTypeCertificateClientRestricted),
		expiredFingerprint:  identityType(api.IdentityTypeCertificateClientRestricted),
		"tls-no-cert":       identityType(api.IdentityTypeCertificateClientRestricted),
		"bearer-active":     identityType(api.IdentityTypeBearerTokenClient),
		"bearer-reissued":   identityType(api.IdentityTypeBearerTokenClient),
		"bearer-key-broken": identityType(api.IdentityTypeBearerTokenClient),
		"bearer-revoked":    identityType(api.IdentityTypeBearerTokenClientPending),
		"oidc-user":         identityType(api.IdentityTypeOIDCClient),
	}

	identityIDs := map[string]int64{"bearer-active": 1, "bearer-reissued": 2, "bearer-key-broken": 3}

	errDatabase := errors.New("Database unavailable")
	hook := func(ctx context.Context, authenticationMethod string, identifier string) (*request.RequestorHookResult, error) {
		if identifier == "db-error" {
			return nil, errDatabase
		}

		idType, ok := identities[identifier]
		if !ok {
			return nil, api.NewStatusError(http.StatusNotFound, "Identity not found")
		}

		return &request.RequestorHookResult{IdentityID: identityIDs[identifier], IdentityType: idType, Projects: map[string]map[string]bool{"p1": {}}}, nil
	}

	cache := &identity.Cache{}
	cache.ReplaceAll(nil,
		map[string]*x509.Certificate{activeFingerprint: activeCert, expiredFingerprint: expiredCert},
		nil,
		map[string][]byte{"bearer-active": []byte("secret"), "bearer-reissued": []byte("secret"), "bearer-key-broken": []byte("secret")},
		nil,
	)

	// The signing key of each bearer identity, created before or after the operations started.
	signingKeyCreatedAt := func(ctx context.Context, identityID int64) (time.Time, error) {
		switch identityID {
		case 1:
			return now.Add(-time.Hour), nil
		case 2:
			return now.Add(time.Minute), nil
		default:
			return time.Time{}, errDatabase
		}
	}

	authorizer := &fakeAuthorizer{results: map[auth.Entitlement]error{
		auth.EntitlementCanExec:          nil,
		auth.EntitlementCanAccessConsole: api.NewGenericStatusError(http.StatusForbidden),
		auth.EntitlementCanView:          api.NewGenericStatusError(http.StatusNotFound),
		auth.EntitlementCanEdit:          errors.New("OpenFGA unavailable"),
	}}

	// Entities in the database, keyed by URL.
	existing := map[string]bool{entity.InstanceURL("p1", "c1").String(): true}
	entityExists := func(ctx context.Context, entityURL *api.URL) (bool, error) {
		if entityURL.String() == entity.InstanceURL("p1", "broken").String() {
			return false, errDatabase
		}

		return existing[entityURL.String()], nil
	}

	instanceCheck := func(entitlements ...auth.Entitlement) []auth.AccessCheck {
		checks := make([]auth.AccessCheck, 0, len(entitlements))
		for _, entitlement := range entitlements {
			checks = append(checks, auth.AccessCheck{EntityURL: entity.InstanceURL("p1", "c1"), Entitlement: entitlement})
		}

		return checks
	}

	tls := func(fingerprint string) *request.RequestorAuditor {
		return &request.RequestorAuditor{Username: fingerprint, Protocol: api.AuthenticationMethodTLS}
	}

	bearer := func(identifier string) *request.RequestorAuditor {
		return &request.RequestorAuditor{Username: identifier, Protocol: api.AuthenticationMethodBearer}
	}

	expired := now.Add(-time.Minute)

	tests := []struct {
		name          string
		op            *fakeRevocableOperation
		trustCA       bool
		wantCancelled bool
	}{
		{
			name: "server operation",
			op:   &fakeRevocableOperation{},
		},
		{
			name: "unix socket requestor",
			op:   &fakeRevocableOperation{requestor: &request.RequestorAuditor{Username: "root", Protocol: request.ProtocolUnix}},
		},
		{
			name:    "CA-signed requestor while CA certificates are trusted",
			op:      &fakeRevocableOperation{requestor: &request.RequestorAuditor{Username: "ca-client", Protocol: request.ProtocolPKI}},
			trustCA: true,
		},
		{
			name:          "CA-signed requestor after CA certificates stop being trusted",
			op:            &fakeRevocableOperation{requestor: &request.RequestorAuditor{Username: "ca-client", Protocol: request.ProtocolPKI}},
			wantCancelled: true,
		},
		{
			name:          "removed identity",
			op:            &fakeRevocableOperation{requestor: tls("tls-removed"), accessChecks: instanceCheck(auth.EntitlementCanExec)},
			wantCancelled: true,
		},
		{
			name:          "identity without its certificate in the identity cache",
			op:            &fakeRevocableOperation{requestor: tls("tls-no-cert")},
			wantCancelled: true,
		},
		{
			name: "trusted identity without an access check",
			op:   &fakeRevocableOperation{requestor: tls(activeFingerprint)},
		},
		{
			name: "trusted identity that keeps the entitlement",
			op:   &fakeRevocableOperation{requestor: tls(activeFingerprint), accessChecks: instanceCheck(auth.EntitlementCanExec)},
		},
		{
			name: "trusted identity that keeps every entitlement",
			op:   &fakeRevocableOperation{requestor: tls(activeFingerprint), accessChecks: instanceCheck(auth.EntitlementCanExec, auth.EntitlementCanExec)},
		},
		{
			name:          "trusted identity that lost one of several entitlements",
			op:            &fakeRevocableOperation{requestor: tls(activeFingerprint), accessChecks: instanceCheck(auth.EntitlementCanExec, auth.EntitlementCanAccessConsole)},
			wantCancelled: true,
		},
		{
			name:          "trusted identity that lost the entitlement",
			op:            &fakeRevocableOperation{requestor: tls(activeFingerprint), accessChecks: instanceCheck(auth.EntitlementCanAccessConsole)},
			wantCancelled: true,
		},
		{
			name:          "trusted identity that lost view access to the entity",
			op:            &fakeRevocableOperation{requestor: tls(activeFingerprint), accessChecks: instanceCheck(auth.EntitlementCanView)},
			wantCancelled: true,
		},
		{
			name: "entity of the operation no longer exists",
			op:   &fakeRevocableOperation{requestor: tls(activeFingerprint), accessChecks: []auth.AccessCheck{{EntityURL: entity.InstanceURL("p1", "deleted"), Entitlement: auth.EntitlementCanView}}},
		},
		{
			name: "entity lookup fails",
			op:   &fakeRevocableOperation{requestor: tls(activeFingerprint), accessChecks: []auth.AccessCheck{{EntityURL: entity.InstanceURL("p1", "broken"), Entitlement: auth.EntitlementCanView}}},
		},
		{
			name:          "certificate that expired while the operation ran",
			op:            &fakeRevocableOperation{requestor: tls(expiredFingerprint)},
			wantCancelled: true,
		},
		{
			name:          "credential that expired while the operation ran",
			op:            &fakeRevocableOperation{requestor: tls(activeFingerprint), expiresAt: &expired},
			wantCancelled: true,
		},
		{
			name: "active bearer token",
			op:   &fakeRevocableOperation{requestor: bearer("bearer-active"), authenticatedAt: now},
		},
		{
			name:          "bearer token reissued after the request was authenticated",
			op:            &fakeRevocableOperation{requestor: bearer("bearer-reissued"), authenticatedAt: now},
			wantCancelled: true,
		},
		{
			name: "bearer operation without an authentication time",
			op:   &fakeRevocableOperation{requestor: bearer("bearer-reissued")},
		},
		{
			name: "signing key lookup fails",
			op:   &fakeRevocableOperation{requestor: bearer("bearer-key-broken"), authenticatedAt: now},
		},
		{
			name:          "revoked bearer token",
			op:            &fakeRevocableOperation{requestor: bearer("bearer-revoked")},
			wantCancelled: true,
		},
		{
			name: "OIDC identity",
			op:   &fakeRevocableOperation{requestor: &request.RequestorAuditor{Username: "oidc-user", Protocol: api.AuthenticationMethodOIDC}},
		},
		{
			name: "identity lookup fails for another reason",
			op:   &fakeRevocableOperation{requestor: tls("db-error"), accessChecks: instanceCheck(auth.EntitlementCanExec)},
		},
		{
			name: "authorizer fails for another reason",
			op:   &fakeRevocableOperation{requestor: tls(activeFingerprint), accessChecks: instanceCheck(auth.EntitlementCanEdit)},
		},
		{
			name: "operation that is no longer running",
			op:   &fakeRevocableOperation{requestor: tls("tls-removed"), finished: true},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			revoker := &operationAccessRevoker{
				operations:          func() []revocableOperation { return []revocableOperation{tt.op} },
				requestorHook:       hook,
				authorizer:          func() auth.Authorizer { return authorizer },
				entityExists:        entityExists,
				signingKeyCreatedAt: signingKeyCreatedAt,
				networkCert:         func() *shared.CertInfo { return &shared.CertInfo{} },
				identityCache:       cache,
				trustCACertificates: func() bool { return tt.trustCA },
			}

			revoker.sweep(context.Background())
			require.Equal(t, tt.wantCancelled, tt.op.cancelled)
		})
	}
}
