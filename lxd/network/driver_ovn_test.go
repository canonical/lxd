package network

import (
	"net"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/canonical/lxd/lxd/network/openvswitch"
	"github.com/canonical/lxd/shared/api"
)

func Test_ovnUplinkContainsRouterIP(t *testing.T) {
	bridgeWithRanges := map[string]string{
		"ipv4.address":    "10.10.10.1/24",
		"ipv4.ovn.ranges": "10.10.10.200-10.10.10.254",
		"ipv6.address":    "fd42:4242:4242:1010::1/64",
		"ipv6.ovn.ranges": "fd42:4242:4242:1010::200-fd42:4242:4242:1010::254",
	}

	bridgeNoRanges := map[string]string{
		"ipv4.address": "10.10.10.1/24",
		"ipv6.address": "fd42:4242:4242:1010::1/64",
	}

	physicalNoRanges := map[string]string{
		"ipv4.gateway": "192.0.2.1/24",
	}

	tests := []struct {
		name      string
		config    map[string]string
		keyPrefix string
		routerIP  string
		wantErr   bool
	}{
		{name: "IPv4 in ranges", config: bridgeWithRanges, keyPrefix: "ipv4", routerIP: "10.10.10.200"},
		{name: "IPv4 in subnet but not in ranges", config: bridgeWithRanges, keyPrefix: "ipv4", routerIP: "10.10.10.199", wantErr: true},
		{name: "IPv6 in ranges", config: bridgeWithRanges, keyPrefix: "ipv6", routerIP: "fd42:4242:4242:1010::254"},
		{name: "IPv6 in subnet but not in ranges", config: bridgeWithRanges, keyPrefix: "ipv6", routerIP: "fd42:4242:4242:1010::1", wantErr: true},
		{name: "IPv4 in bridge subnet without ranges", config: bridgeNoRanges, keyPrefix: "ipv4", routerIP: "10.10.10.50"},
		{name: "IPv4 not in bridge subnet without ranges", config: bridgeNoRanges, keyPrefix: "ipv4", routerIP: "10.10.11.50", wantErr: true},
		{name: "IPv6 in bridge subnet without ranges", config: bridgeNoRanges, keyPrefix: "ipv6", routerIP: "fd42:4242:4242:1010::50"},
		{name: "IPv6 not in bridge subnet without ranges", config: bridgeNoRanges, keyPrefix: "ipv6", routerIP: "fd42:4242:4242:1011::50", wantErr: true},
		{name: "IPv4 in physical gateway subnet", config: physicalNoRanges, keyPrefix: "ipv4", routerIP: "192.0.2.10"},
		{name: "IPv4 not in physical gateway subnet", config: physicalNoRanges, keyPrefix: "ipv4", routerIP: "198.51.100.10", wantErr: true},
		{name: "IPv6 on uplink without IPv6 subnet", config: physicalNoRanges, keyPrefix: "ipv6", routerIP: "2001:db8::10", wantErr: true},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			uplink := &api.Network{}
			uplink.Config = tt.config

			err := ovnUplinkContainsRouterIP(uplink, tt.keyPrefix, net.ParseIP(tt.routerIP))
			if tt.wantErr {
				require.Error(t, err)
				return
			}

			require.NoError(t, err)
		})
	}
}

func Test_ovnRouteConflict(t *testing.T) {
	_, defaultRoute, _ := net.ParseCIDR("0.0.0.0/0")
	_, subnet, _ := net.ParseCIDR("10.0.0.0/24")

	existing := []openvswitch.OVNRouterRoute{
		{Prefix: *defaultRoute, NextHop: net.ParseIP("192.0.2.1"), Port: "lrp-ext"},
		{Prefix: *subnet, NextHop: net.ParseIP("10.0.0.5"), Port: "lrp-int"},
	}

	// Taking over the default route is refused.
	require.Error(t, ovnRouteConflict(existing, []openvswitch.OVNRouterRoute{{Prefix: *defaultRoute, NextHop: net.ParseIP("10.0.0.6"), Port: "lrp-int"}}))

	// Taking over another NIC's route is refused.
	require.Error(t, ovnRouteConflict(existing, []openvswitch.OVNRouterRoute{{Prefix: *subnet, NextHop: net.ParseIP("10.0.0.6"), Port: "lrp-int"}}))

	// Re-adding the same route is fine.
	require.NoError(t, ovnRouteConflict(existing, []openvswitch.OVNRouterRoute{{Prefix: *subnet, NextHop: net.ParseIP("10.0.0.5"), Port: "lrp-int"}}))

	// A new prefix is fine.
	_, other, _ := net.ParseCIDR("10.0.1.0/24")
	require.NoError(t, ovnRouteConflict(existing, []openvswitch.OVNRouterRoute{{Prefix: *other, NextHop: net.ParseIP("10.0.0.5"), Port: "lrp-int"}}))
}

func Test_ovnNICRouteConflict(t *testing.T) {
	_, defaultRoute, _ := net.ParseCIDR("0.0.0.0/0")
	_, subnet, _ := net.ParseCIDR("10.0.0.0/24")
	_, peerSubnet, _ := net.ParseCIDR("10.1.0.0/24")
	_, discardSubnet, _ := net.ParseCIDR("10.2.0.0/24")

	existing := []openvswitch.OVNRouterRoute{
		{Prefix: *defaultRoute, NextHop: net.ParseIP("192.0.2.1"), Port: "lrp-ext"},
		{Prefix: *subnet, NextHop: net.ParseIP("10.0.0.5"), Port: "lrp-int"},
		{Prefix: *peerSubnet, NextHop: net.ParseIP("169.254.0.2"), Port: "lrp-peer-1"},
		{Prefix: *discardSubnet, Discard: true},
	}

	nicRoute := func(prefix *net.IPNet) []openvswitch.OVNRouterRoute {
		return []openvswitch.OVNRouterRoute{{Prefix: *prefix, NextHop: net.ParseIP("10.0.0.6"), Port: "lrp-int"}}
	}

	// The router's default route towards the uplink and its discard routes may be replaced.
	require.NoError(t, ovnNICRouteConflict(existing, nicRoute(defaultRoute), "lrp-ext"))
	require.NoError(t, ovnNICRouteConflict(existing, nicRoute(discardSubnet), "lrp-ext"))

	// Another NIC's route and a peering route may not.
	require.Error(t, ovnNICRouteConflict(existing, nicRoute(subnet), "lrp-ext"))
	require.Error(t, ovnNICRouteConflict(existing, nicRoute(peerSubnet), "lrp-ext"))
}

func Test_ovnPrefixesNotRoutedElsewhere(t *testing.T) {
	_, defaultRoute, _ := net.ParseCIDR("0.0.0.0/0")
	_, ownSubnet, _ := net.ParseCIDR("10.0.0.0/24")
	_, shared, _ := net.ParseCIDR("10.1.0.0/24")
	_, single, _ := net.ParseCIDR("10.2.0.0/24")

	nicRoutes := []openvswitch.OVNRouterRoute{
		{Prefix: *shared, NextHop: net.ParseIP("10.0.0.5"), Port: "lrp-int"},
		{Prefix: *single, NextHop: net.ParseIP("10.0.0.5"), Port: "lrp-int"},
		{Prefix: *ownSubnet, NextHop: net.ParseIP("10.0.0.5"), Port: "lrp-int"},
		{Prefix: *defaultRoute, NextHop: net.ParseIP("10.0.0.5"), Port: "lrp-int"},
	}

	existingRoutes := []openvswitch.OVNRouterRoute{
		// The router's own default route goes through the uplink port.
		{Prefix: *defaultRoute, NextHop: net.ParseIP("192.0.2.1"), Port: "lrp-ext"},
		// Another NIC also routes the shared prefix.
		{Prefix: *shared, NextHop: net.ParseIP("10.0.0.6"), Port: "lrp-int"},
		// Our own routes are ignored (as when reverting before they are deleted).
		{Prefix: *single, NextHop: net.ParseIP("10.0.0.5"), Port: "lrp-int"},
	}

	prefixes := []net.IPNet{*shared, *single, *ownSubnet, *defaultRoute}
	got := ovnPrefixesNotRoutedElsewhere(prefixes, existingRoutes, nicRoutes, "lrp-int", []string{ownSubnet.String()})
	require.Equal(t, []net.IPNet{*single, *defaultRoute}, got)
}

func Test_ovnPeerRouteConflict(t *testing.T) {
	_, defaultRoute, _ := net.ParseCIDR("0.0.0.0/0")
	_, subnet, _ := net.ParseCIDR("10.0.0.0/24")

	existing := []openvswitch.OVNRouterRoute{
		{Prefix: *defaultRoute, NextHop: net.ParseIP("192.0.2.1"), Port: "lrp-ext"},
		{Prefix: *subnet, NextHop: net.ParseIP("10.1.0.1"), Port: "lrp-peer"},
	}

	// Replacing the router's default route is refused.
	require.Error(t, ovnPeerRouteConflict(existing, []net.IPNet{*defaultRoute}, "lrp-peer"))

	// Routes already going through the peering port are replaced when applying the peering.
	require.NoError(t, ovnPeerRouteConflict(existing, []net.IPNet{*subnet}, "lrp-peer"))

	// A new prefix is fine.
	_, other, _ := net.ParseCIDR("10.2.0.0/24")
	require.NoError(t, ovnPeerRouteConflict(existing, []net.IPNet{*other}, "lrp-peer"))
}
