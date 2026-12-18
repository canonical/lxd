// Package migration provides the primitives for migration in LXD.
//
// See https://github.com/canonical/lxd/blob/main/doc/migration.md for a complete
// description.

package main

import (
	"context"
	"crypto/subtle"
	"fmt"
	"net/http"
	"sync"
	"time"

	"github.com/gorilla/websocket"
	"google.golang.org/protobuf/proto"

	"github.com/canonical/lxd/lxd/cluster"
	"github.com/canonical/lxd/lxd/instance"
	"github.com/canonical/lxd/lxd/instance/operationlock"
	"github.com/canonical/lxd/lxd/migration"
	"github.com/canonical/lxd/lxd/operations"
	"github.com/canonical/lxd/lxd/project/limits"
	"github.com/canonical/lxd/lxd/response"
	"github.com/canonical/lxd/lxd/state"
	"github.com/canonical/lxd/shared/api"
)

// denyRestrictedPushModeMigration denies a push mode migration from a restricted project unless the target is a
// configured cluster link, because push mode makes this server connect to the target URL. It returns nil when the
// migration is allowed.
func denyRestrictedPushModeMigration(r *http.Request, s *state.State, operationURL string, certificatePEM string, projectConfigs ...map[string]string) response.Response {
	err := limits.AllowPushModeMigration(projectConfigs...)
	if err == nil {
		return nil
	}

	pushErr := cluster.AllowRestrictedPushMigration(r.Context(), s, operationURL, certificatePEM)
	if pushErr != nil {
		return response.Forbidden(fmt.Errorf("%w: %w", err, pushErr))
	}

	return nil
}

type migrationFields struct {
	controlLock sync.Mutex

	conns map[string]*migrationConn

	// container specific fields
	live         bool
	instanceOnly bool
	instance     instance.Instance

	// storage specific fields
	volumeOnly        bool
	allowInconsistent bool
}

func (c *migrationFields) send(m proto.Message) error {
	/* gorilla websocket doesn't allow concurrent writes, and
	 * panic()s if it sees them (which is reasonable). If e.g. we
	 * happen to fail, get scheduled, start our write, then get
	 * unscheduled before the write is bit to a new thread which is
	 * receiving an error from the other side (due to our previous
	 * close), we can engage in these concurrent writes, which
	 * casuses the whole daemon to panic.
	 *
	 * Instead, let's lock sends to the controlConn so that we only ever
	 * write one message at the time.
	 */
	c.controlLock.Lock()
	defer c.controlLock.Unlock()

	conn, err := c.conns[api.SecretNameControl].WebSocket(context.TODO())
	if err != nil {
		return fmt.Errorf("Control connection not initialized: %w", err)
	}

	_ = conn.SetWriteDeadline(time.Now().Add(time.Second * 30))
	err = migration.ProtoSend(conn, m)
	if err != nil {
		return err
	}

	return nil
}

func (c *migrationFields) recv(m proto.Message) error {
	conn, err := c.conns[api.SecretNameControl].WebSocket(context.TODO())
	if err != nil {
		return fmt.Errorf("Control connection not initialized: %w", err)
	}

	return migration.ProtoRecv(conn, m)
}

func (c *migrationFields) disconnect() {
	c.controlLock.Lock()
	ctx, cancel := context.WithTimeout(context.TODO(), time.Second)
	defer cancel()
	conn, _ := c.conns[api.SecretNameControl].WebSocket(ctx)
	if conn != nil {
		closeMsg := websocket.FormatCloseMessage(websocket.CloseNormalClosure, "")
		_ = conn.SetWriteDeadline(time.Now().Add(time.Second * 30))
		_ = conn.WriteMessage(websocket.CloseMessage, closeMsg)
	}

	c.controlLock.Unlock()

	/* Below we just Close(), which doesn't actually write to the
	 * websocket, it just closes the underlying connection. If e.g. there
	 * is still a filesystem transfer going on, but the other side has run
	 * out of disk space, writing an actual CloseMessage here will cause
	 * gorilla websocket to panic. Instead, we just force close this
	 * connection, since we report the error over the control channel
	 * anyway.
	 */
	for _, conn := range c.conns {
		conn.Close()
	}
}

// abort closes the migration connections without a control message, so that a cancelled migration stops without
// first connecting to its peer.
func (c *migrationFields) abort() {
	for _, conn := range c.conns {
		conn.Close()
	}
}

func (c *migrationFields) sendControl(err error) {
	c.controlLock.Lock()
	conn, _ := c.conns[api.SecretNameControl].WebSocket(context.TODO())
	if conn != nil {
		migration.ProtoSendControl(conn, err)
	}

	c.controlLock.Unlock()

	if err != nil {
		c.disconnect()
	}
}

func (c *migrationFields) controlChannel() <-chan *migration.ControlResponse {
	ch := make(chan *migration.ControlResponse)
	go func() {
		resp := migration.ControlResponse{}
		err := c.recv(&resp.MigrationControl)
		if err != nil {
			resp.Err = err
			ch <- &resp

			return
		}

		ch <- &resp
	}()

	return ch
}

type migrationSourceWs struct {
	migrationFields

	clusterMoveSourceName string
	diskVolumesMode       string

	// instOp is the instance operation already held by the caller, if any. The caller releases it.
	instOp *operationlock.InstanceOperation

	pushCertificate  string
	pushOperationURL string
	pushSecrets      map[string]string
}

// Metadata returns a map where each key is a connection name and each value is
// the secret of the corresponding websocket connection.
func (s *migrationSourceWs) Metadata() map[string]any {
	secrets := make(map[string]any, len(s.conns))
	for connName, conn := range s.conns {
		secrets[connName] = conn.Secret()
	}

	return secrets
}

// Connect handles an incoming HTTP request to establish a websocket connection for migration.
// It verifies the provided secret and matches it to the appropriate connection. If the secret
// is valid, it accepts the incoming connection. Otherwise, it returns an error.
func (s *migrationSourceWs) Connect(op *operations.Operation, r *http.Request, w http.ResponseWriter) error {
	incomingSecret := r.FormValue("secret")
	if incomingSecret == "" {
		return api.StatusErrorf(http.StatusBadRequest, "Missing migration source secret")
	}

	incomingSecretBytes := []byte(incomingSecret)

	for connName, conn := range s.conns {
		connSecret := conn.Secret()
		if subtle.ConstantTimeCompare(incomingSecretBytes, []byte(connSecret)) != 1 {
			continue
		}

		err := conn.AcceptIncoming(r, w)
		if err != nil {
			return fmt.Errorf("Failed accepting incoming migration source %q connection: %w", connName, err)
		}

		return nil
	}

	// If we didn't find the right secret, the user provided a bad one, so return 403, not 404, since this
	// operation actually exists.
	return api.StatusErrorf(http.StatusForbidden, "Invalid migration source secret")
}

type migrationSink struct {
	migrationFields

	url                   string
	push                  bool
	clusterMoveSourceName string
	refresh               bool
	attachedVolumes       map[string]struct{}
	deferredVolumes       map[string]struct{}
	beforeTransferStart   func() error
}

// migrationSinkArgs arguments to configure migration sink.
type migrationSinkArgs struct {
	// General migration fields
	dialer  *websocket.Dialer
	push    bool
	secrets map[string]string
	url     string

	// instance specific fields
	instance              instance.Instance
	instanceOnly          bool
	live                  bool
	refresh               bool
	clusterMoveSourceName string
	snapshots             []*migration.Snapshot
	attachedVolumes       map[string]struct{}
	deferredVolumes       map[string]struct{}
	beforeTransferStart   func() error

	// Storage specific fields
	volumeOnly bool

	// Transport specific fields
	rsyncFeatures []string
}

// Metadata returns metadata for the migration sink.
func (s *migrationSink) Metadata() map[string]any {
	secrets := make(map[string]any, len(s.conns))
	for connName, conn := range s.conns {
		secrets[connName] = conn.Secret()
	}

	return secrets
}

// Connect connects to the migration source.
func (s *migrationSink) Connect(op *operations.Operation, r *http.Request, w http.ResponseWriter) error {
	incomingSecret := r.FormValue("secret")
	if incomingSecret == "" {
		return api.StatusErrorf(http.StatusBadRequest, "Missing migration sink secret")
	}

	incomingSecretBytes := []byte(incomingSecret)

	for connName, conn := range s.conns {
		connSecret := conn.Secret()
		if subtle.ConstantTimeCompare(incomingSecretBytes, []byte(connSecret)) != 1 {
			continue
		}

		err := conn.AcceptIncoming(r, w)
		if err != nil {
			return fmt.Errorf("Failed accepting incoming migration sink %q connection: %w", connName, err)
		}

		return nil
	}

	// If we didn't find the right secret, the user provided a bad one, so return 403, not 404, since this
	// operation actually exists.
	return api.StatusErrorf(http.StatusForbidden, "Invalid migration sink secret")
}
