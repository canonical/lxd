package drivers

import (
	"net"
	"slices"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// TestXtablesFilterIptablesRulesNeighborAdvertisementExtensionHeaders checks that neighbor advertisements with
// IPv6 extension headers are dropped before the fixed offset checks of their target and MAC address.
func TestXtablesFilterIptablesRulesNeighborAdvertisementExtensionHeaders(t *testing.T) {
	_, ipv6Net, err := net.ParseCIDR("2001:db8:1::2/128")
	require.NoError(t, err)

	xt := Xtables{}
	for _, parentManaged := range []bool{true, false} {
		rules, err := xt.generateFilterIptablesRules("br0", "veth123", "00:16:3e:00:11:22", []*net.IPNet{ipv6Net}, parentManaged)
		require.NoError(t, err)

		chains := []string{"INPUT", "FORWARD"}
		if parentManaged {
			chains = []string{iptablesChainNICFilterPrefix + "_br0"}
		}

		for _, chain := range chains {
			// The rules are prepended, so the last generated rule for a chain is the first one evaluated.
			var first []string
			for _, rule := range rules {
				if rule[1] == chain {
					first = rule
				}
			}

			require.NotNil(t, first, "No rules generated for chain %q", chain)
			assert.True(t, slices.Contains(first, "ipv6header"), "First rule in chain %q must drop neighbor advertisements with extension headers: %v", chain, first)
			assert.Equal(t, []string{"--icmpv6-type", "136"}, first[12:14])
			assert.Equal(t, "DROP", first[len(first)-1])
		}
	}
}
