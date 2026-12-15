package drivers

import (
	"log"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func Test_portRangesFromSlice(t *testing.T) {
	tests := []struct {
		name     string
		ports    []uint64
		expected [][2]uint64
	}{
		{
			name:     "Single port",
			ports:    []uint64{80},
			expected: [][2]uint64{{80, 1}},
		},
		{
			name:     "Single range",
			ports:    []uint64{80, 81, 82, 83},
			expected: [][2]uint64{{80, 4}},
		},
		{
			name:  "Multiple (single) ports",
			ports: []uint64{80, 90, 100},
			expected: [][2]uint64{
				{80, 1},
				{90, 1},
				{100, 1},
			},
		},
		{
			name:  "Multiple ranges",
			ports: []uint64{80, 81, 82, 90, 91, 92, 100, 101, 102},
			expected: [][2]uint64{
				{80, 3},
				{90, 3},
				{100, 3},
			},
		},
		{
			name:  "Mixed ranges and single ports",
			ports: []uint64{80, 81, 82, 87, 90, 91, 92, 88, 100, 101, 102, 89},
			expected: [][2]uint64{
				{80, 3},
				{87, 1},
				{90, 3},
				{88, 1},
				{100, 3},
				{89, 1},
			},
		},
	}

	for i, tt := range tests {
		log.Printf("Running test #%d: %s", i, tt.name)
		ranges := portRangesFromSlice(tt.ports)
		assert.ElementsMatch(t, ranges, tt.expected)
	}
}

func Test_getOptimisedSNATRanges(t *testing.T) {
	tests := []struct {
		name     string
		forward  *AddressForward
		expected map[[2]uint64][2]uint64
	}{
		{
			name: "Equal ports (single)",
			forward: &AddressForward{
				ListenPorts: []uint64{80},
				TargetPorts: []uint64{80},
			},
			expected: map[[2]uint64][2]uint64{
				{80, 1}: {80, 1},
			},
		},
		{
			name: "Equal ports (range)",
			forward: &AddressForward{
				ListenPorts: []uint64{80, 81, 82, 83},
				TargetPorts: []uint64{80, 81, 82, 83},
			},
			expected: map[[2]uint64][2]uint64{
				{80, 4}: {80, 4},
			},
		},
		{
			name: "Unequal ports (single)",
			forward: &AddressForward{
				ListenPorts: []uint64{80},
				TargetPorts: []uint64{8080},
			},
			expected: map[[2]uint64][2]uint64{
				{80, 1}: {8080, 1},
			},
		},
		{
			name: "Unequal ports (range)",
			forward: &AddressForward{
				ListenPorts: []uint64{80, 81, 82, 83},
				TargetPorts: []uint64{90, 91, 92, 93},
			},
			expected: map[[2]uint64][2]uint64{
				{80, 1}: {90, 1},
				{81, 1}: {91, 1},
				{82, 1}: {92, 1},
				{83, 1}: {93, 1},
			},
		},
		{
			name: "Unequal ports (range)",
			forward: &AddressForward{
				ListenPorts: []uint64{80, 81, 82, 83},
				TargetPorts: []uint64{90, 91, 92, 93},
			},
			expected: map[[2]uint64][2]uint64{
				{80, 1}: {90, 1},
				{81, 1}: {91, 1},
				{82, 1}: {92, 1},
				{83, 1}: {93, 1},
			},
		},
		{
			name: "Mixed ranges and single ports",
			forward: &AddressForward{
				ListenPorts: []uint64{80, 81, 82, 83, 200, 201, 202, 203, 100, 101},
				TargetPorts: []uint64{80, 81, 110, 120, 200, 201, 202, 203, 100, 101},
			},
			expected: map[[2]uint64][2]uint64{
				{80, 2}:  {80, 2},
				{82, 1}:  {110, 1},
				{83, 1}:  {120, 1},
				{200, 4}: {200, 4},
				{100, 2}: {100, 2},
			},
		},
		{
			name: "Target range longer than listen range",
			forward: &AddressForward{
				ListenPorts: []uint64{100, 101, 300},
				TargetPorts: []uint64{100, 101, 102},
			},
			expected: map[[2]uint64][2]uint64{
				{100, 2}: {100, 2},
				{300, 1}: {102, 1},
			},
		},
		{
			name: "Repeated target port",
			forward: &AddressForward{
				ListenPorts: []uint64{2, 3, 10, 11},
				TargetPorts: []uint64{2, 7, 2, 3},
			},
			expected: map[[2]uint64][2]uint64{
				{2, 1}:  {2, 1},
				{3, 1}:  {7, 1},
				{10, 1}: {2, 1},
				{11, 1}: {3, 1},
			},
		},
	}

	for _, tt := range tests {
		actual := getOptimisedDNATRanges(tt.forward)
		assert.Equal(t, tt.expected, actual)
	}
}

func Test_bridgePreroutingMACFilter(t *testing.T) {
	var rendered strings.Builder
	err := nftablesInstanceBridgeFilter.Execute(&rendered, map[string]any{
		"chainSeparator": nftablesChainSeparator,
		"deviceLabel":    "c1.eth0",
		"hostName":       "veth1234",
		"hwAddr":         "00:16:3e:aa:bb:cc",
		"hwAddrHex":      "0x00163eaabbcc",
	})
	require.NoError(t, err)

	output := rendered.String()
	_, prertRest, found := strings.Cut(output, "chain prert.c1.eth0 {")
	require.True(t, found)
	prertBody, _, found := strings.Cut(prertRest, "}")
	require.True(t, found)
	assert.Contains(t, prertBody, "type filter hook prerouting priority -300; policy accept;")
	assert.Contains(t, prertBody, `iifname "veth1234" ether saddr != 00:16:3e:aa:bb:cc drop`)

	_, fwdRest, found := strings.Cut(output, "chain fwd.c1.eth0 {")
	require.True(t, found)
	fwdBody, _, found := strings.Cut(fwdRest, "}")
	require.True(t, found)
	assert.NotContains(t, fwdBody, "ether saddr !=")

	xt := Xtables{}
	rules, err := xt.generateFilterEbtablesRules("veth1234", "00:16:3e:aa:bb:cc", nil, nil)
	require.NoError(t, err)
	expectedPrerouting := []string{"ebtables", "-t", "nat", "-A", "PREROUTING", "-s", "!", "00:16:3e:aa:bb:cc", "-i", "veth1234", "-j", "DROP"}
	assert.Equal(t, expectedPrerouting, rules[0])

	active := append([]string(nil), expectedPrerouting...)
	assert.True(t, xt.matchEbtablesRule(active, rules[0], true))
	assert.Equal(t, []string{"ebtables", "-t", "nat", "-D", "PREROUTING", "-s", "!", "00:16:3e:aa:bb:cc", "-i", "veth1234", "-j", "DROP"}, active)
}
