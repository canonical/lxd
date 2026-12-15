package drivers

import (
	"slices"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
)

// TestNftablesInstanceBridgeFilterDHCPChaddr checks that the bridge filter drops DHCP client
// packets whose BOOTP chaddr is not the instance MAC, in both the input and forward chains.
// Without this an instance can release or alter another instance's DHCP lease and DNS name by
// forging the chaddr, despite security.mac_filtering (GHSA-ch2g-rpx5-6fhp).
func TestNftablesInstanceBridgeFilterDHCPChaddr(t *testing.T) {
	var sb strings.Builder
	err := nftablesInstanceBridgeFilter.Execute(&sb, map[string]any{
		"chainSeparator": nftablesChainSeparator,
		"deviceLabel":    "proj_inst.eth0",
		"hostName":       "veth123",
		"hwAddr":         "00:16:3e:00:11:22",
		"hwAddrHex":      "0x00163e001122",
	})
	assert.NoError(t, err)

	out := sb.String()
	chaddrRule := `iifname "veth123" ether type ip udp dport 67 @th,288,48 != 0x00163e001122 drop`
	assert.Equal(t, 2, strings.Count(out, chaddrRule), "chaddr anti-spoof rule must appear in both the input and forward chains")
}

// TestNftablesInstanceBridgeFilterNeighborAdvertisement checks that the bridge filter reads the neighbor
// advertisement fields relative to the ICMPv6 header, and drops advertisements for targets outside the allowed
// subnets before accepting the allowed source addresses, in both the input and forward chains.
func TestNftablesInstanceBridgeFilterNeighborAdvertisement(t *testing.T) {
	var sb strings.Builder
	err := nftablesInstanceBridgeFilter.Execute(&sb, map[string]any{
		"chainSeparator": nftablesChainSeparator,
		"deviceLabel":    "proj_inst.eth0",
		"hostName":       "veth123",
		"hwAddr":         "00:16:3e:00:11:22",
		"hwAddrHex":      "0x00163e001122",
		"ipv6LinkLocal":  "fe80::216:3eff:fe00:1122",
		"ipv6Nets": []map[string]string{
			{"net": "2001:db8:1::2/128", "nBits": "128", "hexPrefix": "0x20010db8000100000000000000000002"},
			{"net": "2001:db8:2::/64", "nBits": "64", "hexPrefix": "0x20010db800020000"},
		},
	})
	assert.NoError(t, err)

	out := sb.String()
	assert.NotContains(t, out, "@nh,", "NDP fields must not be read at fixed offsets from the IPv6 header")

	macRule := `iifname "veth123" ether type ip6 icmpv6 type 136 @th,208,48 != 0x00163e001122 drop`
	assert.Equal(t, 2, strings.Count(out, macRule))

	expected := []string{
		`iifname "veth123" ether type ip6 icmpv6 type 136 @th,64,128 0x20010db8000100000000000000000002 accept`,
		`iifname "veth123" ether type ip6 icmpv6 type 136 @th,64,64 0x20010db800020000 accept`,
		`iifname "veth123" ether type ip6 icmpv6 type 136 drop`,
		`iifname "veth123" ether type ip6 ip6 saddr 2001:db8:1::2/128 accept`,
		`iifname "veth123" ether type ip6 ip6 saddr 2001:db8:2::/64 accept`,
		`iifname "veth123" ether type ip6 drop`,
	}

	chains := strings.Split(out, "\nchain ")
	for _, chain := range chains {
		if !strings.HasPrefix(chain, "in") && !strings.HasPrefix(chain, "fwd") {
			continue
		}

		var rules []string
		for line := range strings.SplitSeq(chain, "\n") {
			line = strings.TrimSpace(line)
			if slices.Contains(expected, line) {
				rules = append(rules, line)
			}
		}

		assert.Equal(t, expected, rules, "Unexpected IPv6 rule order in chain %q", strings.SplitN(chain, " ", 2)[0])
	}
}
