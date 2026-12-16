package openvswitch

import (
	"testing"

	"github.com/stretchr/testify/require"
)

func Test_aclRuleAddAppendArgs(t *testing.T) {
	client := &OVN{}

	fromArgs := client.aclRuleAddAppendArgs(nil, "port_group", "lxd_acl1", map[string]string{"lxd_port_group": "lxd_acl1"}, nil, OVNACLRule{
		Direction: "from-lport",
		Action:    "allow-related",
		Priority:  300,
		Match:     `inport == @lxd_acl1`,
	})
	require.Contains(t, fromArgs, "direction=from-lport")
	require.Contains(t, fromArgs, "options:apply-after-lb=true")

	toArgs := client.aclRuleAddAppendArgs(nil, "port_group", "lxd_acl1", map[string]string{"lxd_port_group": "lxd_acl1"}, nil, OVNACLRule{
		Direction: "to-lport",
		Action:    "allow-related",
		Priority:  300,
		Match:     `outport == @lxd_acl1`,
	})
	require.Contains(t, toArgs, "direction=to-lport")
	require.NotContains(t, toArgs, "options:apply-after-lb=true")
}
