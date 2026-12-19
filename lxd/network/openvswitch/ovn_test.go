package openvswitch

import (
	"net"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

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

func Test_logicalRouterRouteUUIDsMatching(t *testing.T) {
	_, defaultRoute, _ := net.ParseCIDR("0.0.0.0/0")
	_, subnet, _ := net.ParseCIDR("10.0.0.0/24")

	routesOutput := `aaaa,0.0.0.0/0,192.0.2.1,lrp-ext
bbbb,0.0.0.0/0,10.0.0.5,lrp-int
cccc,10.0.0.0/24,discard,
dddd,0.0.0.0/0,10.0.0.5,lrp-int
`

	tests := []struct {
		name         string
		routerOutput string
		routes       []OVNRouterRoute
		want         []string
	}{
		{
			name:         "Router without routes",
			routerOutput: "\n",
			routes:       []OVNRouterRoute{{Prefix: *defaultRoute}},
			want:         nil,
		},
		{
			name:         "Prefix only matches all of the router's routes for it",
			routerOutput: "aaaa bbbb cccc\n",
			routes:       []OVNRouterRoute{{Prefix: *defaultRoute}},
			want:         []string{"aaaa", "bbbb"},
		},
		{
			name:         "Port and next hop narrow the match",
			routerOutput: "aaaa bbbb cccc\n",
			routes:       []OVNRouterRoute{{Prefix: *defaultRoute, NextHop: net.ParseIP("10.0.0.5"), Port: "lrp-int"}},
			want:         []string{"bbbb"},
		},
		{
			name:         "Routes of other routers are ignored",
			routerOutput: "aaaa\n",
			routes:       []OVNRouterRoute{{Prefix: *defaultRoute, Port: "lrp-int"}},
			want:         nil,
		},
		{
			name:         "Discard route",
			routerOutput: "aaaa bbbb cccc\n",
			routes:       []OVNRouterRoute{{Prefix: *subnet, Discard: true}},
			want:         []string{"cccc"},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			assert.Equal(t, tt.want, logicalRouterRouteUUIDsMatching(tt.routerOutput, routesOutput, tt.routes))
		})
	}
}

func Test_logicalRouterRoutesParse(t *testing.T) {
	output := `IPv4 Routes
Route Table <main>:
               10.0.0.5               10.0.0.5 dst-ip lrp-int
            10.0.1.0/24               10.0.0.5 dst-ip lrp-int
            10.0.2.0/24                discard dst-ip
              0.0.0.0/0              192.0.2.1 dst-ip lrp-ext
Route Table other:
            10.0.3.0/24               10.0.0.6 dst-ip lrp-int`

	routes, err := logicalRouterRoutesParse(output)
	require.NoError(t, err)
	require.Len(t, routes, 4)

	assert.Equal(t, "10.0.0.5/32", routes[0].Prefix.String())
	assert.Equal(t, OVNRouterPort("lrp-int"), routes[0].Port)

	assert.Equal(t, "10.0.2.0/24", routes[2].Prefix.String())
	assert.True(t, routes[2].Discard)
	assert.Nil(t, routes[2].NextHop)
	assert.Equal(t, OVNRouterPort(""), routes[2].Port)

	assert.False(t, routes[3].Discard)
	assert.True(t, routes[3].NextHop.Equal(net.ParseIP("192.0.2.1")))
	assert.Equal(t, OVNRouterPort("lrp-ext"), routes[3].Port)
}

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
