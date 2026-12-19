package drivers

import (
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
