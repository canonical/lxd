package network

import (
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/canonical/lxd/shared/api"
)

func Test_aclRulesUsePeer(t *testing.T) {
	// Peer referenced in egress destination.
	require.True(t, aclRulesUsePeer("ovnA", "peer1", []api.NetworkACLRule{
		{Destination: "@ovnA/peer1"},
	}))

	// Peer referenced in ingress source alongside other subjects.
	require.True(t, aclRulesUsePeer("ovnA", "peer1", []api.NetworkACLRule{
		{Source: "192.0.2.0/24, @ovnA/peer1"},
	}))

	// Different network or peer name must not match.
	require.False(t, aclRulesUsePeer("ovnA", "peer1", []api.NetworkACLRule{
		{Destination: "@ovnB/peer1"},
		{Destination: "@ovnA/peer2"},
		{Source: "@internal", Destination: "@external"},
	}))
}
