package openvswitch

import (
	"net"
	"testing"

	"github.com/stretchr/testify/assert"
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

func Test_logicalRouterRouteMatches(t *testing.T) {
	_, defaultRoute, _ := net.ParseCIDR("0.0.0.0/0")
	_, subnet, _ := net.ParseCIDR("10.0.0.0/24")
	_, host, _ := net.ParseCIDR("10.0.0.5/32")

	tests := []struct {
		name       string
		ipPrefix   string
		nextHop    string
		outputPort string
		route      OVNRouterRoute
		expected   bool
	}{
		{"Default route on uplink port", "0.0.0.0/0", "192.0.2.1", "lrp-ext", OVNRouterRoute{Prefix: *defaultRoute, Port: "lrp-ext"}, true},
		{"Default route through a NIC is not the uplink default route", "0.0.0.0/0", "10.0.0.5", "lrp-int", OVNRouterRoute{Prefix: *defaultRoute, Port: "lrp-ext"}, false},
		{"Matching next hop and port", "10.0.0.0/24", "10.0.0.5", "lrp-int", OVNRouterRoute{Prefix: *subnet, NextHop: net.ParseIP("10.0.0.5"), Port: "lrp-int"}, true},
		{"Different next hop", "10.0.0.0/24", "10.0.0.6", "lrp-int", OVNRouterRoute{Prefix: *subnet, NextHop: net.ParseIP("10.0.0.5"), Port: "lrp-int"}, false},
		{"Discard route not matched by a next hop route", "10.0.0.0/24", "discard", "", OVNRouterRoute{Prefix: *subnet, NextHop: net.ParseIP("10.0.0.5"), Port: "lrp-int"}, false},
		{"Discard route", "10.0.0.0/24", "discard", "", OVNRouterRoute{Prefix: *subnet, Discard: true}, true},
		{"Host route without prefix length", "10.0.0.5", "10.0.0.5", "lrp-int", OVNRouterRoute{Prefix: *host, NextHop: net.ParseIP("10.0.0.5"), Port: "lrp-int"}, true},
		{"Different prefix", "10.0.1.0/24", "10.0.0.5", "lrp-int", OVNRouterRoute{Prefix: *subnet}, false},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			assert.Equal(t, tt.expected, logicalRouterRouteMatches(tt.ipPrefix, tt.nextHop, tt.outputPort, tt.route))
		})
	}
}
