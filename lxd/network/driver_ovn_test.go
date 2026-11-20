package network

import (
	"net"
	"testing"

	"github.com/stretchr/testify/require"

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
