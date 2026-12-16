package main

import (
	"context"
	"net/http"
	"sync"
	"time"

	"github.com/canonical/lxd/lxd/auth"
	"github.com/canonical/lxd/lxd/db"
	dbCluster "github.com/canonical/lxd/lxd/db/cluster"
	"github.com/canonical/lxd/lxd/identity"
	"github.com/canonical/lxd/lxd/operations"
	"github.com/canonical/lxd/lxd/request"
	"github.com/canonical/lxd/lxd/task"
	"github.com/canonical/lxd/shared"
	"github.com/canonical/lxd/shared/api"
	"github.com/canonical/lxd/shared/logger"
)

// revocableOperation is the part of an operation that operationAccessRevoker uses.
type revocableOperation interface {
	ID() string
	Requestor() *request.RequestorAuditor
	AccessChecks() []auth.AccessCheck
	CredentialExpiresAt() *time.Time
	RequestorAuthenticatedAt() time.Time
	IsRunning() bool
	Cancel() error
}

// operationAccessRevoker cancels the running user operations whose requestor no longer has access, so that the work
// a caller started stops when an administrator removes the caller or narrows its permissions.
type operationAccessRevoker struct {
	// sweepMu serializes sweeps, so that a periodic sweep and a sweep after a trust change do not overlap.
	sweepMu sync.Mutex

	operations          func() []revocableOperation
	requestorHook       request.RequestorHook
	authorizer          func() auth.Authorizer
	entityExists        func(ctx context.Context, entityURL *api.URL) (bool, error)
	signingKeyCreatedAt func(ctx context.Context, identityID int64) (time.Time, error)
	identityCache       *identity.Cache
	networkCert         func() *shared.CertInfo
	trustCACertificates func() bool
}

// newOperationAccessRevoker returns an operationAccessRevoker for the operations of the daemon.
func newOperationAccessRevoker(d *Daemon) *operationAccessRevoker {
	return &operationAccessRevoker{
		operations:    localRevocableOperations,
		requestorHook: d.requestorHook,
		authorizer:    func() auth.Authorizer { return d.State().Authorizer },
		entityExists: func(ctx context.Context, entityURL *api.URL) (bool, error) {
			err := d.State().DB.Cluster.Transaction(ctx, func(ctx context.Context, tx *db.ClusterTx) error {
				_, err := dbCluster.GetEntityReferenceFromURL(ctx, tx.Tx(), entityURL)
				return err
			})
			if api.StatusErrorCheck(err, http.StatusNotFound) {
				return false, nil
			}

			return err == nil, err
		},
		signingKeyCreatedAt: func(ctx context.Context, identityID int64) (time.Time, error) {
			var createdAt time.Time
			err := d.State().DB.Cluster.Transaction(ctx, func(ctx context.Context, tx *db.ClusterTx) error {
				var err error
				createdAt, err = dbCluster.GetBearerIdentitySigningKeyCreationDate(ctx, tx.Tx(), identityID)
				return err
			})

			return createdAt, err
		},
		identityCache: d.identityCache,
		networkCert:   func() *shared.CertInfo { return d.endpoints.NetworkCert() },
		trustCACertificates: func() bool {
			d.globalConfigMu.Lock()
			defer d.globalConfigMu.Unlock()

			return d.globalConfig != nil && d.globalConfig.TrustCACertificates()
		},
	}
}

// localRevocableOperations returns the operations of this cluster member.
func localRevocableOperations() []revocableOperation {
	ops := operations.Clone()
	revocable := make([]revocableOperation, 0, len(ops))
	for _, op := range ops {
		revocable = append(revocable, op)
	}

	return revocable
}

// sweep cancels each running operation whose requestor no longer has access.
func (r *operationAccessRevoker) sweep(ctx context.Context) {
	r.sweepMu.Lock()
	defer r.sweepMu.Unlock()

	for _, op := range r.operations() {
		if ctx.Err() != nil {
			return
		}

		// A cancelling or finished operation needs no more checks.
		if !op.IsRunning() {
			continue
		}

		allowed, err := r.hasAccess(ctx, op)
		if err != nil {
			logger.Warn("Failed checking operation requestor access", logger.Ctx{"operation": op.ID(), "err": err})
			continue
		}

		if allowed {
			continue
		}

		requestor := op.Requestor()
		l := logger.AddContext(logger.Ctx{"operation": op.ID(), "username": requestor.Username, "protocol": requestor.Protocol})
		l.Info("Cancelling operation because its requestor no longer has access")

		err = op.Cancel()
		if err != nil {
			l.Warn("Failed cancelling operation of requestor without access", logger.Ctx{"err": err})
		}
	}
}

// hasAccess reports whether the requestor of the operation still authenticates and still has the entitlement of the
// operation's access check. It returns an error, and no decision, when the access cannot be determined.
func (r *operationAccessRevoker) hasAccess(ctx context.Context, op revocableOperation) (bool, error) {
	auditor := op.Requestor()
	if auditor == nil {
		// Server operations have no requestor.
		return true, nil
	}

	switch auditor.Protocol {
	case request.ProtocolUnix, request.ProtocolCluster:
		// Local root and cluster members keep their access.
		return true, nil
	}

	// The credential that authenticated the requestor must not have expired.
	expiresAt := op.CredentialExpiresAt()
	if expiresAt != nil && time.Now().After(*expiresAt) {
		return false, nil
	}

	switch auditor.Protocol {
	case request.ProtocolPKI:
		// CA-signed clients are trusted only while the server trusts CA certificates.
		return r.trustCACertificates(), nil
	}

	requestor, err := request.NewRequestorFromAuditor(ctx, auditor, r.requestorHook)
	if err != nil {
		if api.StatusErrorCheck(err, http.StatusNotFound) {
			// The identity was removed.
			return false, nil
		}

		return false, err
	}

	active, err := r.credentialActive(ctx, requestor, op)
	if err != nil || !active {
		return false, err
	}

	for _, check := range op.AccessChecks() {
		allowed, err := r.checkAllowed(ctx, requestor, check)
		if err != nil || !allowed {
			return false, err
		}
	}

	return true, nil
}

// checkAllowed reports whether the requestor still has the entitlement of the access check. An entity that no longer
// exists, for example because the operation deleted or renamed it, counts as allowed.
func (r *operationAccessRevoker) checkAllowed(ctx context.Context, requestor *request.Requestor, check auth.AccessCheck) (bool, error) {
	err := r.authorizer().CheckPermission(request.WithRequestor(ctx, requestor), check.EntityURL, check.Entitlement)
	if err == nil {
		return true, nil
	}

	if !auth.IsDeniedError(err) {
		return false, err
	}

	// The authorizer also returns not found when the entity no longer exists. Only an entity that still exists means
	// that the requestor lost access to it.
	if api.StatusErrorCheck(err, http.StatusNotFound) {
		exists, err := r.entityExists(ctx, check.EntityURL)
		if err != nil {
			return false, err
		}

		if !exists {
			return true, nil
		}
	}

	return false, nil
}

// credentialActive reports whether the identity of the requestor still has the credential that authenticated it when
// the operation started.
func (r *operationAccessRevoker) credentialActive(ctx context.Context, requestor *request.Requestor, op revocableOperation) (bool, error) {
	idType, err := requestor.CallerIdentityType()
	if err != nil || idType.IsPending() {
		return false, nil
	}

	switch idType.AuthenticationMethod() {
	case api.AuthenticationMethodTLS:
		// The certificate of a trust store client equals the cached one, so authenticate the cached certificate again
		// to apply the current checks of its dates, its CA signature and the revocation list.
		cert, ok := r.identityCache.GetClientCertificates(requestor.Username)[requestor.Username]
		if !ok {
			return false, nil
		}

		args, err := authenticateTLS(&cert, "", r.networkCert(), r.trustCACertificates(), r.identityCache)
		if err != nil || args == nil {
			return false, nil
		}

		return args.Protocol == api.AuthenticationMethodTLS && args.Username == requestor.Username, nil
	case api.AuthenticationMethodBearer:
		if identity.IsInitialUIBearer(idType.Name()) {
			_, err = r.identityCache.GetInitialUISecret()
		} else {
			_, err = r.identityCache.GetSecret(requestor.Username)
		}

		if err != nil || requestor.IdentityID == nil {
			return false, nil
		}

		// A new token replaces the signing key, so a key that is newer than the authentication of the request means
		// that the token that started the operation is no longer valid.
		createdAt, err := r.signingKeyCreatedAt(ctx, *requestor.IdentityID)
		if err != nil {
			if api.StatusErrorCheck(err, http.StatusNotFound) {
				return false, nil
			}

			return false, err
		}

		authenticatedAt := op.RequestorAuthenticatedAt()

		return authenticatedAt.IsZero() || !createdAt.After(authenticatedAt), nil
	default:
		// An OIDC identity authenticates for as long as its identity exists.
		return true, nil
	}
}

// recheckOperationAccessTask returns a task that cancels the operations whose requestor no longer has access. The task
// catches the permission changes that are not sent to each cluster member, for example changes to auth groups.
func recheckOperationAccessTask(d *Daemon) (task.Func, task.Schedule) {
	f := func(ctx context.Context) {
		d.operationAccess.sweep(ctx)
	}

	return f, task.Every(time.Minute)
}
