package main

import (
	"context"
	"crypto/x509"
	"fmt"
	"net/http"
	"sync"
	"time"

	"github.com/canonical/lxd/lxd/db"
	"github.com/canonical/lxd/lxd/db/cluster"
	"github.com/canonical/lxd/lxd/instance"
	"github.com/canonical/lxd/lxd/request"
	"github.com/canonical/lxd/lxd/state"
	"github.com/canonical/lxd/lxd/util"
	"github.com/canonical/lxd/shared/api"
)

// vSockServer creates an http.Server capable of handling /dev/lxd requests over vsock.
func vSockServer(d *Daemon) *http.Server {
	return &http.Server{
		Handler:           devLXDAPI(d, vSockAuthenticator{}),
		IdleTimeout:       30 * time.Second,
		ReadHeaderTimeout: util.HTTPServerReadTimeout,
		ReadTimeout:       util.HTTPServerReadTimeout,
		MaxHeaderBytes:    util.HTTPServerMaxHeaderBytes,
	}
}

// vSockAuthenticator implements DevLXDAuthenticator for vsock connections.
type vSockAuthenticator struct{}

// IsVsock returns true indicating that this authenticator is used for vsock connections.
func (vSockAuthenticator) IsVsock() bool {
	return true
}

// AuthenticateInstance authenticates a VM accessing /dev/lxd over vsock using its agent certificate,
// and returns the corresponding VM instance.
func (vSockAuthenticator) AuthenticateInstance(d *Daemon, r *http.Request) (instance.Instance, error) {
	trusted, inst, err := authenticateAgentCert(d.State(), r)
	if err != nil {
		if api.StatusErrorCheck(err, http.StatusTooManyRequests) {
			return nil, err
		}

		return nil, api.NewStatusError(http.StatusInternalServerError, err.Error())
	}

	if !trusted {
		return nil, api.NewGenericStatusError(http.StatusUnauthorized)
	}

	return inst, nil
}

// agentAuthMax is the number of requests a VM can have going through authentication at once.
const agentAuthMax = 64

var (
	agentAuths   = map[int]int{}
	agentAuthsMu sync.Mutex
)

// agentAuthStart registers an authentication attempt for the vsock ID and returns a function to call once it is over.
func agentAuthStart(vsockID int) (func(), error) {
	agentAuthsMu.Lock()
	defer agentAuthsMu.Unlock()

	if agentAuths[vsockID] >= agentAuthMax {
		return nil, api.NewStatusError(http.StatusTooManyRequests, "Too many concurrent requests")
	}

	agentAuths[vsockID]++

	return func() {
		agentAuthsMu.Lock()
		defer agentAuthsMu.Unlock()

		agentAuths[vsockID]--
		if agentAuths[vsockID] <= 0 {
			delete(agentAuths, vsockID)
		}
	}, nil
}

func authenticateAgentCert(s *state.State, r *http.Request) (bool, instance.Instance, error) {
	var vsockID int
	trusted := false

	_, err := fmt.Sscanf(r.RemoteAddr, "vm(%d)", &vsockID)
	if err != nil {
		return false, nil, err
	}

	// The vsock listener only requests a client certificate, so a guest can send requests without one.
	peerCertificate, err := request.GetPeerCertificate(r)
	if err != nil {
		return false, nil, nil
	}

	// The lookups below run before the guest is trusted, so bound how many a single VM can have in flight.
	authDone, err := agentAuthStart(vsockID)
	if err != nil {
		return false, nil, err
	}

	defer authDone()

	var clusterInst *cluster.Instance

	err = s.DB.Cluster.Transaction(r.Context(), func(ctx context.Context, tx *db.ClusterTx) error {
		var err error

		clusterInst, err = tx.GetLocalInstanceWithVsockID(ctx, vsockID)
		if err != nil {
			return err
		}

		return nil
	})
	if err != nil {
		return false, nil, err
	}

	inst, err := instance.LoadByProjectAndName(s, clusterInst.Project, clusterInst.Name)
	if err != nil {
		return false, nil, err
	}

	agentCert := inst.(instance.VM).AgentCertificate()
	trustedCerts := map[string]x509.Certificate{"0": *agentCert}

	trusted, _ = util.CheckMutualTLS(*peerCertificate, trustedCerts)
	if trusted {
		return true, inst, nil
	}

	return false, nil, nil
}
