package api

import (
	"errors"
	"fmt"
	"time"
)

const (
	// OperationClassTask is shown in the [Operation.Class] field when the operation is an asynchronous background task.
	// These are used in many places where an API request may take a long time.
	OperationClassTask = "task"

	// OperationClassWebsocket is shown in the [Operation.Class] field when an operation websocket is available for connection.
	// These are used for various bi-directional connections such as console.
	OperationClassWebsocket = "websocket"

	// OperationClassToken is shown in the [Operation.Class] field for operations that track tokens that have been issued.
	// These are used to authenticate later requests.
	OperationClassToken = "token"

	// OperationClassDurable is shown in the [Operation.Class] field for operations that are restarted on the cluster leader
	// if the member that is running the operation is considered offline (did not respond to cluster heartbeats for longer than
	// the offline threshold).
	OperationClassDurable = "durable"
)

const (
	// MetadataEntityURL is always set in operation metadata for operations whose associated entity type is not "server".
	// It identifies the entity that the operation is acting on.
	// The default value is the operation primary entity URL, but callers can override it to indicate the expected new URL.
	MetadataEntityURL = "entity_url"

	// MetadataOriginalEntityURL is set in operation metadata when renaming a resource.
	// Callers are expected to set both MetadataOriginalEntityURL and MetadataEntityURL in operation metadata.
	MetadataOriginalEntityURL = "original_entity_url"

	// MetadataFDs is the websocket operation metadata key that holds the exec and console connection secrets.
	MetadataFDs = "fds"
)

// WebsocketSecretKeys are the websocket operation metadata keys that hold per-connection secrets.
// A server returns these keys only in the synchronous response to the request that created the operation
// and removes them from every other render of the operation (events and operation queries).
var WebsocketSecretKeys = []string{SecretNameControl, SecretNameFilesystem, SecretNameState, MetadataFDs}

// Operation represents a LXD background operation
//
// swagger:model
type Operation struct {
	// UUID of the operation
	// Example: 6916c8a6-9b7d-4abd-90b3-aedfec7ec7da
	ID string `json:"id" yaml:"id"`

	// Type of operation (task, token or websocket)
	// Example: websocket
	Class string `json:"class" yaml:"class"`

	// Description of the operation
	// Example: Executing command
	Description string `json:"description" yaml:"description"`

	// Operation creation time
	// Example: 2021-03-23T17:38:37.753398689-04:00
	CreatedAt time.Time `json:"created_at" yaml:"created_at"`

	// Operation last change
	// Example: 2021-03-23T17:38:37.753398689-04:00
	UpdatedAt time.Time `json:"updated_at" yaml:"updated_at"`

	// Status name
	// Example: Running
	Status string `json:"status" yaml:"status"`

	// Status code
	// Example: 103
	StatusCode StatusCode `json:"status_code" yaml:"status_code"`

	// Affected resources
	// Example: {"instances": ["/1.0/instances/foo", "/1.0/instances/bar"]}
	Resources map[string][]string `json:"resources" yaml:"resources"`

	// Operation specific metadata
	// Example: {"command": ["bash"], "environment": {"HOME": "/root", "LANG": "C.UTF-8", "PATH": "/usr/local/sbin:/usr/local/bin:/usr/sbin:/usr/bin:/sbin:/bin", "TERM": "xterm", "USER": "root"}, "fds": {"0": "da3046cf02c0116febf4ef3fe4eaecdf308e720c05e5a9c730ce1a6f15417f66", "1": "05896879d8692607bd6e4a09475667da3b5f6714418ab0ee0e5720b4c57f754b"}, "interactive": true}
	Metadata map[string]any `json:"metadata" yaml:"metadata"`

	// Whether the operation can be canceled
	// Example: false
	MayCancel bool `json:"may_cancel" yaml:"may_cancel"`

	// Operation error message
	// Example: Some error message
	Err string `json:"err" yaml:"err"`

	// Operation error code
	// Example: 404
	//
	// API extension: bulk_operations
	ErrCode int64 `json:"err_code" yaml:"err_code"`

	// Number of child operations.
	// Example: 2
	//
	// API extension: operation_child_count
	ChildCount int64 `json:"child_count" yaml:"child_count"`

	// Which cluster member this record was found on
	// Example: lxd01
	//
	// API extension: operation_location
	Location string `json:"location" yaml:"location"`

	// Requestor is a record of the original operation requestor.
	//
	// API extension: operation_requestor
	Requestor *OperationRequestor `json:"requestor,omitempty" yaml:"requestor,omitempty"`
}

// OperationFull is an Operation with its child operations.
//
// swagger:model
//
// API extension: bulk_operations.
type OperationFull struct {
	Operation `yaml:",inline"`

	// Children is a list of child operations, if any exist.
	Children []Operation `json:"children,omitempty" yaml:"children,omitempty"`
}

// OperationRequestor represents the initial requestor of an operation
//
// API extension: operation_requestor.
type OperationRequestor struct {
	// Username is the username of the requestor. This is the identifier of the identity, or the username if using the unix socket.
	// Example: jane.doe@example.com
	Username string `yaml:"username" json:"username"`

	// Protocol represents the method used to authenticate the requestor.
	// Example: oidc
	Protocol string `yaml:"protocol" json:"protocol"`

	// Address is the origin address of the request.
	// Example: 10.0.2.15
	Address string `yaml:"address" json:"address"`
}

// ToCertificateAddToken creates a certificate add token from the operation metadata.
func (op *Operation) ToCertificateAddToken() (*CertificateAddToken, error) {
	req, ok := op.Metadata["request"].(map[string]any)
	if !ok {
		return nil, fmt.Errorf("Operation request is type %T not map[string]any", op.Metadata["request"])
	}

	clientName, ok := req["name"].(string)
	if !ok {
		return nil, errors.New("Failed getting client name")
	}

	secret, fingerprint, addresses, err := op.parseCommonTokenFields()
	if err != nil {
		return nil, err
	}

	joinToken := CertificateAddToken{
		ClientName:  clientName,
		Secret:      secret,
		Fingerprint: fingerprint,
		Addresses:   addresses,
	}

	expiresAtStr, ok := op.Metadata["expiresAt"].(string)
	if ok {
		expiresAt, err := time.Parse(time.RFC3339Nano, expiresAtStr)
		if err != nil {
			return nil, err
		}

		joinToken.ExpiresAt = expiresAt
	}

	return &joinToken, nil
}

// ToClusterJoinToken creates a cluster join token from the operation metadata.
func (op *Operation) ToClusterJoinToken() (*ClusterMemberJoinToken, error) {
	serverName, ok := op.Metadata["serverName"].(string)
	if !ok {
		return nil, fmt.Errorf("Operation serverName is type %T not string", op.Metadata["serverName"])
	}

	secret, fingerprint, addresses, err := op.parseCommonTokenFields()
	if err != nil {
		return nil, err
	}

	expiresAtStr, ok := op.Metadata["expiresAt"].(string)
	if !ok {
		return nil, fmt.Errorf("Operation expiresAt is type %T not string", op.Metadata["expiresAt"])
	}

	expiresAt, err := time.Parse(time.RFC3339Nano, expiresAtStr)
	if err != nil {
		return nil, err
	}

	joinToken := ClusterMemberJoinToken{
		ServerName:  serverName,
		Secret:      secret,
		Fingerprint: fingerprint,
		Addresses:   addresses,
		ExpiresAt:   expiresAt,
	}

	return &joinToken, nil
}

func (op *Operation) parseCommonTokenFields() (secret string, fingerprint string, addresses []string, err error) {
	secret, ok := op.Metadata["secret"].(string)
	if !ok {
		return "", "", nil, fmt.Errorf("Operation secret is type %T not string", op.Metadata["secret"])
	}

	fingerprint, ok = op.Metadata["fingerprint"].(string)
	if !ok {
		return "", "", nil, fmt.Errorf("Operation fingerprint is type %T not string", op.Metadata["fingerprint"])
	}

	addressesRaw, ok := op.Metadata["addresses"].([]any)
	if !ok {
		return "", "", nil, fmt.Errorf("Operation addresses is type %T not []any", op.Metadata["addresses"])
	}

	addresses = make([]string, 0, len(addressesRaw))
	for i, address := range addressesRaw {
		addressString, ok := address.(string)
		if !ok {
			return "", "", nil, fmt.Errorf("Operation address index %d is type %T not string", i, address)
		}

		addresses = append(addresses, addressString)
	}

	return secret, fingerprint, addresses, nil
}

// WebsocketSecrets extracts the secrets for websockets from the operation's metadata.
func (op *Operation) WebsocketSecrets() (secrets map[string]string, err error) {
	if op.Class != OperationClassWebsocket {
		return nil, errors.New("Operation is not a websocket operation")
	}

	secrets = map[string]string{}
	for k, v := range op.Metadata {
		if k == MetadataEntityURL { // This field is not used as a secret.
			continue
		}

		vStr, ok := v.(string)
		if !ok {
			continue
		}

		secrets[k] = vStr
	}

	return secrets, nil
}
