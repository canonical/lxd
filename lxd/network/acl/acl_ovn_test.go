package acl

import (
	"net"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/canonical/lxd/lxd/db"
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
	match, _, _, err := ovnRuleSubjectToOVNACLMatch("src", false, nil, nil, "192.0.2.5/24")
	require.NoError(t, err)
	require.Equal(t, "ip4.src == 192.0.2.0/24", match)

	match, _, _, err = ovnRuleSubjectToOVNACLMatch("dst", true, nil, nil, "2001:db8::5/64")
	require.NoError(t, err)
	require.Equal(t, "ip6.dst == 2001:db8::/64", match)

	// IPv4-mapped IPv6 must be canonicalized as IPv4.
	match, _, _, err = ovnRuleSubjectToOVNACLMatch("src", false, nil, nil, "::ffff:192.0.2.1")
	require.NoError(t, err)
	require.Equal(t, "ip4.src == 192.0.2.1", match)

	// IP ranges must emit canonical parsed addresses.
	match, _, _, err = ovnRuleSubjectToOVNACLMatch("dst", true, nil, nil, "192.0.2.1-192.0.2.10")
	require.NoError(t, err)
	require.Equal(t, "(ip4.dst >= 192.0.2.1 && ip4.dst <= 192.0.2.10)", match)
}

func Test_ovnRuleCriteriaToOVNACLRule_FromLportSubjects(t *testing.T) {
	aclNameIDs := map[string]int64{
		"acl-src": 1,
		"acl-dst": 2,
	}

	peerTargetNetIDs := map[db.NetworkPeer]int64{
		{NetworkName: "ovnA", PeerName: "peera"}: 9,
	}

	matchReplace := ovnNetworkACLMatchReplace(3)

	applyReplace := func(m string) string {
		for find, repl := range matchReplace {
			m = strings.ReplaceAll(m, find, repl)
		}

		return m
	}

	// Non-legacy egress (from-lport) rules must never emit outport == for any subject.
	egressCases := []struct {
		name            string
		action          string
		wantAction      string
		source          string
		destination     string
		wantNetSpecific bool
		wantExpanded    string
	}{
		{
			name:            "@external",
			action:          "allow",
			wantAction:      "allow-related",
			destination:     "@external",
			wantNetSpecific: true,
			wantExpanded:    "(inport == @lxd_acl1) && (((ip4 && !ip4.mcast && ip4.dst != 255.255.255.255 && ip4.dst != $lxd_net3_routes_ip4) || (ip6 && !ip6.mcast && ip6.dst != fe80::/10 && ip6.dst != $lxd_net3_routes_ip6)))",
		},
		{
			name:            "#external",
			action:          "allow",
			wantAction:      "allow-related",
			destination:     "#external",
			wantNetSpecific: true,
			wantExpanded:    "(inport == @lxd_acl1) && (((ip4 && !ip4.mcast && ip4.dst != 255.255.255.255 && ip4.dst != $lxd_net3_routes_ip4) || (ip6 && !ip6.mcast && ip6.dst != fe80::/10 && ip6.dst != $lxd_net3_routes_ip6)))",
		},
		{
			name:            "@internal",
			action:          "allow",
			wantAction:      "allow-related",
			destination:     "@internal",
			wantNetSpecific: true,
			wantExpanded:    "(inport == @lxd_acl1) && ((ip4.dst == $lxd_net3_ip4 || ip6.dst == $lxd_net3_ip6))",
		},
		{
			name:            "#internal",
			action:          "allow",
			wantAction:      "allow-related",
			destination:     "#internal",
			wantNetSpecific: true,
			wantExpanded:    "(inport == @lxd_acl1) && ((ip4.dst == $lxd_net3_ip4 || ip6.dst == $lxd_net3_ip6))",
		},
		{
			name:            "drop @internal excludes router routes",
			action:          "drop",
			wantAction:      "drop",
			destination:     "@internal",
			wantNetSpecific: true,
			wantExpanded:    "(inport == @lxd_acl1) && ((ip4.dst == $lxd_net3_ip4 || ip6.dst == $lxd_net3_ip6))",
		},
		{
			name:            "ACL name",
			action:          "allow",
			wantAction:      "allow-related",
			destination:     "acl-dst",
			wantNetSpecific: true,
			wantExpanded:    "(inport == @lxd_acl1) && (((ip4.dst == $lxd_acl2_net3_ip4 && ip4.dst == $lxd_net3_ip4) || (ip6.dst == $lxd_acl2_net3_ip6 && ip6.dst == $lxd_net3_ip6)))",
		},
		{
			name:            "peer",
			action:          "allow",
			wantAction:      "allow-related",
			destination:     "@ovnA/peera",
			wantNetSpecific: false,
			wantExpanded:    "(inport == @lxd_acl1) && (ip6.dst == $lxd_net9_routes_ip6 || ip4.dst == $lxd_net9_routes_ip4)",
		},
		{
			name:            "CIDR",
			action:          "allow",
			wantAction:      "allow-related",
			destination:     "192.0.2.5/24",
			wantNetSpecific: false,
			wantExpanded:    "(inport == @lxd_acl1) && (ip4.dst == 192.0.2.0/24)",
		},
		{
			name:            "multi-subject destination",
			action:          "allow",
			wantAction:      "allow-related",
			destination:     "@internal, @external, acl-dst, @ovnA/peera, 192.0.2.5/24",
			wantNetSpecific: true,
			wantExpanded:    "(inport == @lxd_acl1) && ((ip4.dst == $lxd_net3_ip4 || ip6.dst == $lxd_net3_ip6) || ((ip4 && !ip4.mcast && ip4.dst != 255.255.255.255 && ip4.dst != $lxd_net3_routes_ip4) || (ip6 && !ip6.mcast && ip6.dst != fe80::/10 && ip6.dst != $lxd_net3_routes_ip6)) || ((ip4.dst == $lxd_acl2_net3_ip4 && ip4.dst == $lxd_net3_ip4) || (ip6.dst == $lxd_acl2_net3_ip6 && ip6.dst == $lxd_net3_ip6)) || ip6.dst == $lxd_net9_routes_ip6 || ip4.dst == $lxd_net9_routes_ip4 || ip4.dst == 192.0.2.0/24)",
		},
		{
			name:            "egress with source keeps inport",
			action:          "allow",
			wantAction:      "allow-related",
			source:          "@internal, @external, acl-dst",
			destination:     "@internal",
			wantNetSpecific: true,
			wantExpanded:    `(inport == @lxd_acl1) && (inport == @lxd_net3 || inport == "lxd-net3-ls-int-lsp-router" || inport == @lxd_acl2) && ((ip4.dst == $lxd_net3_ip4 || ip6.dst == $lxd_net3_ip6))`,
		},
	}

	for _, tc := range egressCases {
		t.Run("egress/"+tc.name, func(t *testing.T) {
			rule, netSpecific, _, err := ovnRuleCriteriaToOVNACLRule("egress", &api.NetworkACLRule{
				Action:      tc.action,
				Source:      tc.source,
				Destination: tc.destination,
			}, "lxd_acl1", aclNameIDs, peerTargetNetIDs, false)
			require.NoError(t, err)
			require.Equal(t, "from-lport", rule.Direction)
			require.Equal(t, tc.wantAction, rule.Action)
			require.Equal(t, tc.wantNetSpecific, netSpecific)
			require.NotContains(t, rule.Match, "outport ==")

			expanded := applyReplace(rule.Match)
			require.NotContains(t, expanded, "outport ==")
			require.NotContains(t, expanded, "$lxd_internal_dst")
			require.NotContains(t, expanded, "$lxd_external_dst")
			require.NotContains(t, expanded, "$lxd_net_suffix")
			require.NotContains(t, expanded, "$lxd_int_pg_ip")
			require.Equal(t, tc.wantExpanded, expanded)
		})
	}

	// Legacy egress (to-lport) rules keep outport selectors for transitional upgrades.
	legacyRule, netSpecific, _, err := ovnRuleCriteriaToOVNACLRule("egress", &api.NetworkACLRule{
		Action:      "allow",
		Destination: "@external",
	}, "lxd_acl1", aclNameIDs, peerTargetNetIDs, true)
	require.NoError(t, err)
	require.Equal(t, "to-lport", legacyRule.Direction)
	require.True(t, netSpecific)
	require.Equal(t, `(inport == @lxd_acl1) && (outport == "lxd-net3-ls-int-lsp-router")`, applyReplace(legacyRule.Match))

	// Ingress (to-lport) rules keep port-based inport selectors for @internal, @external, and ACL names.
	ingressRule, netSpecific, _, err := ovnRuleCriteriaToOVNACLRule("ingress", &api.NetworkACLRule{
		Action: "allow",
		Source: "@internal, @external, acl-dst",
	}, "lxd_acl1", aclNameIDs, peerTargetNetIDs, false)
	require.NoError(t, err)
	require.Equal(t, "to-lport", ingressRule.Direction)
	require.True(t, netSpecific)
	require.Equal(t, `(outport == @lxd_acl1) && (inport == @lxd_net3 || inport == "lxd-net3-ls-int-lsp-router" || inport == @lxd_acl2)`, applyReplace(ingressRule.Match))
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

func Test_ovnRemovePendingACLNet(t *testing.T) {
	statuses := []ovnACLStatus{
		{
			name:    "acl-a",
			aclInfo: &api.NetworkACL{},
			addACLNets: map[string]NetworkACLUsage{
				"ovn1": {ID: 1, Name: "ovn1", Type: "ovn"},
				"ovn2": {ID: 2, Name: "ovn2", Type: "ovn"},
			},
		},
		{
			name:    "acl-b",
			aclInfo: &api.NetworkACL{},
			addACLNets: map[string]NetworkACLUsage{
				"ovn2": {ID: 2, Name: "ovn2", Type: "ovn"},
			},
		},
	}

	ovnRemovePendingACLNet(statuses, "acl-a", "ovn2")

	// Removing an already-created per-network port group must prevent duplicate creation for acl-a
	// without affecting acl-a's other pending networks, acl-a's rule application, or acl-b.
	require.NotContains(t, statuses[0].addACLNets, "ovn2")
	require.Contains(t, statuses[0].addACLNets, "ovn1")
	require.NotNil(t, statuses[0].aclInfo)
	require.Contains(t, statuses[1].addACLNets, "ovn2")
}

func Test_ovnAddReferencedACLs(t *testing.T) {
	info := &api.NetworkACL{}
	info.Ingress = []api.NetworkACLRule{
		{
			State:  "enabled",
			Source: "10.0.0.5, fd42::5, 10.0.0.0/24, 10.0.0.1-10.0.0.10, @internal, #external, @ovnA/peer1, acl-in",
		},
	}

	info.Egress = []api.NetworkACLRule{
		{
			State:       "enabled",
			Destination: "10.0.0.5, fd42::5, 192.0.2.0/24, 192.0.2.1-192.0.2.10, @internal, #external, @ovnA/peer1, acl-out",
		},
		{
			State:       "disabled",
			Destination: "acl-disabled",
		},
	}

	referenced := map[string]struct{}{}
	ovnAddReferencedACLs(info, referenced)
	require.Equal(t, map[string]struct{}{
		"acl-in":       {},
		"acl-out":      {},
		"acl-disabled": {},
	}, referenced)

	referencedEgress := map[string]struct{}{}
	ovnAddReferencedEgressDstACLs(info, referencedEgress)
	require.Equal(t, map[string]struct{}{
		"acl-out": {},
	}, referencedEgress)
}

func Test_addPortGroupFromLportAllow(t *testing.T) {
	rules := addPortGroupFromLportAllow("lxd_acl1", nil)
	require.Len(t, rules, 2)
	require.Equal(t, "from-lport", rules[0].Direction)
	require.Equal(t, ovnACLPriorityPortGroupFromLportAllow, rules[0].Priority)
	require.Equal(t, "inport == @lxd_acl1 && (arp || nd || (nd_rs && ip6.dst == ff02::2))", rules[0].Match)
	require.Equal(t, "from-lport", rules[1].Direction)
	require.Equal(t, ovnACLPriorityPortGroupFromLportAllow, rules[1].Priority)
	require.Contains(t, rules[1].Match, "ip4.dst == 255.255.255.255")
	require.Contains(t, rules[1].Match, "ip6.dst == ff02::1:2")
}
