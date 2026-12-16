package acl

import (
	"net"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/canonical/lxd/lxd/network/openvswitch"
	"github.com/canonical/lxd/shared/api"
)

func Test_ovnRulePortToOVNACLMatch(t *testing.T) {
	tests := []struct {
		name         string
		protocol     string
		direction    string
		portCriteria []string
		expected     string
	}{
		{
			name:         "Multiple individual ports",
			protocol:     "tcp",
			direction:    "dst",
			portCriteria: []string{"8080", "9090"},
			expected:     "tcp.dst == 8080 || tcp.dst == 9090",
		},
		{
			name:         "Single port range",
			protocol:     "tcp",
			direction:    "dst",
			portCriteria: []string{"8000-8080"},
			expected:     "(tcp.dst >= 8000 && tcp.dst <= 8080)",
		},
		{
			name:         "Mixed ports and ranges",
			protocol:     "udp",
			direction:    "src",
			portCriteria: []string{"8080", "9090", "8000-8080"},
			expected:     "udp.src == 8080 || udp.src == 9090 || (udp.src >= 8000 && udp.src <= 8080)",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			result := ovnRulePortToOVNACLMatch(tt.protocol, tt.direction, tt.portCriteria...)
			if result != tt.expected {
				t.Errorf("Expected %q, got %q", tt.expected, result)
			}
		})
	}
}

func Benchmark_ovnRulePortToOVNACLMatch(b *testing.B) {
	for b.Loop() {
		ovnRulePortToOVNACLMatch("tcp", "dst", "8080", "9090", "8000-8080")
	}
}

func Test_ovnBaselineRules(t *testing.T) {
	routerPort := openvswitch.OVNSwitchPort("lxd-net1-ls-int-lsp-router")

	rsMatch := ovnBaselineRouterSolicitationMatch(routerPort)
	require.Contains(t, rsMatch, `ip6.dst == ff02::2`)
	require.Contains(t, rsMatch, `nd_rs`)
	require.Contains(t, rsMatch, `outport == "lxd-net1-ls-int-lsp-router"`)

	dhcpMatch := ovnBaselineDHCPMatch(routerPort)
	require.Contains(t, dhcpMatch, `ip4.dst == 255.255.255.255 && udp.dst == 67`)
	require.Contains(t, dhcpMatch, `ip6.dst == ff02::1:2 && udp.dst == 547`)

	v4Rule := ovnBaselineRouterDHCPRule(routerPort, net.ParseIP("10.0.0.1"))
	require.Equal(t, "to-lport", v4Rule.Direction)
	require.Equal(t, "allow", v4Rule.Action)
	require.Equal(t, `outport == "lxd-net1-ls-int-lsp-router" && ip4.dst == 10.0.0.1 && udp.dst == 67`, v4Rule.Match)

	v6Rule := ovnBaselineRouterDHCPRule(routerPort, net.ParseIP("fd42::1"))
	require.Equal(t, "to-lport", v6Rule.Direction)
	require.Equal(t, `outport == "lxd-net1-ls-int-lsp-router" && ip6.dst == fd42::1 && udp.dst == 547`, v6Rule.Match)

	toLport := []openvswitch.OVNACLRule{
		{Direction: "to-lport", Action: "allow", Priority: ovnACLPrioritySwitchAllow, Match: "(arp || nd)"},
		{Direction: "to-lport", Action: "allow", Priority: ovnACLPrioritySwitchAllow, Match: `inport == "lxd-net1-ls-int-lsp-router" && nd_ra`},
		{Direction: "to-lport", Action: "allow", Priority: ovnACLPrioritySwitchAllow, Match: rsMatch},
		v4Rule,
	}

	egress := ovnBaselineEgressRules(routerPort, toLport)
	require.Len(t, egress, 3, "inport == router rules must be skipped")
	for _, r := range egress {
		require.Equal(t, "from-lport", r.Direction)
		require.NotContains(t, r.Match, `outport == "lxd-net1-ls-int-lsp-router"`)
	}
}

func Test_ovnUpgradeInstanceNICDefaultRule(t *testing.T) {
	// Legacy egress default rule with to-lport and Action=allow must move to from-lport and allow-related.
	egressAllow := openvswitch.OVNACLRule{
		Direction: "to-lport",
		Action:    "allow",
		Priority:  ovnACLPriorityNICDefaultActionEgress,
		Match:     `inport == "lxd-net1-instance-abc-eth0"`,
	}

	require.True(t, ovnUpgradeInstanceNICDefaultRule(&egressAllow))
	require.Equal(t, "from-lport", egressAllow.Direction)
	require.Equal(t, "allow-related", egressAllow.Action)
	require.False(t, ovnUpgradeInstanceNICDefaultRule(&egressAllow), "must be idempotent")

	// Legacy egress default rule with reject must move to from-lport and keep reject.
	egressReject := openvswitch.OVNACLRule{
		Direction: "to-lport",
		Action:    "reject",
		Priority:  ovnACLPriorityNICDefaultActionEgress,
		Match:     `inport == "lxd-net1-instance-abc-eth0"`,
	}

	require.True(t, ovnUpgradeInstanceNICDefaultRule(&egressReject))
	require.Equal(t, "from-lport", egressReject.Direction)
	require.Equal(t, "reject", egressReject.Action)

	// Ingress default rule must remain on to-lport untouched.
	ingressReject := openvswitch.OVNACLRule{
		Direction: "to-lport",
		Action:    "reject",
		Priority:  ovnACLPriorityNICDefaultActionIngress,
		Match:     `outport == "lxd-net1-instance-abc-eth0"`,
	}

	require.False(t, ovnUpgradeInstanceNICDefaultRule(&ingressReject))
	require.Equal(t, "to-lport", ingressReject.Direction)
}

func Test_ovnRulesNeedOtherNetworkPeer(t *testing.T) {
	require.True(t, ovnRulesNeedOtherNetworkPeer("ovnB", api.NetworkACLRule{
		State:       "enabled",
		Destination: "@ovnA/peer1",
	}))
	require.True(t, ovnRulesNeedOtherNetworkPeer("ovnB", api.NetworkACLRule{
		State:  "logged",
		Source: "192.0.2.0/24, @ovnA/peer1",
	}))
	require.False(t, ovnRulesNeedOtherNetworkPeer("ovnA", api.NetworkACLRule{
		State:       "enabled",
		Destination: "@ovnA/peer1",
	}))
	require.False(t, ovnRulesNeedOtherNetworkPeer("ovnB", api.NetworkACLRule{
		State:       "disabled",
		Destination: "@ovnA/peer1",
	}))
	require.False(t, ovnRulesNeedOtherNetworkPeer("ovnB", api.NetworkACLRule{
		State:       "enabled",
		Source:      "@internal, @external, 192.0.2.0/24",
		Destination: "2001:db8::/64",
	}))
}

func Test_ovnRuleSubjectToOVNACLMatch(t *testing.T) {
	// CIDR with host bits set must be masked to its canonical network address.
	match, _, _, err := ovnRuleSubjectToOVNACLMatch("src", nil, nil, "192.0.2.5/24")
	require.NoError(t, err)
	require.Equal(t, "ip4.src == 192.0.2.0/24", match)

	match, _, _, err = ovnRuleSubjectToOVNACLMatch("dst", nil, nil, "2001:db8::5/64")
	require.NoError(t, err)
	require.Equal(t, "ip6.dst == 2001:db8::/64", match)

	// IPv4-mapped IPv6 must be canonicalized as IPv4.
	match, _, _, err = ovnRuleSubjectToOVNACLMatch("src", nil, nil, "::ffff:192.0.2.1")
	require.NoError(t, err)
	require.Equal(t, "ip4.src == 192.0.2.1", match)

	// IP ranges must emit canonical parsed addresses.
	match, _, _, err = ovnRuleSubjectToOVNACLMatch("dst", nil, nil, "192.0.2.1-192.0.2.10")
	require.NoError(t, err)
	require.Equal(t, "(ip4.dst >= 192.0.2.1 && ip4.dst <= 192.0.2.10)", match)
}

func Test_OVNACLPortGroupMatchesID(t *testing.T) {
	require.True(t, OVNACLPortGroupMatchesID("lxd_acl1", 1))
	require.True(t, OVNACLPortGroupMatchesID("lxd_acl1_net2", 1))
	require.False(t, OVNACLPortGroupMatchesID("lxd_acl10", 1))
	require.False(t, OVNACLPortGroupMatchesID("lxd_acl10_net2", 1))
	require.True(t, OVNACLPortGroupMatchesID("lxd_acl10", 10))
	require.True(t, OVNACLPortGroupMatchesID("lxd_acl10_net2", 10))
	require.False(t, OVNACLPortGroupMatchesID("lxd_net1", 1))
}

func Test_ovnInstanceNICLogPrefix(t *testing.T) {
	short := "abc-eth0"
	require.Equal(t, short, ovnInstanceNICLogPrefix(short))

	// Exact boundary: 63 - len("-ingress") == 55.
	boundary := strings.Repeat("a", 55)
	require.Equal(t, boundary, ovnInstanceNICLogPrefix(boundary))
	require.LessOrEqual(t, len(ovnInstanceNICLogPrefix(boundary)+"-ingress"), ovnACLNameMaxLength)

	// Two long NIC names sharing a 55-char prefix must be capped and produce distinct hashes.
	longA := strings.Repeat("x", 55) + "-nic-one"
	longB := strings.Repeat("x", 55) + "-nic-two"
	prefA := ovnInstanceNICLogPrefix(longA)
	prefB := ovnInstanceNICLogPrefix(longB)
	require.LessOrEqual(t, len(prefA+"-ingress"), ovnACLNameMaxLength)
	require.LessOrEqual(t, len(prefA+"-egress"), ovnACLNameMaxLength)
	require.LessOrEqual(t, len(prefB+"-ingress"), ovnACLNameMaxLength)
	require.NotEqual(t, prefA, prefB)
}
