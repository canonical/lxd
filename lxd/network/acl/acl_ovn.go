package acl

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/canonical/lxd/lxd/db"
	"github.com/canonical/lxd/lxd/db/cluster"
	"github.com/canonical/lxd/lxd/instance"
	"github.com/canonical/lxd/lxd/network/openvswitch"
	"github.com/canonical/lxd/lxd/state"
	"github.com/canonical/lxd/shared"
	"github.com/canonical/lxd/shared/api"
	"github.com/canonical/lxd/shared/logger"
	"github.com/canonical/lxd/shared/revert"
	"github.com/canonical/lxd/shared/validate"
)

// OVN ACL rule priorities.
const ovnACLPriorityPortGroupDefaultAction = 0
const ovnACLPriorityNICDefaultActionIngress = 100

// ovnACLNameMaxLength is the longest ACL name (the label of its log entries) that OVN accepts.
const ovnACLNameMaxLength = 63

// Egress rules are from-lport and ingress rules are to-lport, which OVN evaluates as separate tables.
// Traffic between two NICs has to pass both, so the priorities only compare within a direction.
const ovnACLPriorityNICDefaultActionEgress = 111
const ovnACLPrioritySwitchAllow = 200
const ovnACLPriorityPortGroupAllow = 300
const ovnACLPriorityPortGroupReject = 400
const ovnACLPriorityPortGroupDrop = 500

// ovnACLPriorityPortGroupFromLportAllow needs to be >10 higher than the port group priorities it overrides.
const ovnACLPriorityPortGroupFromLportAllow = 600

// ovnACLPortGroupPrefix prefix used when naming ACL related port groups in OVN.
const ovnACLPortGroupPrefix = "lxd_acl"

// OVNACLPortGroupName returns the port group name for a Network ACL ID.
func OVNACLPortGroupName(networkACLID int64) openvswitch.OVNPortGroup {
	// OVN doesn't match port groups that have a "-" in them. So use an "_" for the separator.
	// This is because OVN port group names must match: [a-zA-Z_.][a-zA-Z_.0-9]*.
	return openvswitch.OVNPortGroup(fmt.Sprintf("%s%d", ovnACLPortGroupPrefix, networkACLID))
}

// OVNACLPortGroupMatchesID indicates whether the port group belongs to the Network ACL ID.
func OVNACLPortGroupMatchesID(portGroup openvswitch.OVNPortGroup, networkACLID int64) bool {
	prefix := string(OVNACLPortGroupName(networkACLID))

	// Match the ID as a whole (bare prefix or prefix and separator), so that ACL 1 does not match ACL 10.
	return string(portGroup) == prefix || strings.HasPrefix(string(portGroup), prefix+"_")
}

// OVNACLNetworkPortGroupName returns the port group name for a Network ACL ID and Network ID.
func OVNACLNetworkPortGroupName(networkACLID int64, networkID int64) openvswitch.OVNPortGroup {
	// OVN doesn't match port groups that have a "-" in them. So use an "_" for the separator.
	// This is because OVN port group names must match: [a-zA-Z_.][a-zA-Z_.0-9]*.
	return openvswitch.OVNPortGroup(fmt.Sprintf("%s%d_net%d", ovnACLPortGroupPrefix, networkACLID, networkID))
}

// OVNIntSwitchPortGroupName returns the port group name for a Network ID.
func OVNIntSwitchPortGroupName(networkID int64) openvswitch.OVNPortGroup {
	return openvswitch.OVNPortGroup(fmt.Sprintf("lxd_net%d", networkID))
}

// OVNIntSwitchPortGroupAddressSetPrefix returns the internal switch routes address set prefix for a Network ID.
func OVNIntSwitchPortGroupAddressSetPrefix(networkID int64) openvswitch.OVNAddressSet {
	return openvswitch.OVNAddressSet(fmt.Sprintf("%s_routes", OVNIntSwitchPortGroupName(networkID)))
}

// OVNNetworkPrefix returns the prefix used for OVN entities related to a Network ID.
func OVNNetworkPrefix(networkID int64) string {
	return fmt.Sprintf("lxd-net%d", networkID)
}

// OVNIntSwitchName returns the internal logical switch name for a Network ID.
func OVNIntSwitchName(networkID int64) openvswitch.OVNSwitch {
	return openvswitch.OVNSwitch(OVNNetworkPrefix(networkID) + "-ls-int")
}

// OVNIntSwitchRouterPortName returns OVN logical internal switch router port name.
func OVNIntSwitchRouterPortName(networkID int64) openvswitch.OVNSwitchPort {
	return openvswitch.OVNSwitchPort(fmt.Sprintf("%s-lsp-router", OVNIntSwitchName(networkID)))
}

// OVNEnsureACLs ensures that the requested aclNames exist as OVN port groups (creates & applies ACL rules if not),
// If reapplyRules is true then the current ACL rules in the database are applied to the existing port groups
// rather than just new ones. Any ACLs referenced in the requested ACLs rules are also created as empty OVN port
// groups if needed. If a requested ACL exists, but has no ACL rules applied, then the current rules are loaded out
// of the database and applied. For each network provided in aclNets, the network specific port group for each ACL
// is checked for existence (it is created & applies network specific ACL rules if not).
// Returns a revert fail function that can be used to undo this function if a subsequent step fails.
func OVNEnsureACLs(ctx context.Context, s *state.State, l logger.Logger, client *openvswitch.OVN, aclProjectName string, aclNameIDs map[string]int64, aclNets map[string]NetworkACLUsage, aclNames []string, reapplyRules bool) (revert.Hook, error) {
	return ovnEnsureACLs(ctx, s, l, client, aclProjectName, aclNameIDs, aclNets, aclNames, reapplyRules, false)
}

// OVNEnsureACLsTransitional re-applies the ACLs with their egress rules in both directions.
// This is only for upgrading NICs that still have a to-lport egress default rule, see OVNUpgradeInstanceNICDefaultRules.
func OVNEnsureACLsTransitional(ctx context.Context, s *state.State, l logger.Logger, client *openvswitch.OVN, aclProjectName string, aclNameIDs map[string]int64, aclNets map[string]NetworkACLUsage, aclNames []string) (revert.Hook, error) {
	return ovnEnsureACLs(ctx, s, l, client, aclProjectName, aclNameIDs, aclNets, aclNames, true, true)
}

// ovnACLStatus tracks port group creation and rule-application state for an ACL in ovnEnsureACLs.
type ovnACLStatus struct {
	name       string
	uuid       openvswitch.OVNPortGroupUUID
	aclInfo    *api.NetworkACL
	addACLNets map[string]NetworkACLUsage
}

// ovnRemovePendingACLNet removes a per-network port group from pending creation maps once it has already been created.
func ovnRemovePendingACLNet(statuses []ovnACLStatus, aclName string, netName string) {
	for _, status := range statuses {
		if status.name == aclName {
			delete(status.addACLNets, netName)
		}
	}
}

// ovnEnsureACLs is OVNEnsureACLs with an option to keep pre-split to-lport egress rules next to the from-lport ones.
func ovnEnsureACLs(ctx context.Context, s *state.State, l logger.Logger, client *openvswitch.OVN, aclProjectName string, aclNameIDs map[string]int64, aclNets map[string]NetworkACLUsage, aclNames []string, reapplyRules bool, legacyEgress bool) (revert.Hook, error) {
	revert := revert.New()
	defer revert.Fail()

	var err error
	var projectID int64
	err = s.DB.Cluster.Transaction(ctx, func(ctx context.Context, tx *db.ClusterTx) error {
		projectID, err = cluster.GetProjectID(ctx, tx.Tx(), aclProjectName)
		if err != nil {
			return fmt.Errorf("Failed getting project ID for project %q: %w", aclProjectName, err)
		}

		return err
	})
	if err != nil {
		return nil, err
	}

	peerTargetNetIDs, err := s.DB.Cluster.GetNetworkPeersTargetNetworkIDs(aclProjectName, db.NetworkTypeOVN)
	if err != nil {
		return nil, fmt.Errorf("Failed getting peer connection mappings: %w", err)
	}

	// First check all ACL Names map to IDs in supplied aclNameIDs.
	for _, aclName := range aclNames {
		_, found := aclNameIDs[aclName]
		if !found {
			return nil, fmt.Errorf("Cannot find security ACL ID for %q", aclName)
		}
	}

	// Next check which OVN port groups need creating and which exist already.
	existingACLPortGroups := []ovnACLStatus{}
	createACLPortGroups := []ovnACLStatus{}

	for _, aclName := range aclNames {
		portGroupName := OVNACLPortGroupName(aclNameIDs[aclName])

		// Check if port group exists and has ACLs.
		portGroupUUID, portGroupHasACLs, err := client.PortGroupInfo(portGroupName)
		if err != nil {
			return nil, fmt.Errorf("Failed getting port group UUID for security ACL %q setup: %w", aclName, err)
		}

		if portGroupUUID == "" {
			var aclInfo *api.NetworkACL

			err := s.DB.Cluster.Transaction(ctx, func(ctx context.Context, tx *db.ClusterTx) error {
				// Load the config we'll need to create the port group with ACL rules.
				_, aclInfo, err = tx.GetNetworkACL(ctx, aclProjectName, aclName)

				return err
			})
			if err != nil {
				return nil, fmt.Errorf("Failed loading Network ACL %q: %w", aclName, err)
			}

			createACLPortGroups = append(createACLPortGroups, ovnACLStatus{name: aclName, aclInfo: aclInfo})
		} else {
			var aclInfo *api.NetworkACL
			addACLNets := make(map[string]NetworkACLUsage)

			// Check each per-ACL-per-network port group exists.
			for _, aclNet := range aclNets {
				netPortGroupName := OVNACLNetworkPortGroupName(aclNameIDs[aclName], aclNet.ID)
				netPortGroupUUID, _, err := client.PortGroupInfo(netPortGroupName)
				if err != nil {
					return nil, fmt.Errorf("Failed getting port group UUID for security ACL %q setup: %w", aclName, err)
				}

				if netPortGroupUUID == "" {
					addACLNets[aclNet.Name] = aclNet
				}
			}

			// If we are being asked to forcefully reapply the rules, or if the port group exists but
			// doesn't have any rules, then we load the current rule set from the database to apply.
			// Note: An empty ACL list on a port group means it has only been partially setup, as
			// even LXD Network ACLs with no rules should have at least 1 OVN ACL applied because of
			// the default rule we add. We also need to reapply the rules if we are adding any
			// new per-ACL-per-network port groups.
			if reapplyRules || !portGroupHasACLs || len(addACLNets) > 0 {
				err = s.DB.Cluster.Transaction(ctx, func(ctx context.Context, tx *db.ClusterTx) error {
					_, aclInfo, err = tx.GetNetworkACL(ctx, aclProjectName, aclName)

					return err
				})
				if err != nil {
					return nil, fmt.Errorf("Failed loading Network ACL %q: %w", aclName, err)
				}
			}

			// Storing non-nil aclInfo in the ovnACLStatus struct will trigger rule applying.
			existingACLPortGroups = append(existingACLPortGroups, ovnACLStatus{name: aclName, uuid: portGroupUUID, aclInfo: aclInfo, addACLNets: addACLNets})
		}
	}

	// Build a list of referenced ACLs in the rules of ACLs we need to create.
	// We will create port groups (without ACL rules) for any missing referenced ACL OVN port groups so that
	// when we add the rules for the new ACL port groups this doesn't trigger an OVN log error about missing
	// port groups.
	referencedACLs := make(map[string]struct{}, 0)
	referencedEgressDstACLs := make(map[string]struct{}, 0)
	for _, aclStatus := range createACLPortGroups {
		ovnAddReferencedACLs(aclStatus.aclInfo, referencedACLs)
		ovnAddReferencedEgressDstACLs(aclStatus.aclInfo, referencedEgressDstACLs)
	}

	// Also add referenced ACLs in existing ACL rulesets that are about to have their rules applied.
	for _, aclStatus := range existingACLPortGroups {
		if aclStatus.aclInfo == nil {
			continue
		}

		ovnAddReferencedACLs(aclStatus.aclInfo, referencedACLs)
		ovnAddReferencedEgressDstACLs(aclStatus.aclInfo, referencedEgressDstACLs)
	}

	// Remove any references for our creation ACLs as we don't want to try and create them twice.
	for _, aclStatus := range createACLPortGroups {
		delete(referencedACLs, aclStatus.name)
		delete(referencedEgressDstACLs, aclStatus.name)
	}

	// Create any missing port groups for the referenced ACLs before creating the requested ACL port groups.
	// This way the referenced port groups will exist for any rules that referenced them in the creation ACLs.
	// Note: We only create the empty port group, we do not add the ACL rules, so it is expected that any
	// future direct assignment of these referenced ACLs will trigger the ACL rules being added if needed.
	for aclName := range referencedACLs {
		aclID, found := aclNameIDs[aclName]
		if !found {
			continue
		}

		portGroupName := OVNACLPortGroupName(aclID)

		// Check if port group exists.
		portGroupUUID, _, err := client.PortGroupInfo(portGroupName)
		if err != nil {
			return nil, fmt.Errorf("Failed getting port group UUID for security ACL %q setup: %w", aclName, err)
		}

		if portGroupUUID == "" {
			l.Debug("Creating empty referenced ACL OVN port group", logger.Ctx{"networkACL": aclName, "portGroup": portGroupName})

			err := client.PortGroupAdd(projectID, portGroupName, "", "")
			if err != nil {
				return nil, fmt.Errorf("Failed creating port group %q for referenced security ACL %q setup: %w", portGroupName, aclName, err)
			}

			revert.Add(func() { _ = client.PortGroupDelete(portGroupName) })
		}

		// Egress destination ACL references use per-network port-group address sets to preserve network identity.
		_, isEgressDst := referencedEgressDstACLs[aclName]
		if isEgressDst {
			for _, aclNet := range aclNets {
				netPortGroupName := OVNACLNetworkPortGroupName(aclID, aclNet.ID)
				netPortGroupUUID, _, err := client.PortGroupInfo(netPortGroupName)
				if err != nil {
					return nil, fmt.Errorf("Failed getting port group UUID for referenced security ACL %q setup: %w", aclName, err)
				}

				if netPortGroupUUID == "" {
					l.Debug("Creating empty referenced ACL OVN network port group", logger.Ctx{"networkACL": aclName, "portGroup": netPortGroupName})

					err := client.PortGroupAdd(projectID, netPortGroupName, portGroupName, OVNIntSwitchName(aclNet.ID), OVNIntSwitchRouterPortName(aclNet.ID))
					if err != nil {
						return nil, fmt.Errorf("Failed creating port group %q for referenced security ACL %q and network %q setup: %w", netPortGroupName, aclName, aclNet.Name, err)
					}

					revert.Add(func() { _ = client.PortGroupDelete(netPortGroupName) })
					ovnRemovePendingACLNet(existingACLPortGroups, aclName, aclNet.Name)
				}
			}
		}
	}

	// Create the needed port groups and then apply ACL rules to new port groups.
	for _, aclStatus := range createACLPortGroups {
		portGroupName := OVNACLPortGroupName(aclNameIDs[aclStatus.name])
		l.Debug("Creating ACL OVN port group", logger.Ctx{"networkACL": aclStatus.name, "portGroup": portGroupName})

		err := client.PortGroupAdd(projectID, portGroupName, "", "")
		if err != nil {
			return nil, fmt.Errorf("Failed creating port group %q for security ACL %q setup: %w", portGroupName, aclStatus.name, err)
		}

		revert.Add(func() { _ = client.PortGroupDelete(portGroupName) })

		// Create any per-ACL-per-network port groups needed.
		for _, aclNet := range aclNets {
			netPortGroupName := OVNACLNetworkPortGroupName(aclNameIDs[aclStatus.name], aclNet.ID)
			l.Debug("Creating ACL OVN network port group", logger.Ctx{"networkACL": aclStatus.name, "portGroup": netPortGroupName})

			// Create OVN network specific port group and link it to switch by adding the router port.
			err = client.PortGroupAdd(projectID, netPortGroupName, portGroupName, OVNIntSwitchName(aclNet.ID), OVNIntSwitchRouterPortName(aclNet.ID))
			if err != nil {
				return nil, fmt.Errorf("Failed creating port group %q for security ACL %q and network %q setup: %w", portGroupName, aclStatus.name, aclNet.Name, err)
			}

			revert.Add(func() { _ = client.PortGroupDelete(netPortGroupName) })
		}

		// Now apply our ACL rules to port group (and any per-ACL-per-network port groups needed).
		err = ovnApplyToPortGroup(l, client, aclStatus.aclInfo, portGroupName, aclNameIDs, aclNets, peerTargetNetIDs, legacyEgress)
		if err != nil {
			return nil, fmt.Errorf("Failed applying ACL rules to port group %q for security ACL %q setup: %w", portGroupName, aclStatus.name, err)
		}
	}

	// Create any missing per-ACL-per-network port groups for existing ACL port groups, and apply the ACL rules
	// to them and the main ACL port group (if needed).
	for _, aclStatus := range existingACLPortGroups {
		portGroupName := OVNACLPortGroupName(aclNameIDs[aclStatus.name])

		// Create any missing per-ACL-per-network port groups.
		for _, aclNet := range aclStatus.addACLNets {
			netPortGroupName := OVNACLNetworkPortGroupName(aclNameIDs[aclStatus.name], aclNet.ID)
			l.Debug("Creating ACL OVN network port group", logger.Ctx{"networkACL": aclStatus.name, "portGroup": netPortGroupName})

			// Create OVN network specific port group and link it to switch by adding the router port.
			err := client.PortGroupAdd(projectID, netPortGroupName, portGroupName, OVNIntSwitchName(aclNet.ID), OVNIntSwitchRouterPortName(aclNet.ID))
			if err != nil {
				return nil, fmt.Errorf("Failed creating port group %q for security ACL %q and network %q setup: %w", portGroupName, aclStatus.name, aclNet.Name, err)
			}

			revert.Add(func() { _ = client.PortGroupDelete(netPortGroupName) })
		}

		// If aclInfo has been loaded, then we should use it to apply ACL rules to the existing port group
		// (and any per-ACL-per-network port groups needed).
		if aclStatus.aclInfo != nil {
			l.Debug("Applying ACL rules to OVN port group", logger.Ctx{"networkACL": aclStatus.name, "portGroup": portGroupName})

			err := ovnApplyToPortGroup(l, client, aclStatus.aclInfo, portGroupName, aclNameIDs, aclNets, peerTargetNetIDs, legacyEgress)
			if err != nil {
				return nil, fmt.Errorf("Failed applying ACL rules to port group %q for security ACL %q setup: %w", portGroupName, aclStatus.name, err)
			}
		}
	}

	cleanup := revert.Clone().Fail
	revert.Success()
	return cleanup, nil
}

// OVNValidateACLPeers returns an error if any of the ACLs has a rule for a peer of a network other than the one specified.
func OVNValidateACLPeers(ctx context.Context, s *state.State, projectName string, networkName string, aclNames ...string) error {
	return s.DB.Cluster.Transaction(ctx, func(ctx context.Context, tx *db.ClusterTx) error {
		for _, aclName := range aclNames {
			_, aclInfo, err := tx.GetNetworkACL(ctx, projectName, aclName)
			if err != nil {
				return fmt.Errorf("Failed loading ACL %q: %w", aclName, err)
			}

			if ovnRulesNeedOtherNetworkPeer(networkName, append(aclInfo.Ingress, aclInfo.Egress...)...) {
				return fmt.Errorf("ACL %q requiring a peer of another network cannot be applied to network %q", aclName, networkName)
			}
		}

		return nil
	})
}

// ovnRulesNeedOtherNetworkPeer returns whether any enabled rule has a peer of another network as a subject.
func ovnRulesNeedOtherNetworkPeer(networkName string, rules ...api.NetworkACLRule) bool {
	for _, rule := range rules {
		if rule.State == "disabled" {
			continue
		}

		subjects := shared.SplitNTrimSpace(rule.Source, ",", -1, true)
		subjects = append(subjects, shared.SplitNTrimSpace(rule.Destination, ",", -1, true)...)

		for _, subject := range subjects {
			// Only peer subjects (@<network>/<peer>) are tied to a network.
			after, ok := strings.CutPrefix(subject, "@")
			if !ok {
				continue
			}

			peerNetworkName, _, ok := strings.Cut(after, "/")
			if ok && peerNetworkName != networkName {
				return true
			}
		}
	}

	return false
}

// ovnAddReferencedACLs adds to the referencedACLNames any ACLs referenced by the rules in the supplied ACL.
func ovnAddReferencedACLs(info *api.NetworkACL, referencedACLNames map[string]struct{}) {
	addACLNamesFrom := func(ruleSubjects []string) {
		for _, subject := range ruleSubjects {
			_, found := referencedACLNames[subject]
			if found {
				continue // Skip subjects already seen.
			}

			if strings.HasPrefix(subject, "@") || slices.Contains(append(ruleSubjectInternalAliases, ruleSubjectExternalAliases...), subject) {
				continue // Skip special reserved subjects and network peers that are not ACL names.
			}

			if net.ParseIP(subject) != nil || validate.IsNetworkAddressCIDR(subject) == nil || validate.IsNetworkRange(subject) == nil {
				continue // Skip if the subject is an IP, IP CIDR, or IP range.
			}

			// Anything else must be a referenced ACL name.
			// Record newly seen referenced ACL into authoritative list.
			referencedACLNames[subject] = struct{}{}
		}
	}

	for _, rule := range info.Ingress {
		addACLNamesFrom(shared.SplitNTrimSpace(rule.Source, ",", -1, true))
	}

	for _, rule := range info.Egress {
		addACLNamesFrom(shared.SplitNTrimSpace(rule.Destination, ",", -1, true))
	}
}

// ovnAddReferencedEgressDstACLs adds to referencedACLNames any ACLs referenced as destinations of enabled egress rules.
func ovnAddReferencedEgressDstACLs(info *api.NetworkACL, referencedACLNames map[string]struct{}) {
	for _, rule := range info.Egress {
		if rule.State == "disabled" {
			continue
		}

		for _, subject := range shared.SplitNTrimSpace(rule.Destination, ",", -1, true) {
			_, found := referencedACLNames[subject]
			if found {
				continue
			}

			if strings.HasPrefix(subject, "@") || slices.Contains(append(ruleSubjectInternalAliases, ruleSubjectExternalAliases...), subject) {
				continue
			}

			if net.ParseIP(subject) != nil || validate.IsNetworkAddressCIDR(subject) == nil || validate.IsNetworkRange(subject) == nil {
				continue
			}

			referencedACLNames[subject] = struct{}{}
		}
	}
}

// ovnApplyToPortGroup applies the rules in the specified ACL to the specified port group.
// If legacyEgress is true, the pre-split to-lport egress rules are kept next to the from-lport ones.
func ovnApplyToPortGroup(l logger.Logger, client *openvswitch.OVN, aclInfo *api.NetworkACL, portGroupName openvswitch.OVNPortGroup, aclNameIDs map[string]int64, aclNets map[string]NetworkACLUsage, peerTargetNetIDs map[db.NetworkPeer]int64, legacyEgress bool) error {
	// Create slice for port group rules that has the capacity for ingress and egress rules, plus default rules.
	portGroupRules := make([]openvswitch.OVNACLRule, 0, len(aclInfo.Ingress)+len(aclInfo.Egress)+4)
	networkRules := make([]openvswitch.OVNACLRule, 0)
	networkPeersNeeded := make([]db.NetworkPeer, 0)

	// convertACLRules converts the ACL rules to OVN ACL rules.
	convertACLRules := func(direction string, legacy bool, rules ...api.NetworkACLRule) error {
		for ruleIndex, rule := range rules {
			if rule.State == "disabled" {
				continue
			}

			ovnACLRule, networkSpecific, networkPeers, err := ovnRuleCriteriaToOVNACLRule(direction, &rule, portGroupName, aclNameIDs, peerTargetNetIDs, legacy)
			if err != nil {
				return err
			}

			// Do not log twice when the legacy egress rules are kept.
			if rule.State == "logged" && !legacy {
				ovnACLRule.Log = true
				ovnACLRule.LogName = fmt.Sprintf("%s-%s-%d", portGroupName, direction, ruleIndex)
			}

			if networkSpecific {
				networkRules = append(networkRules, ovnACLRule)
			} else {
				portGroupRules = append(portGroupRules, ovnACLRule)
			}

			networkPeersNeeded = append(networkPeersNeeded, networkPeers...)
		}

		return nil
	}

	err := convertACLRules("ingress", false, aclInfo.Ingress...)
	if err != nil {
		return fmt.Errorf("Failed converting ACL %q ingress rules for port group %q: %w", aclInfo.Name, portGroupName, err)
	}

	err = convertACLRules("egress", false, aclInfo.Egress...)
	if err != nil {
		return fmt.Errorf("Failed converting ACL %q egress rules for port group %q: %w", aclInfo.Name, portGroupName, err)
	}

	// Keep the legacy egress rules for NICs that still have a to-lport egress default rule.
	if legacyEgress {
		err = convertACLRules("egress", true, aclInfo.Egress...)
		if err != nil {
			return fmt.Errorf("Failed converting ACL %q legacy egress rules for port group %q: %w", aclInfo.Name, portGroupName, err)
		}
	}

	portGroupRules = addPortGroupFromLportAllow(portGroupName, portGroupRules)
	portGroupRules = addPortGroupDefaultAction(portGroupName, portGroupRules, legacyEgress)

	// Check ACL is only being applied to networks that have the required peers.
	for _, aclNet := range aclNets {
		for _, peer := range networkPeersNeeded {
			if peer.NetworkName != aclNet.Name {
				return fmt.Errorf(`ACL requiring peer "%s/%s" cannot be applied to network %q`, peer.NetworkName, peer.PeerName, aclNet.Name)
			}
		}
	}

	// Clear all existing ACL rules from port group then add the new rules to the port group.
	err = client.PortGroupSetACLRules(portGroupName, nil, portGroupRules...)
	if err != nil {
		return fmt.Errorf("Failed applying ACL %q rules to port group %q: %w", aclInfo.Name, portGroupName, err)
	}

	// Now apply the network specific rules to all networks requested (even if networkRules is empty).
	for _, aclNet := range aclNets {
		netPortGroupName := OVNACLNetworkPortGroupName(aclNameIDs[aclInfo.Name], aclNet.ID)
		l.Debug("Applying network specific ACL rules to network OVN port group", logger.Ctx{"networkACL": aclInfo.Name, "network": aclNet.Name, "portGroup": netPortGroupName})

		// Setup per-network dynamic replacements for @internal/@external subject selectors.
		matchReplace := ovnNetworkACLMatchReplace(aclNet.ID)

		err = client.PortGroupSetACLRules(netPortGroupName, matchReplace, networkRules...)
		if err != nil {
			return fmt.Errorf("Failed applying ACL %q rules to port group %q for network %q: %w", aclInfo.Name, netPortGroupName, aclNet.Name, err)
		}
	}

	return nil
}

const (
	ovnRuleSubjectInternalDstPlaceholder = "$lxd_internal_dst"
	ovnRuleSubjectExternalDstPlaceholder = "$lxd_external_dst"
	ovnRuleSubjectNetSuffixPlaceholder   = "_$lxd_net_suffix"
	ovnRuleSubjectIntPGIP4Placeholder    = "$lxd_int_pg_ip4"
	ovnRuleSubjectIntPGIP6Placeholder    = "$lxd_int_pg_ip6"
)

// ovnNetworkACLMatchReplace returns per-network dynamic match replacements for @internal/@external and ACL selectors.
func ovnNetworkACLMatchReplace(networkID int64) map[string]string {
	intPortGroup := OVNIntSwitchPortGroupName(networkID)
	addrSetPrefix := OVNIntSwitchPortGroupAddressSetPrefix(networkID)

	return map[string]string{
		"@" + ruleSubjectInternal: fmt.Sprintf("@%s", intPortGroup),
		"@" + ruleSubjectExternal: fmt.Sprintf(`"%s"`, OVNIntSwitchRouterPortName(networkID)),
		// Use the internal switch port-group address sets so @internal matches instance NICs without matching the internal router gateway IP.
		ovnRuleSubjectInternalDstPlaceholder: fmt.Sprintf("(ip4.dst == $%s_ip4 || ip6.dst == $%s_ip6)", intPortGroup, intPortGroup),
		// Exclude multicast, IPv4 limited broadcast, and IPv6 link-local so @external only matches routable external unicast destinations.
		ovnRuleSubjectExternalDstPlaceholder: fmt.Sprintf("((ip4 && !ip4.mcast && ip4.dst != 255.255.255.255 && ip4.dst != $%s_ip4) || (ip6 && !ip6.mcast && ip6.dst != fe80::/10 && ip6.dst != $%s_ip6))", addrSetPrefix, addrSetPrefix),
		ovnRuleSubjectNetSuffixPlaceholder:   fmt.Sprintf("_net%d", networkID),
		ovnRuleSubjectIntPGIP4Placeholder:    fmt.Sprintf("$%s_ip4", intPortGroup),
		ovnRuleSubjectIntPGIP6Placeholder:    fmt.Sprintf("$%s_ip6", intPortGroup),
	}
}

// ovnRuleCriteriaToOVNACLRule converts a LXD ACL rule into an OVNACLRule for an OVN port group or network.
// Returns a bool indicating if any of the rule subjects are network specific.
// Egress rules are from-lport rules matching on the sending port and ingress rules to-lport ones on the receiving port.
// If legacy is true, egress rules are converted to the pre-split to-lport rules.
func ovnRuleCriteriaToOVNACLRule(direction string, rule *api.NetworkACLRule, portGroupName openvswitch.OVNPortGroup, aclNameIDs map[string]int64, peerTargetNetIDs map[db.NetworkPeer]int64, legacy bool) (openvswitch.OVNACLRule, bool, []db.NetworkPeer, error) {
	networkSpecific := false
	networkPeersNeeded := make([]db.NetworkPeer, 0)
	portGroupRule := openvswitch.OVNACLRule{
		Direction: "to-lport", // Use this by default so that outport is available to Match.
	}

	// Populate Action and Priority based on rule's Action.
	switch rule.Action {
	case "allow":
		portGroupRule.Action = "allow-related" // TODO add stateless support.
		portGroupRule.Priority = ovnACLPriorityPortGroupAllow
	case "reject":
		portGroupRule.Action = "reject"
		portGroupRule.Priority = ovnACLPriorityPortGroupReject
	case "drop":
		portGroupRule.Action = "drop"
		portGroupRule.Priority = ovnACLPriorityPortGroupDrop
	}

	var matchParts []string

	// Add directional port filter so we only apply this rule to the ports in the port group.
	switch direction {
	case "ingress":
		matchParts = []string{fmt.Sprintf("outport == @%s", portGroupName)} // Traffic going to Instance.
	case "egress":
		if !legacy {
			// Port groups expand to locally bound ports, which is where from-lport rules are evaluated.
			portGroupRule.Direction = "from-lport"
		}

		matchParts = []string{fmt.Sprintf("inport == @%s", portGroupName)} // Traffic leaving Instance.
	default:
		matchParts = []string{fmt.Sprintf("inport == @%s || outport == @%s", portGroupName, portGroupName)}
	}

	fromLport := portGroupRule.Direction == "from-lport"

	// Add subject filters.
	if rule.Source != "" {
		match, netSpecificMatch, networkPeers, err := ovnRuleSubjectToOVNACLMatch("src", fromLport, aclNameIDs, peerTargetNetIDs, shared.SplitNTrimSpace(rule.Source, ",", -1, false)...)
		if err != nil {
			return openvswitch.OVNACLRule{}, false, nil, err
		}

		if netSpecificMatch {
			networkSpecific = true
		}

		matchParts = append(matchParts, match)
		networkPeersNeeded = append(networkPeersNeeded, networkPeers...)
	}

	if rule.Destination != "" {
		match, netSpecificMatch, networkPeers, err := ovnRuleSubjectToOVNACLMatch("dst", fromLport, aclNameIDs, peerTargetNetIDs, shared.SplitNTrimSpace(rule.Destination, ",", -1, false)...)
		if err != nil {
			return openvswitch.OVNACLRule{}, false, nil, err
		}

		if netSpecificMatch {
			networkSpecific = true
		}

		matchParts = append(matchParts, match)
		networkPeersNeeded = append(networkPeersNeeded, networkPeers...)
	}

	// Add protocol filters.
	if slices.Contains([]string{"tcp", "udp"}, rule.Protocol) {
		matchParts = append(matchParts, rule.Protocol)

		if rule.SourcePort != "" {
			matchParts = append(matchParts, ovnRulePortToOVNACLMatch(rule.Protocol, "src", shared.SplitNTrimSpace(rule.SourcePort, ",", -1, false)...))
		}

		if rule.DestinationPort != "" {
			matchParts = append(matchParts, ovnRulePortToOVNACLMatch(rule.Protocol, "dst", shared.SplitNTrimSpace(rule.DestinationPort, ",", -1, false)...))
		}
	} else if slices.Contains([]string{"icmp4", "icmp6"}, rule.Protocol) {
		matchParts = append(matchParts, rule.Protocol)

		if rule.ICMPType != "" {
			matchParts = append(matchParts, fmt.Sprintf("%s.type == %s", rule.Protocol, rule.ICMPType))
		}

		if rule.ICMPCode != "" {
			matchParts = append(matchParts, fmt.Sprintf("%s.code == %s", rule.Protocol, rule.ICMPCode))
		}
	}

	// Populate the Match field with the generated match parts.
	portGroupRule.Match = fmt.Sprintf("(%s)", strings.Join(matchParts, ") && ("))

	return portGroupRule, networkSpecific, networkPeersNeeded, nil
}

// ovnRulePortToOVNACLMatch converts protocol (tcp/udp), direction (src/dst) and port criteria list into an OVN
// match statement.
func ovnRulePortToOVNACLMatch(protocol string, direction string, portCriteria ...string) string {
	fieldParts := make([]string, 0, len(portCriteria))

	for _, portCriterion := range portCriteria {
		firstPort, lastPort, found := strings.Cut(portCriterion, "-")
		if found {
			fieldParts = append(fieldParts, fmt.Sprintf("(%s.%s >= %s && %s.%s <= %s)", protocol, direction, firstPort, protocol, direction, lastPort))
		} else {
			fieldParts = append(fieldParts, fmt.Sprintf("%s.%s == %s", protocol, direction, firstPort))
		}
	}

	return strings.Join(fieldParts, " || ")
}

// ovnRuleSubjectToOVNACLMatch converts direction (src/dst) and subject criteria list into an OVN match statement.
// If fromLport is true and direction is "dst", port-based selectors are emitted as address-set matches because
// outport is not populated during OVN's from-lport ACL stage.
// Returns a bool indicating if any of the subjects are network specific.
func ovnRuleSubjectToOVNACLMatch(direction string, fromLport bool, aclNameIDs map[string]int64, peerTargetNetIDs map[db.NetworkPeer]int64, subjectCriteria ...string) (string, bool, []db.NetworkPeer, error) {
	fieldParts := make([]string, 0, len(subjectCriteria))
	networkSpecific := false
	networkPeersNeeded := make([]db.NetworkPeer, 0)

	// For each criterion check if value looks like an IP range or IP CIDR, and if not use it as an ACL name.
	for _, subjectCriterion := range subjectCriteria {
		if validate.IsNetworkRange(subjectCriterion) == nil {
			criterionParts := strings.SplitN(subjectCriterion, "-", 2)
			if len(criterionParts) <= 1 {
				return "", false, nil, fmt.Errorf("Invalid IP range %q", subjectCriterion)
			}

			// Use the parsed addresses as OVN refuses IPv4-mapped ones in an ip4 match.
			start := net.ParseIP(criterionParts[0])
			end := net.ParseIP(criterionParts[1])
			if start != nil && end != nil {
				protocol := "ip4"
				if start.To4() == nil {
					protocol = "ip6"
				}

				fieldParts = append(fieldParts, fmt.Sprintf("(%s.%s >= %s && %s.%s <= %s)", protocol, direction, start.String(), protocol, direction, end.String()))
			}
		} else {
			// Try parsing subject as single IP or CIDR.
			// Use the parsed value as OVN refuses CIDRs with host bits set and IPv4-mapped addresses.
			var subject string

			ip := net.ParseIP(subjectCriterion)
			if ip != nil {
				subject = ip.String()
			} else {
				_, ipNet, err := net.ParseCIDR(subjectCriterion)
				if err == nil {
					ip = ipNet.IP
					subject = ipNet.String()
				}
			}

			if ip != nil {
				protocol := "ip4"
				if ip.To4() == nil {
					protocol = "ip6"
				}

				fieldParts = append(fieldParts, fmt.Sprintf("%s.%s == %s", protocol, direction, subject))
			} else {
				// If not valid IP subnet, check if subject is ACL name or network peer name.
				var subjectPortSelector openvswitch.OVNPortGroup
				if slices.Contains(ruleSubjectInternalAliases, subjectCriterion) {
					networkSpecific = true
					if fromLport && direction == "dst" {
						fieldParts = append(fieldParts, ovnRuleSubjectInternalDstPlaceholder)
						continue
					}

					// Use pseudo port group name for special reserved port selector types.
					// These will be expanded later for each network specific rule.
					// Convert deprecated #internal to non-deprecated @internal if needed.
					subjectPortSelector = openvswitch.OVNPortGroup(ruleSubjectInternal)
				} else if slices.Contains(ruleSubjectExternalAliases, subjectCriterion) {
					networkSpecific = true
					if fromLport && direction == "dst" {
						fieldParts = append(fieldParts, ovnRuleSubjectExternalDstPlaceholder)
						continue
					}

					// Use pseudo port group name for special reserved port selector types.
					// These will be expanded later for each network specific rule.
					// Convert deprecated #external to non-deprecated @external if needed.
					subjectPortSelector = openvswitch.OVNPortGroup(ruleSubjectExternal)
				} else if strings.HasPrefix(subjectCriterion, "@") {
					// Subject is a network peer name. Convert to address set criteria.
					peerParts := strings.SplitN(strings.TrimPrefix(subjectCriterion, "@"), "/", 2)
					if len(peerParts) != 2 {
						return "", false, nil, fmt.Errorf("Cannot parse subject as peer %q", subjectCriterion)
					}

					peer := db.NetworkPeer{
						NetworkName: peerParts[0],
						PeerName:    peerParts[1],
					}

					networkID, found := peerTargetNetIDs[peer]
					if !found {
						return "", false, nil, fmt.Errorf("Cannot find network ID for peer %q", subjectCriterion)
					}

					addrSetPrefix := OVNIntSwitchPortGroupAddressSetPrefix(networkID)

					fieldParts = append(fieldParts, fmt.Sprintf("ip6.%s == $%s_ip6 || ip4.%s == $%s_ip4", direction, addrSetPrefix, direction, addrSetPrefix))
					networkPeersNeeded = append(networkPeersNeeded, peer)

					continue // Not a port based selector.
				} else {
					// Assume the bare name is an ACL name and convert to port group.
					aclID, found := aclNameIDs[subjectCriterion]
					if !found {
						return "", false, nil, fmt.Errorf("Cannot find security ACL ID for %q", subjectCriterion)
					}

					subjectPortSelector = OVNACLPortGroupName(aclID)
					if fromLport && direction == "dst" {
						// Scope ACL-name egress destinations to the per-network ACL port group and intersect with
						// the network's internal switch port group to exclude the router gateway IP and isolate
						// overlapping subnets on other OVN networks.
						networkSpecific = true
						fieldParts = append(fieldParts, fmt.Sprintf("((ip4.dst == $%s%s_ip4 && ip4.dst == %s) || (ip6.dst == $%s%s_ip6 && ip6.dst == %s))", subjectPortSelector, ovnRuleSubjectNetSuffixPlaceholder, ovnRuleSubjectIntPGIP4Placeholder, subjectPortSelector, ovnRuleSubjectNetSuffixPlaceholder, ovnRuleSubjectIntPGIP6Placeholder))
						continue
					}
				}

				portType := "inport"
				if direction == "dst" {
					portType = "outport"
				}

				fieldParts = append(fieldParts, fmt.Sprintf("%s == @%s", portType, subjectPortSelector))
			}
		}
	}

	return strings.Join(fieldParts, " || "), networkSpecific, networkPeersNeeded, nil
}

// ovnBaselineRouterSolicitationMatch returns the match for IPv6 router solicitations to the router.
func ovnBaselineRouterSolicitationMatch(routerPortName openvswitch.OVNSwitchPort) string {
	return fmt.Sprintf(`outport == "%s" && ip6.dst == ff02::2 && nd_rs`, routerPortName)
}

// ovnBaselineDHCPMatch returns the match for broadcast and multicast DHCP requests to the router.
func ovnBaselineDHCPMatch(routerPortName openvswitch.OVNSwitchPort) string {
	return fmt.Sprintf(`outport == "%s" && ((ip4.dst == 255.255.255.255 && udp.dst == 67) || (ip6.dst == ff02::1:2 && udp.dst == 547))`, routerPortName)
}

// ovnBaselineRouterDHCPRule returns the rule allowing unicast DHCP to an internal router IP.
func ovnBaselineRouterDHCPRule(routerPortName openvswitch.OVNSwitchPort, routerIP net.IP) openvswitch.OVNACLRule {
	ipVersion := 4
	dhcpPort := 67
	if routerIP.To4() == nil {
		ipVersion = 6
		dhcpPort = 547
	}

	return openvswitch.OVNACLRule{
		Direction: "to-lport",
		Action:    "allow",
		Priority:  ovnACLPrioritySwitchAllow,
		Match:     fmt.Sprintf(`outport == "%s" && ip%d.dst == %s && udp.dst == %d`, routerPortName, ipVersion, routerIP, dhcpPort),
	}
}

// ovnBaselineEgressRules returns the from-lport counterparts of the baseline rules for traffic sent by the NICs.
func ovnBaselineEgressRules(routerPortName openvswitch.OVNSwitchPort, rules []openvswitch.OVNACLRule) []openvswitch.OVNACLRule {
	egressRules := make([]openvswitch.OVNACLRule, 0, len(rules))

	for _, rule := range rules {
		// Skip the rules for traffic coming from the router.
		if rule.Direction != "to-lport" || strings.HasPrefix(rule.Match, "inport == ") {
			continue
		}

		// The outport is not known yet when the from-lport rules are evaluated.
		rule.Direction = "from-lport"
		rule.Match = strings.TrimPrefix(rule.Match, fmt.Sprintf(`outport == "%s" && `, routerPortName))
		egressRules = append(egressRules, rule)
	}

	return egressRules
}

// OVNUpgradeNetworkBaselineRules narrows the DHCP and router solicitation baseline rules of an existing switch.
// It also adds the from-lport baseline rules if missing.
func OVNUpgradeNetworkBaselineRules(client *openvswitch.OVN, switchName openvswitch.OVNSwitch, routerPortName openvswitch.OVNSwitchPort, intRouterIPs []net.IP) error {
	rules, err := client.LogicalSwitchACLRules(switchName)
	if err != nil {
		return err
	}

	// The from-lport rules are derived from the to-lport ones.
	existingRules := len(rules)
	rules = slices.DeleteFunc(rules, func(rule openvswitch.OVNACLRule) bool { return rule.Direction != "to-lport" })

	oldRouterSolicitationMatch := fmt.Sprintf(`outport == "%s" && nd_rs`, routerPortName)
	oldDHCPMatch := fmt.Sprintf(`outport == "%s" && ((ip4 && udp.dst == 67) || (ip6 && udp.dst == 547))`, routerPortName)

	changed := false
	for i, rule := range rules {
		switch rule.Match {
		case oldRouterSolicitationMatch:
			rules[i].Match = ovnBaselineRouterSolicitationMatch(routerPortName)
			changed = true
		case oldDHCPMatch:
			rules[i].Match = ovnBaselineDHCPMatch(routerPortName)
			changed = true

			for _, intRouterIP := range intRouterIPs {
				rules = append(rules, ovnBaselineRouterDHCPRule(routerPortName, intRouterIP))
			}
		}
	}

	rules = append(rules, ovnBaselineEgressRules(routerPortName, rules)...)

	if !changed && len(rules) == existingRules {
		return nil
	}

	err = client.LogicalSwitchSetACLRules(switchName, rules...)
	if err != nil {
		return fmt.Errorf("Failed applying baseline ACL rules to logical switch %q: %w", switchName, err)
	}

	return nil
}

// OVNApplyNetworkBaselineRules applies preset baseline logical switch rules to a allow access to network services.
func OVNApplyNetworkBaselineRules(client *openvswitch.OVN, switchName openvswitch.OVNSwitch, routerPortName openvswitch.OVNSwitchPort, intRouterIPs []*net.IPNet, dnsIPs []net.IP) error {
	rules := []openvswitch.OVNACLRule{
		{
			Direction: "to-lport",
			Action:    "allow",
			Priority:  ovnACLPrioritySwitchAllow,
			Match:     "(arp || nd)", // Neighbour discovery.
		},
		{
			Direction: "to-lport",
			Action:    "allow",
			Priority:  ovnACLPrioritySwitchAllow,
			Match:     fmt.Sprintf(`inport == "%s" && nd_ra`, routerPortName), // IPv6 router adverts from router.
		},
		{
			Direction: "to-lport",
			Action:    "allow",
			Priority:  ovnACLPrioritySwitchAllow,
			Match:     ovnBaselineRouterSolicitationMatch(routerPortName), // IPv6 router solicitation to router.
		},
		{
			Direction: "to-lport",
			Action:    "allow",
			Priority:  ovnACLPrioritySwitchAllow,
			Match:     "icmp6 && icmp6.type == 143 && ip.ttl == 1 && ip6.dst == ff02::16", // IPv6 ICMP Multicast Listener Discovery reports.
		},
		{
			Direction: "to-lport",
			Action:    "allow",
			Priority:  ovnACLPrioritySwitchAllow,
			Match:     "igmp && ip.ttl == 1 && ip4.mcast", // IPv4 IGMP.
		},
		{
			Direction: "to-lport",
			Action:    "allow",
			Priority:  ovnACLPrioritySwitchAllow,
			Match:     ovnBaselineDHCPMatch(routerPortName), // DHCP broadcast/multicast to router.
		},
		// These 3 rules allow packets sent by the ACL when matching a reject rule. It is very important
		// that they are allowed when no stateful rules are in use, otherwise a bug in OVN causes it to
		// enter an infinite loop rejecting its own generated reject packets, causing more to be generated,
		// and OVN will use 100% CPU.
		{
			Direction: "to-lport",
			Action:    "allow",
			Priority:  ovnACLPrioritySwitchAllow,
			Match:     "icmp6 && icmp6.type == {1,2,3,4} && ip.ttl == 255", // IPv6 ICMP error messages for ACL reject.
		},
		{
			Direction: "to-lport",
			Action:    "allow",
			Priority:  ovnACLPrioritySwitchAllow,
			Match:     "icmp4 && icmp4.type == {3,11,12} && ip.ttl == 255", // IPv4 ICMP error messages for ACL reject.
		},
		{
			Direction: "to-lport",
			Action:    "allow",
			Priority:  ovnACLPrioritySwitchAllow,
			Match:     fmt.Sprintf("tcp && tcp.flags == %#.03x", openvswitch.TCPRST|openvswitch.TCPACK), // TCP RST|ACK messages for ACL reject.
		},
	}

	// Add rules to allow ping to/from and unicast DHCP to internal router IPs.
	for _, intRouterIP := range intRouterIPs {
		ipVersion := 4
		icmpPingType := 8
		icmpPingReplyType := 0
		if intRouterIP.IP.To4() == nil {
			ipVersion = 6
			icmpPingType = 128
			icmpPingReplyType = 129
		}

		rules = append(rules,
			openvswitch.OVNACLRule{
				Direction: "to-lport",
				Action:    "allow",
				Priority:  ovnACLPrioritySwitchAllow,
				Match:     fmt.Sprintf(`outport == "%s" && icmp%d.type == %d && ip%d.dst == %s`, routerPortName, ipVersion, icmpPingType, ipVersion, intRouterIP.IP),
			},
			openvswitch.OVNACLRule{
				Direction: "to-lport",
				Action:    "allow",
				Priority:  ovnACLPrioritySwitchAllow,
				Match:     fmt.Sprintf(`inport == "%s" && icmp%d.type == %d && ip%d.src == %s`, routerPortName, ipVersion, icmpPingReplyType, ipVersion, intRouterIP.IP),
			},
			ovnBaselineRouterDHCPRule(routerPortName, intRouterIP.IP),
		)
	}

	// Add rules to allow DNS to DNS IPs.
	for _, dnsIP := range dnsIPs {
		ipVersion := 4
		if dnsIP.To4() == nil {
			ipVersion = 6
		}

		rules = append(rules,
			openvswitch.OVNACLRule{
				Direction: "to-lport",
				Action:    "allow",
				Priority:  ovnACLPrioritySwitchAllow,
				Match:     fmt.Sprintf(`outport == "%s" && ip%d.dst == %s && (udp.dst == 53 || tcp.dst == 53)`, routerPortName, ipVersion, dnsIP),
			},
		)
	}

	// Traffic sent by the NICs also has to get past their egress rules.
	rules = append(rules, ovnBaselineEgressRules(routerPortName, rules)...)

	err := client.LogicalSwitchSetACLRules(switchName, rules...)
	if err != nil {
		return fmt.Errorf("Failed applying baseline ACL rules to logical switch %q: %w", switchName, err)
	}

	return nil
}

// OVNPortGroupDeleteIfUnused deletes unused port groups. Accepts optional ignoreUsageType and ignoreUsageNicName
// arguments, allowing the used by logic to ignore an instance/profile NIC or network (useful if config not
// applied to database yet). Also accepts optional list of ACLs to explicitly consider in use by OVN.
// The combination of ignoring the specifified usage type and explicit keep ACLs allows the caller to ensure that
// the desired ACLs are considered unused by the usage type even if the referring config has not yet been removed
// from the database.
func OVNPortGroupDeleteIfUnused(ctx context.Context, s *state.State, l logger.Logger, client *openvswitch.OVN, aclProjectName string, ignoreUsageType any, ignoreUsageNicName string, keepACLs ...string) error {
	var aclNameIDs map[string]int64
	var aclNames []string
	var projectID int64

	err := s.DB.Cluster.Transaction(ctx, func(ctx context.Context, tx *db.ClusterTx) error {
		var err error

		// Get map of ACL names to DB IDs (used for generating OVN port group names).
		aclNameIDs, err = tx.GetNetworkACLIDsByNames(ctx, aclProjectName)
		if err != nil {
			return fmt.Errorf("Failed getting network ACL IDs for security ACL port group removal: %w", err)
		}

		// Convert aclNameIDs to aclNames slice for use with UsedBy.
		aclNames = make([]string, 0, len(aclNameIDs))
		for aclName := range aclNameIDs {
			aclNames = append(aclNames, aclName)
		}

		// Get project ID.
		projectID, err = cluster.GetProjectID(ctx, tx.Tx(), aclProjectName)
		if err != nil {
			return fmt.Errorf("Failed getting project ID for project %q: %w", aclProjectName, err)
		}

		return nil
	})
	if err != nil {
		return err
	}

	// Get list of OVN port groups associated to this project.
	portGroups, err := client.PortGroupListByProject(projectID)
	if err != nil {
		return fmt.Errorf("Failed getting port groups for project %q: %w", aclProjectName, err)
	}

	// hasKeeperPrefix indicates if the port group provided belongs to one of the keepACLs.
	// This will include ACL network port groups too.
	hasKeeperPrefix := func(portGroup openvswitch.OVNPortGroup) bool {
		for _, keepACLName := range keepACLs {
			if OVNACLPortGroupMatchesID(portGroup, aclNameIDs[keepACLName]) {
				return true
			}
		}

		return false
	}

	// Filter project port group list by ACL related ones, and store them in a map keyed by port group name.
	// This contains the initial candidates for removal. But any found to be in use will be removed from list.
	removeACLPortGroups := make(map[openvswitch.OVNPortGroup]struct{}, 0)
	for _, portGroup := range portGroups {
		// If port group is related to a LXD ACL and is not related to one of keepACLs, then add it as a
		// candidate for removal.
		if strings.HasPrefix(string(portGroup), ovnACLPortGroupPrefix) && !hasKeeperPrefix(portGroup) {
			removeACLPortGroups[portGroup] = struct{}{}
		}
	}

	// Add keepACLs to ovnUsedACLs to indicate they are explicitly in use by OVN. This is important because it
	// also ensures that indirectly referred ACLs in the rulesets of these ACLs will also be kept even if not
	// found to be in use in the database yet.
	ovnUsedACLs := make(map[string]struct{}, len(keepACLs))
	for _, keepACLName := range keepACLs {
		ovnUsedACLs[keepACLName] = struct{}{}
	}

	// Track which OVN network IDs each ACL is used on so referenced per-network ACL port groups are retained.
	ovnUsedACLNets := make(map[string]map[int64]struct{})
	recordOVNUsedACLNet := func(aclName string, netID int64) {
		if ovnUsedACLNets[aclName] == nil {
			ovnUsedACLNets[aclName] = make(map[int64]struct{})
		}

		ovnUsedACLNets[aclName][netID] = struct{}{}
	}

	// Map to record ACLs being referenced by other ACLs. Need to check later if they are in use with OVN ACLs.
	aclUsedACLS := make(map[string][]string, 0)

	// Find alls ACLs that are either directly referred to by OVN entities (networks, instance/profile NICs)
	// or indirectly by being referred to by a ruleset of another ACL that is itself in use by OVN entities.
	// For the indirectly referred to ACLs, store a list of the ACLs that are referring to it.
	err = UsedBy(ctx, s, aclProjectName, func(ctx context.Context, tx *db.ClusterTx, matchedACLNames []string, usageType any, nicName string, nicConfig map[string]string) error {
		switch u := usageType.(type) {
		case db.InstanceArgs:
			ignoreInst, isIgnoreInst := ignoreUsageType.(instance.Instance)

			if isIgnoreInst && ignoreUsageNicName == "" {
				return errors.New("ignoreUsageNicName should be specified when providing an instance in ignoreUsageType")
			}

			// If an ignore instance was provided, then skip the device that the ACLs were just removed
			// from. In case DB record is not updated until the update process has completed otherwise
			// we would still consider it using the ACL.
			if isIgnoreInst && ignoreInst.Name() == u.Name && ignoreInst.Project().Name == u.Project && ignoreUsageNicName == nicName {
				return nil
			}

			netID, network, _, err := tx.GetNetworkInAnyState(ctx, aclProjectName, nicConfig["network"])
			if err != nil {
				return fmt.Errorf("Failed to load network %q: %w", nicConfig["network"], err)
			}

			if network.Type == "ovn" {
				for _, matchedACLName := range matchedACLNames {
					ovnUsedACLs[matchedACLName] = struct{}{} // Record as in use by OVN entity.
					recordOVNUsedACLNet(matchedACLName, netID)

					// Delete entries (if exist) for ACL and per-ACL-per-network port groups.
					delete(removeACLPortGroups, OVNACLPortGroupName(aclNameIDs[matchedACLName]))
					delete(removeACLPortGroups, OVNACLNetworkPortGroupName(aclNameIDs[matchedACLName], netID))
				}
			}
		case *api.Network:
			ignoreNet, isIgnoreNet := ignoreUsageType.(*api.Network)

			if isIgnoreNet && ignoreUsageNicName != "" {
				return errors.New("ignoreUsageNicName should be empty when providing a network in ignoreUsageType")
			}

			// If an ignore network was provided, then skip the network that the ACLs were just removed
			// from. In case DB record is not updated until the update process has completed otherwise
			// we would still consider it using the ACL.
			if isIgnoreNet && ignoreNet.Name == u.Name {
				return nil
			}

			if u.Type == "ovn" {
				netID, _, _, err := tx.GetNetworkInAnyState(ctx, aclProjectName, u.Name)
				if err != nil {
					return fmt.Errorf("Failed to load network %q: %w", nicConfig["network"], err)
				}

				for _, matchedACLName := range matchedACLNames {
					ovnUsedACLs[matchedACLName] = struct{}{} // Record as in use by OVN entity.
					recordOVNUsedACLNet(matchedACLName, netID)

					// Delete entries (if exist) for ACL and per-ACL-per-network port groups.
					delete(removeACLPortGroups, OVNACLPortGroupName(aclNameIDs[matchedACLName]))
					delete(removeACLPortGroups, OVNACLNetworkPortGroupName(aclNameIDs[matchedACLName], netID))
				}
			}
		case cluster.Profile:
			ignoreProfile, isIgnoreProfile := ignoreUsageType.(cluster.Profile)

			if isIgnoreProfile && ignoreUsageNicName == "" {
				return errors.New("ignoreUsageNicName should be specified when providing a profile in ignoreUsageType")
			}

			// If an ignore profile was provided, then skip the device that the ACLs were just removed
			// from. In case DB record is not updated until the update process has completed otherwise
			// we would still consider it using the ACL.
			if isIgnoreProfile && ignoreProfile.Name == u.Name && ignoreProfile.Project == u.Project && ignoreUsageNicName == nicName {
				return nil
			}

			netID, network, _, err := tx.GetNetworkInAnyState(ctx, aclProjectName, nicConfig["network"])
			if err != nil {
				return fmt.Errorf("Failed to load network %q: %w", nicConfig["network"], err)
			}

			if network.Type == "ovn" {
				for _, matchedACLName := range matchedACLNames {
					ovnUsedACLs[matchedACLName] = struct{}{} // Record as in use by OVN entity.
					recordOVNUsedACLNet(matchedACLName, netID)

					// Delete entries (if exist) for ACL and per-ACL-per-network port groups.
					delete(removeACLPortGroups, OVNACLPortGroupName(aclNameIDs[matchedACLName]))
					delete(removeACLPortGroups, OVNACLNetworkPortGroupName(aclNameIDs[matchedACLName], netID))
				}
			}
		case *api.NetworkACL:
			// Record which ACLs this ACL's ruleset refers to.
			for _, matchedACLName := range matchedACLNames {
				if aclUsedACLS[matchedACLName] == nil {
					aclUsedACLS[matchedACLName] = make([]string, 0, 1)
				}

				if !slices.Contains(aclUsedACLS[matchedACLName], u.Name) {
					// Record as in use by another ACL entity.
					aclUsedACLS[matchedACLName] = append(aclUsedACLS[matchedACLName], u.Name)
				}
			}
		default:
			return fmt.Errorf("Unrecognised usage type %T", u)
		}

		return nil
	}, aclNames...)
	if err != nil && err != db.ErrListStop {
		return fmt.Errorf("Failed getting ACL usage: %w", err)
	}

	// usedByOvn checks if any of the aclNames are in use by an OVN entity (network or instance/profile NIC).
	usedByOvn := func(aclNames ...string) bool {
		for _, aclName := range aclNames {
			_, found := ovnUsedACLs[aclName]
			if found {
				return true
			}
		}

		return false
	}

	// Check each ACL referenced in the rulesets of other ACLs whether any of the ACLs they were referenced
	// from are in use by ACLs that are also being used by OVN. If not then we don't need to keep the
	// referenced port group in OVN.
	for aclName, refACLs := range aclUsedACLS {
		if usedByOvn(refACLs...) {
			// Delete entry (if exists) for ACL port group.
			delete(removeACLPortGroups, OVNACLPortGroupName(aclNameIDs[aclName]))

			for _, refACL := range refACLs {
				for netID := range ovnUsedACLNets[refACL] {
					delete(removeACLPortGroups, OVNACLNetworkPortGroupName(aclNameIDs[aclName], netID))
				}

				if slices.Contains(keepACLs, refACL) && len(ovnUsedACLNets[refACL]) == 0 {
					for portGroup := range removeACLPortGroups {
						if OVNACLPortGroupMatchesID(portGroup, aclNameIDs[aclName]) {
							delete(removeACLPortGroups, portGroup)
						}
					}
				}
			}
		}
	}

	// Now remove any remaining port groups left in removeACLPortGroups.
	removePortGroups := make([]openvswitch.OVNPortGroup, 0, len(removeACLPortGroups))
	for removeACLPortGroup := range removeACLPortGroups {
		removePortGroups = append(removePortGroups, removeACLPortGroup)
		l.Debug("Scheduled deletion of unused ACL OVN port group", logger.Ctx{"portGroup": removeACLPortGroup})
	}

	if len(removePortGroups) > 0 {
		err = client.PortGroupDelete(removePortGroups...)
		if err != nil {
			return fmt.Errorf("Failed to delete unused OVN port groups: %w", err)
		}
	}

	return nil
}

// OVNPortGroupInstanceNICSchedule adds the specified NIC port to the specified port groups in the changeSet.
func OVNPortGroupInstanceNICSchedule(portUUID openvswitch.OVNSwitchPortUUID, changeSet map[openvswitch.OVNPortGroup][]openvswitch.OVNSwitchPortUUID, portGroups ...openvswitch.OVNPortGroup) {
	for _, portGroupName := range portGroups {
		_, found := changeSet[portGroupName]
		if !found {
			changeSet[portGroupName] = []openvswitch.OVNSwitchPortUUID{}
		}

		changeSet[portGroupName] = append(changeSet[portGroupName], portUUID)
	}
}

// ovnInstanceNICLogPrefix shortens a log prefix that would make the NIC default rule names too long for OVN.
func ovnInstanceNICLogPrefix(logPrefix string) string {
	maxLength := ovnACLNameMaxLength - len("-ingress")
	if len(logPrefix) <= maxLength {
		return logPrefix
	}

	// Keep the start of the prefix and replace the rest with a hash of the whole.
	hash := fmt.Sprintf("%x", sha256.Sum256([]byte(logPrefix)))[:8]

	return fmt.Sprintf("%s-%s", logPrefix[:maxLength-len(hash)-1], hash)
}

// OVNApplyInstanceNICDefaultRules applies instance NIC default rules to per-network port group.
func OVNApplyInstanceNICDefaultRules(client *openvswitch.OVN, switchPortGroup openvswitch.OVNPortGroup, logPrefix string, nicPortName openvswitch.OVNSwitchPort, ingressAction string, ingressLogged bool, egressAction string, egressLogged bool) error {
	if !slices.Contains(ValidActions, ingressAction) {
		return fmt.Errorf("Invalid ingress action %q", ingressAction)
	}

	if !slices.Contains(ValidActions, egressAction) {
		return fmt.Errorf("Invalid egress action %q", egressAction)
	}

	// Track the connections allowed by default so that their replies get past the other direction's rules.
	if ingressAction == "allow" {
		ingressAction = "allow-related"
	}

	if egressAction == "allow" {
		egressAction = "allow-related"
	}

	// The prefix holds the device name, which can be too long for an OVN ACL name.
	logPrefix = ovnInstanceNICLogPrefix(logPrefix)

	rules := []openvswitch.OVNACLRule{
		{
			Direction: "from-lport",
			Action:    egressAction,
			Log:       egressLogged,
			LogName:   logPrefix + "-egress", // Max 63 chars.
			Priority:  ovnACLPriorityNICDefaultActionEgress,
			Match:     fmt.Sprintf(`inport == "%s"`, nicPortName), // From NIC.
		},
		{
			Direction: "to-lport",
			Action:    ingressAction,
			Log:       ingressLogged,
			LogName:   logPrefix + "-ingress", // Max 63 chars.
			Priority:  ovnACLPriorityNICDefaultActionIngress,
			Match:     fmt.Sprintf(`outport == "%s"`, nicPortName), // To NIC.
		},
	}

	err := client.PortGroupPortSetACLRules(switchPortGroup, nicPortName, rules...)
	if err != nil {
		return fmt.Errorf("Failed applying instance NIC default ACL rules for port %q: %w", nicPortName, err)
	}

	return nil
}

// ovnUpgradeInstanceNICDefaultRule converts a pre-split instance NIC default rule, returns whether it changed.
func ovnUpgradeInstanceNICDefaultRule(rule *openvswitch.OVNACLRule) bool {
	if rule.Direction != "to-lport" {
		return false
	}

	// The egress default rule used to be a to-lport rule matching on inport.
	if strings.HasPrefix(rule.Match, `inport == "`) {
		rule.Direction = "from-lport"
		rule.Priority = ovnACLPriorityNICDefaultActionEgress
		if rule.Action == "allow" {
			rule.Action = "allow-related"
		}

		return true
	}

	// The ingress default rule did not explicitly track connections.
	if rule.Action == "allow" {
		rule.Action = "allow-related"

		return true
	}

	return false
}

// OVNInstanceNICDefaultRulesNeedUpgrade returns whether a network has to-lport instance NIC egress default rules.
func OVNInstanceNICDefaultRulesNeedUpgrade(client *openvswitch.OVN, networkID int64) (bool, error) {
	needed := false

	_, err := client.UpdatePortGroupACLRulesFunc(OVNIntSwitchPortGroupName(networkID), func(rule *openvswitch.OVNACLRule) bool {
		// Only the egress default rules need the ACLs to be re-applied around their move.
		checkRule := *rule
		if ovnUpgradeInstanceNICDefaultRule(&checkRule) && checkRule.Direction != rule.Direction {
			needed = true
		}

		return false
	})
	if err != nil {
		return false, err
	}

	return needed, nil
}

// OVNUpgradeInstanceNICDefaultRules moves the egress default rules of a network's instance NICs to from-lport.
// The egress rules of the ACLs must be present in both directions by then (see OVNEnsureACLsTransitional).
func OVNUpgradeInstanceNICDefaultRules(client *openvswitch.OVN, networkID int64) error {
	_, err := client.UpdatePortGroupACLRulesFunc(OVNIntSwitchPortGroupName(networkID), ovnUpgradeInstanceNICDefaultRule)
	if err != nil {
		return fmt.Errorf("Failed moving the instance NIC default egress ACL rules of network %d: %w", networkID, err)
	}

	return nil
}

// OVNSyncNetworkACLPortGroupMembers ensures that any instance NIC ports belonging to both the project-wide
// ACL port group and the network's internal switch port group are also members of the per-network ACL port group.
func OVNSyncNetworkACLPortGroupMembers(client *openvswitch.OVN, aclID int64, networkID int64) error {
	aclPorts, err := client.PortGroupMemberUUIDs(OVNACLPortGroupName(aclID))
	if err != nil {
		return fmt.Errorf("Failed getting members of ACL port group %q: %w", OVNACLPortGroupName(aclID), err)
	}

	if len(aclPorts) == 0 {
		return nil
	}

	netPorts, err := client.PortGroupMemberUUIDs(OVNIntSwitchPortGroupName(networkID))
	if err != nil {
		return fmt.Errorf("Failed getting members of network port group %q: %w", OVNIntSwitchPortGroupName(networkID), err)
	}

	if len(netPorts) == 0 {
		return nil
	}

	netPortSet := make(map[openvswitch.OVNSwitchPortUUID]struct{}, len(netPorts))
	for _, portUUID := range netPorts {
		netPortSet[portUUID] = struct{}{}
	}

	var matched []openvswitch.OVNSwitchPortUUID
	for _, portUUID := range aclPorts {
		_, found := netPortSet[portUUID]
		if found {
			matched = append(matched, portUUID)
		}
	}

	if len(matched) == 0 {
		return nil
	}

	netPortGroupName := OVNACLNetworkPortGroupName(aclID, networkID)
	err = client.PortGroupMemberChange(map[openvswitch.OVNPortGroup][]openvswitch.OVNSwitchPortUUID{netPortGroupName: matched}, nil)
	if err != nil {
		return fmt.Errorf("Failed adding NIC ports to per-network ACL port group %q: %w", netPortGroupName, err)
	}

	return nil
}

// addPortGroupFromLportAllow keeps the from-lport egress rules away from the requests that OVN answers itself.
func addPortGroupFromLportAllow(portGroupName openvswitch.OVNPortGroup, portGroupRules []openvswitch.OVNACLRule) []openvswitch.OVNACLRule {
	// OVN answers those after the from-lport rules, which would otherwise apply to them.
	return append(
		portGroupRules,
		openvswitch.OVNACLRule{
			Direction: "from-lport",
			Action:    "allow",
			Priority:  ovnACLPriorityPortGroupFromLportAllow,
			Match:     fmt.Sprintf("inport == @%s && (arp || nd || (nd_rs && ip6.dst == ff02::2))", portGroupName), // Neighbor discovery and IPv6 router solicitation.
		},
		openvswitch.OVNACLRule{
			Direction: "from-lport",
			Action:    "allow",
			Priority:  ovnACLPriorityPortGroupFromLportAllow,
			Match:     fmt.Sprintf("inport == @%s && ((ip4.dst == 255.255.255.255 && udp.src == 68 && udp.dst == 67) || (ip6.dst == ff02::1:2 && udp.src == 546 && udp.dst == 547))", portGroupName), // DHCP requests.
		},
	)
}

// addPortGroupDefaultAction adds the failsafe default rules (one per direction) to the port group rules.
// If legacyEgress is true, the from-lport one is left out as the NICs may not have a from-lport default rule yet.
func addPortGroupDefaultAction(portGroupName openvswitch.OVNPortGroup, portGroupRules []openvswitch.OVNACLRule, legacyEgress bool) []openvswitch.OVNACLRule {
	// This is a failsafe to drop unmatched traffic if the per-NIC default rule has unexpectedly not kicked in.
	portGroupRules = append(portGroupRules, openvswitch.OVNACLRule{
		Direction: "to-lport",
		Action:    "drop",
		Priority:  ovnACLPriorityPortGroupDefaultAction, // Lowest priority to catch only unmatched traffic.
		Match:     fmt.Sprintf("outport == @%s", portGroupName),
		LogName:   string(portGroupName),
	})

	if legacyEgress {
		return portGroupRules
	}

	return append(portGroupRules, openvswitch.OVNACLRule{
		Direction: "from-lport",
		Action:    "drop",
		Priority:  ovnACLPriorityPortGroupDefaultAction, // Lowest priority to catch only unmatched traffic.
		Match:     fmt.Sprintf("inport == @%s", portGroupName),
		LogName:   string(portGroupName),
	})
}

// ovnLogEntry is the type used for the JSON encoded entries on the log endpoint (when coming from OVN).
type ovnLogEntry struct {
	Time     string `json:"time"`
	Proto    string `json:"proto"`
	Src      string `json:"src"`
	Dst      string `json:"dst"`
	SrcPort  string `json:"src_port,omitempty"`
	DstPort  string `json:"dst_port,omitempty"`
	ICMPType string `json:"icmp_type,omitempty"`
	ICMPCode string `json:"icmp_code,omitempty"`
	Action   string `json:"action"`
}

// ovnParseLogEntry takes a log line (that comes from either an ovn controller log file or from the syslogs)
// and expected ACL prefix and returns a re-formated log entry if matching.
// The 'timestamp' string is in microseconds format. If empty, the timestamp is extracted from the log entry.
func ovnParseLogEntry(logline string, syslogTimestamp string, prefix string) string {
	parseLogTimeFromFields := func(fields []string) (time.Time, error) {
		return time.Parse(time.RFC3339, fields[0])
	}

	parseLogTimeFromTimestamp := func(syslogTimestamp string) (time.Time, error) {
		tsInt, err := strconv.ParseInt(syslogTimestamp, 10, 64)
		if err != nil {
			return time.Time{}, fmt.Errorf("Failed to parse timestamp: %w", err)
		}

		// The provided timestamp is in microseconds and need to be converted to nanoseconds.
		tsNs := tsInt * 1000
		return time.Unix(0, tsNs).UTC(), nil
	}

	fields := strings.Split(logline, "|")

	// Skip unknown formatting.
	if len(fields) != 5 {
		return ""
	}

	// We only care about ACLs.
	if !strings.HasPrefix(fields[2], "acl_log") {
		return ""
	}

	// Parse the ACL log entry.
	aclEntry := map[string]string{}
	for _, entry := range shared.SplitNTrimSpace(fields[4], ",", -1, true) {
		pair := strings.Split(entry, "=")
		if len(pair) != 2 {
			continue
		}

		aclEntry[strings.Trim(pair[0], "\"")] = strings.Trim(pair[1], "\"")
	}

	// Filter for our ACL.
	if !strings.HasPrefix(aclEntry["name"], prefix) {
		return ""
	}

	var logTime time.Time
	var err error
	if syslogTimestamp == "" {
		logTime, err = parseLogTimeFromFields(fields)
	} else {
		logTime, err = parseLogTimeFromTimestamp(syslogTimestamp)
	}

	if err != nil {
		return ""
	}

	// Get the protocol.
	directionFields := strings.Split(aclEntry["direction"], " ")
	if len(directionFields) != 2 {
		return ""
	}

	protocol := directionFields[1]

	// Get the source and destination addresses.
	srcAddr, ok := aclEntry["nw_src"]
	if !ok {
		srcAddr, ok = aclEntry["ipv6_src"]
		if !ok {
			return ""
		}
	}

	dstAddr, ok := aclEntry["nw_dst"]
	if !ok {
		dstAddr, ok = aclEntry["ipv6_dst"]
		if !ok {
			return ""
		}
	}

	// Prepare the core log entry.
	newEntry := ovnLogEntry{
		Time:     logTime.UTC().Format(time.RFC3339),
		Proto:    protocol,
		Src:      srcAddr,
		Dst:      dstAddr,
		ICMPType: aclEntry["icmp_type"],
		ICMPCode: aclEntry["icmp_code"],
		Action:   aclEntry["verdict"],
	}

	// Add the source and destination ports.
	srcPort, ok := aclEntry["tp_src"]
	if ok {
		newEntry.SrcPort = srcPort
	}

	dstPort, ok := aclEntry["tp_dst"]
	if ok {
		newEntry.DstPort = dstPort
	}

	out, err := json.Marshal(&newEntry)
	if err != nil {
		return ""
	}

	return string(out)
}

// ovnParseLogEntriesFromJournald reads the OVN log entries from the systemd journal and returns them as a list of string entries.
// Also, we chose to output the last 1000 entries to avoid overloading the system with too many log entries.
func ovnParseLogEntriesFromJournald(ctx context.Context, systemdUnitName string, filter string) ([]string, error) {
	var logEntries []string
	cmd := []string{
		"journalctl",
		"--unit", systemdUnitName,
		"--no-pager",
		"--boot", "0",
		"--case-sensitive",
		"--grep", filter,
		"--output-fields", "MESSAGE",
		"-n", "1000",
		"-o", "json",
	}

	stdout := bytes.Buffer{}
	err := shared.RunCommandWithFds(ctx, nil, &stdout, cmd[0], cmd[1:]...)
	if err != nil {
		return nil, fmt.Errorf("Failed to run journalctl to fetch OVN ACL logs: %w", err)
	}

	decoder := json.NewDecoder(&stdout)
	for {
		var sdLogEntry map[string]any
		err = decoder.Decode(&sdLogEntry)
		if err == io.EOF {
			break
		} else if err != nil {
			return nil, fmt.Errorf("Failed to parse log entry: %w", err)
		}

		message, ok := sdLogEntry["MESSAGE"].(string)
		if !ok {
			continue
		}

		timestamp, ok := sdLogEntry["__REALTIME_TIMESTAMP"].(string)
		if !ok {
			continue
		}

		logEntry := ovnParseLogEntry(message, timestamp, filter)
		if logEntry == "" {
			continue
		}

		logEntries = append(logEntries, logEntry)
	}

	return logEntries, nil
}
