package network

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"maps"
	"math"
	"math/big"
	"math/rand"
	"net"
	"net/http"
	"os"
	"slices"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/mdlayher/netx/eui64"

	"github.com/canonical/lxd/client"
	"github.com/canonical/lxd/lxd/bgp"
	"github.com/canonical/lxd/lxd/cluster"
	"github.com/canonical/lxd/lxd/config"
	"github.com/canonical/lxd/lxd/db"
	dbCluster "github.com/canonical/lxd/lxd/db/cluster"
	"github.com/canonical/lxd/lxd/db/query"
	deviceConfig "github.com/canonical/lxd/lxd/device/config"
	"github.com/canonical/lxd/lxd/instance"
	"github.com/canonical/lxd/lxd/instance/instancetype"
	"github.com/canonical/lxd/lxd/ip"
	"github.com/canonical/lxd/lxd/locking"
	"github.com/canonical/lxd/lxd/network/acl"
	"github.com/canonical/lxd/lxd/network/openvswitch"
	"github.com/canonical/lxd/lxd/project"
	"github.com/canonical/lxd/lxd/request"
	"github.com/canonical/lxd/lxd/resources"
	"github.com/canonical/lxd/lxd/util"
	"github.com/canonical/lxd/shared"
	"github.com/canonical/lxd/shared/api"
	"github.com/canonical/lxd/shared/logger"
	"github.com/canonical/lxd/shared/revert"
	"github.com/canonical/lxd/shared/validate"
	"github.com/canonical/lxd/shared/version"
)

const ovnChassisPriorityMax = 32767
const ovnVolatileUplinkIPv4 = "volatile.network.ipv4.address"
const ovnVolatileUplinkIPv6 = "volatile.network.ipv6.address"

const ovnRouterPolicyPeerAllowPriority = 600
const ovnRouterPolicyPeerDropPriority = 500

// Until the service monitor performed the first health check, the status is empty.
// For clarity we return "pending" instead of an empty string.
const ovnServiceMonitorStatusPending = "pending"

// A status of "unknown" is used to indicate that the target instance is not running and there is no service monitor configured.
// In addition if health checks are disabled on the pool, the status of all targets is returned as "unknown" as well.
const ovnServiceMonitorStatusUnknown = "unknown"

// ovnUplinkVars OVN object variables derived from uplink network.
type ovnUplinkVars struct {
	// Router.
	routerExtPortIPv4Net string
	routerExtPortIPv6Net string
	routerExtGwIPv4      net.IP
	routerExtGwIPv6      net.IP

	// External Switch.
	extSwitchProviderName string

	// DNS.
	dnsIPv6 []net.IP
	dnsIPv4 []net.IP
}

// ovnUplinkPortBridgeVars uplink bridge port variables used for start/stop.
type ovnUplinkPortBridgeVars struct {
	ovsBridge string
	uplinkEnd string
	ovsEnd    string
}

// OVNInstanceNICSetupOpts options for starting an OVN Instance NIC.
type OVNInstanceNICSetupOpts struct {
	InstanceUUID string
	DeviceName   string
	DeviceConfig deviceConfig.Device
	UplinkConfig map[string]string
	DNSName      string
}

// OVNInstanceNICStopOpts options for stopping an OVN Instance NIC.
type OVNInstanceNICStopOpts struct {
	InstanceUUID string
	DeviceName   string
	DeviceConfig deviceConfig.Device
}

// OVNLoadBalancerInstanceNIC represents an OVN load balancer pool instance NIC.
// It also carries the respective load balancer's listen address and port.
type OVNLoadBalancerInstanceNIC struct {
	InstanceName string
	// Defaults to the target port set on the load balancer pool.
	// In case the pool instance is configured to use a different target port, it takes precedence.
	EffectiveTargetPort string
	Protocol            string
	PoolName            string
	ListenAddress       string
	ListenPort          string
}

// ovn represents a LXD OVN network.
type ovn struct {
	common
}

// DBType returns the network type DB ID.
func (n *ovn) DBType() db.NetworkType {
	return db.NetworkTypeOVN
}

// Info returns the network driver info.
func (n *ovn) Info() Info {
	info := n.common.Info()
	info.Projects = true
	info.NodeSpecificConfig = false
	info.AddressForwards = true
	info.LoadBalancers = true
	info.Peering = true

	return info
}

// State returns the network state.
func (n *ovn) State() (*api.NetworkState, error) {
	var addresses []api.NetworkStateAddress
	IPv4Net, err := ParseIPCIDRToNet(n.config["ipv4.address"])
	if err == nil {
		ones, _ := IPv4Net.Mask.Size()
		addresses = append(addresses, api.NetworkStateAddress{
			Family:  "inet",
			Address: IPv4Net.IP.String(),
			Netmask: strconv.Itoa(ones),
			Scope:   shared.IPScopeLink,
		})
	}

	IPv6Net, err := ParseIPCIDRToNet(n.config["ipv6.address"])
	if err == nil {
		ones, _ := IPv6Net.Mask.Size()
		addresses = append(addresses, api.NetworkStateAddress{
			Family:  "inet6",
			Address: IPv6Net.IP.String(),
			Netmask: strconv.Itoa(ones),
			Scope:   shared.IPScopeLink,
		})
	}

	client, err := openvswitch.NewOVN(n.state.GlobalConfig.NetworkOVNNorthboundConnection(), n.state.GlobalConfig.NetworkOVNSSL)
	if err != nil {
		return nil, err
	}

	hwaddr, ok := n.config["bridge.hwaddr"]
	if !ok {
		hwaddr, err = client.GetHardwareAddress(n.getRouterExtPortName())
		if err != nil {
			return nil, err
		}
	}

	var chassis string

	// The logical router's port active chassis is only available in case the network
	// has an IP on the uplink network assigned.
	if n.config[ovnVolatileUplinkIPv4] != "" || n.config[ovnVolatileUplinkIPv6] != "" {
		routerExtPortName := n.getRouterExtPortName()

		chassis, err = client.GetLogicalRouterPortActiveChassisHostname(routerExtPortName)
		if err != nil {
			return nil, fmt.Errorf("Failed getting active chassis for logical router port %q: %w", routerExtPortName, err)
		}
	}

	// Bound check the MTU value before converting to int.
	var mtu int
	uintMTU := n.getBridgeMTU()
	if uintMTU > math.MaxInt32 {
		mtu = math.MaxInt32
	} else if uintMTU > 0 {
		mtu = int(uintMTU)
	} else {
		mtu = 1500
	}

	counters, err := n.counters()
	if err != nil {
		return nil, err
	}

	return &api.NetworkState{
		Addresses: addresses,
		Counters:  counters,
		Hwaddr:    hwaddr,
		Mtu:       mtu,
		State:     "up",
		Type:      "broadcast",
		OVN:       &api.NetworkStateOVN{Chassis: chassis},
	}, nil
}

// counters returns the aggregated traffic counters for the OVN network from the instance NICs attached
// to the current member.
func (n *ovn) counters() (api.NetworkStateCounters, error) {
	counters := api.NetworkStateCounters{}
	filter := dbCluster.InstanceFilter{Node: &n.state.ServerName}

	err := UsedByInstanceDevices(n.state, n.Project(), n.Name(), n.Type(), func(inst db.InstanceArgs, nicName string, nicConfig map[string]string) error {
		hostName := inst.Config[fmt.Sprintf("volatile.%s.host_name", nicName)]
		if hostName == "" {
			return nil
		}

		hostCounters, err := resources.GetNetworkCounters(hostName)
		if err != nil {
			return fmt.Errorf("Failed getting network counters for %q: %w", hostName, err)
		}

		counters.BytesReceived += hostCounters.BytesReceived
		counters.BytesSent += hostCounters.BytesSent
		counters.PacketsReceived += hostCounters.PacketsReceived
		counters.PacketsSent += hostCounters.PacketsSent

		return nil
	}, filter)
	if err != nil {
		return counters, err
	}

	return counters, nil
}

// uplinkRoutes parses ipv4.routes and ipv6.routes settings for an uplink network into a slice of *net.IPNet.
func (n *ovn) uplinkRoutes(uplink *api.Network) ([]*net.IPNet, error) {
	var err error
	var uplinkRoutes []*net.IPNet
	for _, k := range []string{"ipv4.routes", "ipv6.routes"} {
		if uplink.Config[k] == "" {
			continue
		}

		uplinkRoutes, err = SubnetParseAppend(uplinkRoutes, shared.SplitNTrimSpace(uplink.Config[k], ",", -1, false)...)
		if err != nil {
			return nil, err
		}
	}

	return uplinkRoutes, nil
}

// projectRestrictedSubnets parses the restrict.networks.subnets project setting and returns slice of *net.IPNet.
// Returns nil slice if no project restrictions, or empty slice if no allowed subnets.
func (n *ovn) projectRestrictedSubnets(p *api.Project, uplinkNetworkName string) ([]*net.IPNet, error) {
	// Parse project's restricted subnets.
	var projectRestrictedSubnets []*net.IPNet // Nil value indicates not restricted.
	if shared.IsTrue(p.Config["restricted"]) && p.Config["restricted.networks.subnets"] != "" {
		projectRestrictedSubnets = []*net.IPNet{} // Empty slice indicates no allowed subnets.

		for _, subnetRaw := range shared.SplitNTrimSpace(p.Config["restricted.networks.subnets"], ",", -1, false) {
			subnetParts := strings.SplitN(subnetRaw, ":", 2)
			if len(subnetParts) != 2 {
				return nil, fmt.Errorf(`Project subnet %q invalid, must be in the format of "<uplink network>:<subnet>"`, subnetRaw)
			}

			subnetUplinkName := subnetParts[0]
			subnetStr := subnetParts[1]

			if subnetUplinkName != uplinkNetworkName {
				continue // Only include subnets for our uplink.
			}

			_, restrictedSubnet, err := net.ParseCIDR(subnetStr)
			if err != nil {
				return nil, err
			}

			projectRestrictedSubnets = append(projectRestrictedSubnets, restrictedSubnet)
		}
	}

	return projectRestrictedSubnets, nil
}

func (n *ovn) randomExternalAddress(ctx context.Context, ipVersion int, uplinkRoutes []*net.IPNet, projectRestrictedSubnets []*net.IPNet, externalSubnetsInUse []externalSubnetUsage, validator func(*net.IPNet, []externalSubnetUsage) (bool, error)) (net.IP, error) {
	// Ensure a sensible deadline is set.
	_, hasDeadline := ctx.Deadline()
	if !hasDeadline {
		var cancel context.CancelFunc
		ctx, cancel = context.WithTimeout(ctx, 5*time.Second)
		defer cancel()
	}

	var subnets []*net.IPNet
	for _, projectRestrictedSubnet := range projectRestrictedSubnets {
		if (projectRestrictedSubnet.IP.To4() != nil && ipVersion == 4) || (projectRestrictedSubnet.IP.To4() == nil && ipVersion == 6) {
			subnets = append(subnets, projectRestrictedSubnet)
		}
	}

	if projectRestrictedSubnets == nil {
		for _, uplinkRoute := range uplinkRoutes {
			if (uplinkRoute.IP.To4() != nil && ipVersion == 4) || (uplinkRoute.IP.To4() == nil && ipVersion == 6) {
				subnets = append(subnets, uplinkRoute)
			}
		}
	}

	switch len(subnets) {
	case 0:
		return nil, fmt.Errorf("No IPv%d routes are available for this network", ipVersion)
	case 1: // Do nothing.
	default:
		// Shuffle the subnets so we aren't always picking from the first one.
		for i := range subnets {
			j := rand.Intn(i + 1)
			subnets[i], subnets[j] = subnets[j], subnets[i]
		}
	}

	// Distribute the deadline across the number of subnets we're attempting to find an address in.
	deadline, _ := ctx.Deadline()
	perSubnetTimeout := time.Until(deadline) / time.Duration(len(subnets))

	for _, subnet := range subnets {
		subnetCtx, subnetCtxCancel := context.WithTimeout(ctx, perSubnetTimeout)
		addressInSubnet, err := randomAddressInSubnet(subnetCtx, *subnet, func(n net.IP) (bool, error) {
			if validator == nil {
				return true, nil
			}

			ipnet, err := ParseIPToNet(n.String())
			if err != nil {
				return false, err
			}

			return validator(ipnet, externalSubnetsInUse)
		})

		subnetCtxCancel()

		// If the timeout for this subnet is exceeded we want to iterate, so ignore the error. If the input context is
		// cancelled we will exit the loop on the next iteration.
		if err != nil && errors.Is(err, context.DeadlineExceeded) && ctx.Err() == nil {
			continue
		}

		// If the subnet was exhausted, continue to the next subnet.
		var subnetExhaustedErr noAvailableAddressErr
		if err != nil && errors.As(err, &subnetExhaustedErr) {
			continue
		}

		// Return if we encounter any other error.
		if err != nil {
			return nil, fmt.Errorf("Failed determining an available external address: %w", err)
		}

		return addressInSubnet, nil
	}

	return nil, fmt.Errorf("Failed determining an available external address: %w", context.DeadlineExceeded)
}

// validateExternalSubnet checks the supplied ipNet is allowed within the uplink routes and project
// restricted subnets. If projectRestrictedSubnets is nil, then it is not checked as this indicates project has
// no restrictions. Whereas if uplinkRoutes is nil/empty then this will always return an error.
func (n *ovn) validateExternalSubnet(uplinkRoutes []*net.IPNet, projectRestrictedSubnets []*net.IPNet, ipNet *net.IPNet) error {
	// Check that the IP network is within the project's restricted subnets if restricted.
	if projectRestrictedSubnets != nil {
		foundMatch := false
		for _, projectRestrictedSubnet := range projectRestrictedSubnets {
			if SubnetContains(projectRestrictedSubnet, ipNet) {
				foundMatch = true
				break
			}
		}

		if !foundMatch {
			return fmt.Errorf("Project does not contain %q in its restricted uplink subnets", ipNet.String())
		}
	}

	// Check that the IP network is within the uplink network's routes.
	foundMatch := false
	for _, uplinkRoute := range uplinkRoutes {
		if SubnetContains(uplinkRoute, ipNet) {
			foundMatch = true
			break
		}
	}

	if !foundMatch {
		return api.StatusErrorf(http.StatusBadRequest, "Uplink network does not contain %q in its routes", ipNet.String())
	}

	return nil
}

// getExternalSubnetInUse returns information about usage of external subnets by networks and NICs connected to,
// or used by, the specified uplinkNetworkName.
func (n *ovn) getExternalSubnetInUse(uplinkNetworkName string) ([]externalSubnetUsage, error) {
	var err error
	var projectNetworks map[string]map[int64]api.Network
	//nolint:prealloc
	var externalSubnets []externalSubnetUsage
	err = n.state.DB.Cluster.Transaction(context.TODO(), func(ctx context.Context, tx *db.ClusterTx) error {
		// Get all managed networks across all projects.
		projectNetworks, err = tx.GetCreatedNetworks(ctx)
		if err != nil {
			return fmt.Errorf("Failed loading all networks: %w", err)
		}

		externalSubnets, err = n.common.getExternalSubnetInUse(ctx, tx, uplinkNetworkName, false)
		if err != nil {
			return fmt.Errorf("Failed getting external subnets in use: %w", err)
		}

		return nil
	})
	if err != nil {
		return nil, err
	}

	// Get OVN networks that use the same uplink as us.
	ovnProjectNetworksWithOurUplink := n.ovnProjectNetworksWithUplink(uplinkNetworkName, projectNetworks)

	// Get external subnets used by other OVN networks using our uplink.
	ovnNetworkExternalSubnets, err := n.ovnNetworkExternalSubnets(ovnProjectNetworksWithOurUplink)
	if err != nil {
		return nil, err
	}

	// Load the instances once for both the OVN NIC external routes and the uplink NIC addresses.
	instances, err := n.instancesWithProjects()
	if err != nil {
		return nil, err
	}

	// Get external routes configured on OVN NICs using networks that use our uplink.
	ovnNICExternalRoutes := ovnNICExternalRoutesFromInstances(instances, ovnProjectNetworksWithOurUplink)

	// Get static addresses of the NICs that are connected to our uplink directly.
	uplinkNICAddresses, err := n.uplinkNICAddresses(uplinkNetworkName, instances)
	if err != nil {
		return nil, err
	}

	externalSubnets = append(externalSubnets, ovnNetworkExternalSubnets...)
	externalSubnets = append(externalSubnets, ovnNICExternalRoutes...)
	externalSubnets = append(externalSubnets, uplinkNICAddresses...)

	return externalSubnets, nil
}

// ovnInstanceWithProject is an instance along with its project.
type ovnInstanceWithProject struct {
	inst    db.InstanceArgs
	project api.Project
}

// instancesWithProjects returns all instances along with their projects.
func (n *ovn) instancesWithProjects() ([]ovnInstanceWithProject, error) {
	var instances []ovnInstanceWithProject

	err := n.state.DB.Cluster.Transaction(context.TODO(), func(ctx context.Context, tx *db.ClusterTx) error {
		return tx.InstanceList(ctx, func(inst db.InstanceArgs, p api.Project) error {
			instances = append(instances, ovnInstanceWithProject{inst: inst, project: p})

			return nil
		})
	})
	if err != nil {
		return nil, err
	}

	return instances, nil
}

// uplinkNICAddresses returns a list of the static addresses used by NICs of the instances connected directly to
// the uplink network.
func (n *ovn) uplinkNICAddresses(uplinkNetworkName string, instances []ovnInstanceWithProject) ([]externalSubnetUsage, error) {
	var uplink *api.Network

	err := n.state.DB.Cluster.Transaction(context.TODO(), func(ctx context.Context, tx *db.ClusterTx) error {
		var err error

		// Uplink networks are always in the default project.
		_, uplink, _, err = tx.GetNetworkInAnyState(ctx, api.ProjectDefaultName, uplinkNetworkName)
		if err != nil {
			return fmt.Errorf("Failed loading uplink network %q: %w", uplinkNetworkName, err)
		}

		return nil
	})
	if err != nil {
		return nil, err
	}

	// NICs can use the uplink through its network name or the host interface it uses.
	uplinkHostDevices := []string{uplinkNetworkName}
	if uplink.Config["parent"] != "" {
		uplinkHostDevices = append(uplinkHostDevices, GetHostDevice(uplink.Config["parent"], uplink.Config["vlan"]))
	}

	nicAddresses := make([]externalSubnetUsage, 0)
	for _, entry := range instances {
		inst := entry.inst
		p := entry.project
		devices := instancetype.ExpandInstanceDevices(inst.Devices.Clone(), inst.Profiles)
		for devName, devConfig := range devices {
			if devConfig["type"] != "nic" {
				continue
			}

			usesUplink := devConfig["network"] == uplinkNetworkName && project.NetworkProjectFromRecord(&p) == api.ProjectDefaultName
			if !usesUplink && devConfig["parent"] != "" {
				usesUplink = slices.Contains(uplinkHostDevices, GetHostDevice(devConfig["parent"], devConfig["vlan"]))
			}

			if !usesUplink {
				continue
			}

			for _, key := range []string{"ipv4.address", "ipv6.address"} {
				// Routed and IPVLAN NICs accept a list of addresses.
				for _, address := range shared.SplitNTrimSpace(devConfig[key], ",", -1, true) {
					address, _, _ = strings.Cut(address, "/")
					nicIP := net.ParseIP(address)
					if nicIP == nil {
						continue
					}

					nicAddresses = append(nicAddresses, externalSubnetUsage{
						subnet:          IPToNet(nicIP),
						networkProject:  api.ProjectDefaultName,
						networkName:     uplinkNetworkName,
						instanceProject: inst.Project,
						instanceName:    inst.Name,
						instanceDevice:  devName,
						usageType:       subnetUsageInstance,
					})
				}
			}
		}
	}

	return nicAddresses, nil
}

// Validate network config.
func (n *ovn) Validate(config map[string]string) error {
	rules := map[string]func(value string) error{
		// lxdmeta:generate(entities=network-ovn; group=network-conf; key=network)
		//
		// ---
		//  type: string
		//  shortdesc: Uplink network to use for external network access
		"network": validate.IsAny,
		// lxdmeta:generate(entities=network-ovn; group=network-conf; key=acceleration.parent)
		// Comma separated list of physical function (PF) interfaces to allocate virtual functions (VFs) from for hardware acceleration when {config:option}`device-nic-ovn-device-conf:acceleration` is enabled.
		// See {ref}`devices-nic-hw-acceleration` for more information.
		// ---
		//  type: string
		//  shortdesc: Physical function interfaces to allocate virtual functions from for hardware acceleration
		"acceleration.parent": validate.Optional(validate.IsListOf(validate.IsInterfaceName)),
		// lxdmeta:generate(entities=network-ovn; group=network-conf; key=bridge.hwaddr)
		// In a restricted project, the router port on the uplink network keeps its generated MAC address.
		// ---
		//  type: string
		//  shortdesc: MAC address for the bridge
		"bridge.hwaddr": validate.Optional(validate.IsNetworkMAC),
		// lxdmeta:generate(entities=network-ovn; group=network-conf; key=bridge.mtu)
		// The default value allows the host to host Geneve tunnels.
		// ---
		//  type: integer
		//  defaultdesc: `1442`
		//  shortdesc: Bridge MTU
		"bridge.mtu": validate.Optional(validate.IsNetworkMTU),
		// lxdmeta:generate(entities=network-ovn; group=network-conf; key=ipv4.address)
		// Use CIDR notation.
		//
		// You can set the option to `none` to turn off IPv4, or to `auto` to generate a new random unused subnet.
		// ---
		//  type: string
		//  condition: standard mode
		//  defaultdesc: initial value on creation: `auto`
		//  shortdesc: IPv4 address for the OVN network
		"ipv4.address": validate.Optional(func(value string) error {
			if validate.IsOneOf("none", "auto")(value) == nil {
				return nil
			}

			return validate.IsNetworkAddressCIDRV4(value)
		}),
		// lxdmeta:generate(entities=network-ovn; group=network-conf; key=ipv4.dhcp)
		//
		// ---
		//  type: bool
		//  condition: IPv4 address
		//  defaultdesc: `true`
		//  shortdesc: Whether to allocate IPv4 addresses using DHCP
		"ipv4.dhcp": validate.Optional(validate.IsBool),
		// lxdmeta:generate(entities=network-ovn; group=network-conf; key=ipv4.dhcp.ranges)
		// Specify a comma-separated list of IPv4 ranges in FIRST-LAST format.
		// ---
		//  type: string
		//  condition: IPv4 DHCP
		//  defaultdesc: all addresses
		//  shortdesc: IPv4 ranges to use for DHCP
		//  scope: global
		"ipv4.dhcp.ranges": validate.Optional(validate.IsListOf(validate.IsNetworkRangeV4)),
		// lxdmeta:generate(entities=network-ovn; group=network-conf; key=ipv6.address)
		// Use CIDR notation.
		//
		// You can set the option to `none` to turn off IPv6, or to `auto` to generate a new random unused subnet.
		// ---
		//  type: string
		//  condition: standard mode
		//  defaultdesc: initial value on creation: `auto`
		//  shortdesc: IPv6 address for the OVN network
		"ipv6.address": validate.Optional(func(value string) error {
			if validate.IsOneOf("none", "auto")(value) == nil {
				return nil
			}

			return validate.IsNetworkAddressCIDRV6(value)
		}),
		// lxdmeta:generate(entities=network-ovn; group=network-conf; key=ipv6.dhcp)
		//
		// ---
		//  type: bool
		//  condition: IPv6 address
		//  defaultdesc: `true`
		//  shortdesc: Whether to provide additional network configuration over DHCP
		"ipv6.dhcp": validate.Optional(validate.IsBool),
		// lxdmeta:generate(entities=network-ovn; group=network-conf; key=ipv6.dhcp.stateful)
		//
		// ---
		//  type: bool
		//  condition: IPv6 DHCP
		//  defaultdesc: `false`
		//  shortdesc: Whether to allocate IPv6 addresses using DHCP
		"ipv6.dhcp.stateful": validate.Optional(validate.IsBool),
		// lxdmeta:generate(entities=network-ovn; group=network-conf; key=ipv4.nat)
		//
		// ---
		//  type: bool
		//  condition: IPv4 address
		//  defaultdesc: `false` (initial value on creation if `ipv4.address` is set to `auto`: `true`)
		//  shortdesc: Whether to use NAT for IPv4
		"ipv4.nat": validate.Optional(validate.IsBool),
		// lxdmeta:generate(entities=network-ovn; group=network-conf; key=ipv4.nat.address)
		//
		// ---
		//  type: string
		//  condition: IPv4 address; requires uplink `ovn.ingress_mode=routed`
		//  shortdesc: Source address used for outbound traffic from the network
		"ipv4.nat.address": validate.Optional(validate.IsNetworkAddressV4),
		// lxdmeta:generate(entities=network-ovn; group=network-conf; key=ipv6.nat)
		//
		// ---
		//  type: bool
		//  condition: IPv6 address
		//  defaultdesc: `false` (initial value on creation if `ipv6.address` is set to `auto`: `true`)
		//  shortdesc: Whether to use NAT for IPv6
		"ipv6.nat": validate.Optional(validate.IsBool),
		// lxdmeta:generate(entities=network-ovn; group=network-conf; key=ipv6.nat.address)
		//
		// ---
		//  type: string
		//  condition: IPv6 address; requires uplink `ovn.ingress_mode=routed`
		//  shortdesc: Source address used for outbound traffic from the network
		"ipv6.nat.address": validate.Optional(validate.IsNetworkAddressV6),
		// lxdmeta:generate(entities=network-ovn; group=network-conf; key=ipv4.l3only)
		//
		// ---
		//  type: bool
		//  condition: IPv4 address
		//  defaultdesc: `false`
		//  shortdesc: Whether to enable layer 3 only mode for IPv4
		"ipv4.l3only": validate.Optional(validate.IsBool),
		// lxdmeta:generate(entities=network-ovn; group=network-conf; key=ipv6.l3only)
		//
		// ---
		//  type: bool
		//  condition: IPv6 DHCP stateful
		//  defaultdesc: `false`
		//  shortdesc: Whether to enable layer 3 only mode for IPv6
		"ipv6.l3only": validate.Optional(validate.IsBool),
		// lxdmeta:generate(entities=network-ovn; group=network-conf; key=dns.domain)
		//
		// ---
		//  type: string
		//  defaultdesc: `lxd`
		//  shortdesc: Domain to advertise to DHCP clients and use for DNS resolution
		"dns.domain": validate.IsAny,
		// lxdmeta:generate(entities=network-ovn; group=network-conf; key=dns.search)
		// Specify a comma-separated list of domains.
		// ---
		//  type: string
		//  defaultdesc: `dns.domain` value
		//  shortdesc: Full domain search list
		"dns.search": validate.IsAny,
		// lxdmeta:generate(entities=network-ovn; group=network-conf; key=dns.zone.forward)
		// Specify a comma-separated list of DNS zone names.
		// ---
		//  type: string
		//  shortdesc:  DNS zone names for forward DNS records
		"dns.zone.forward": validate.IsAny,
		// lxdmeta:generate(entities=network-ovn; group=network-conf; key=dns.zone.reverse.ipv4)
		//
		// ---
		//  type: string
		//  shortdesc: DNS zone name for IPv4 reverse DNS records
		"dns.zone.reverse.ipv4": validate.IsAny,
		// lxdmeta:generate(entities=network-ovn; group=network-conf; key=dns.zone.reverse.ipv6)
		//
		// ---
		//  type: string
		//  shortdesc: DNS zone name for IPv6 reverse DNS records
		"dns.zone.reverse.ipv6": validate.IsAny,
		// lxdmeta:generate(entities=network-ovn; group=network-conf; key=security.acls)
		// Specify a comma-separated list of network ACLs.
		// ---
		//  type: string
		//  shortdesc: Network ACLs to apply to NICs connected to this network
		"security.acls": validate.IsAny,
		// lxdmeta:generate(entities=network-ovn; group=network-conf; key=security.acls.default.ingress.action)
		// The specified action is used for all ingress traffic that doesn’t match any ACL rule.
		// ---
		//  type: string
		//  condition: `security.acls`
		//  defaultdesc: `reject`
		//  shortdesc: Default action to use for ingress traffic
		"security.acls.default.ingress.action": validate.Optional(validate.IsOneOf(acl.ValidActions...)),
		// lxdmeta:generate(entities=network-ovn; group=network-conf; key=security.acls.default.egress.action)
		// The specified action is used for all egress traffic that doesn’t match any ACL rule.
		// ---
		//  type: string
		//  condition: `security.acls`
		//  defaultdesc: `reject`
		//  shortdesc: Default action to use for egress traffic
		"security.acls.default.egress.action": validate.Optional(validate.IsOneOf(acl.ValidActions...)),
		// lxdmeta:generate(entities=network-ovn; group=network-conf; key=security.acls.default.ingress.logged)
		//
		// ---
		//  type: bool
		//  condition: `security.acls`
		//  defaultdesc: `false`
		//  shortdesc: Whether to log ingress traffic that doesn’t match any ACL rule
		"security.acls.default.ingress.logged": validate.Optional(validate.IsBool),
		// lxdmeta:generate(entities=network-ovn; group=network-conf; key=security.acls.default.egress.logged)
		//
		// ---
		//  type: bool
		//  condition: `security.acls`
		//  defaultdesc: `false`
		//  shortdesc: Whether to log egress traffic that doesn’t match any ACL rule
		"security.acls.default.egress.logged": validate.Optional(validate.IsBool),

		// lxdmeta:generate(entities=network-ovn; group=network-conf; key=user.*)
		//
		// ---
		//  type: string
		//  shortdesc: User-provided free-form key/value pairs

		// Volatile keys populated automatically as needed.

		// lxdmeta:generate(entities=network-ovn; group=network-conf; key=volatile.network.ipv4.address)
		// If not set, LXD allocates an address from the `ipv4.ovn.ranges` of the uplink network.
		// ---
		//  type: string
		//  shortdesc: IPv4 address for the OVN network router on the uplink network
		ovnVolatileUplinkIPv4: validate.Optional(validate.IsNetworkAddressV4),
		// lxdmeta:generate(entities=network-ovn; group=network-conf; key=volatile.network.ipv6.address)
		// If not set, LXD allocates an address from the `ipv6.ovn.ranges` of the uplink network.
		// If the uplink network has no `ipv6.ovn.ranges`, LXD derives the address from the MAC address of the OVN network router.
		// ---
		//  type: string
		//  shortdesc: IPv6 address for the OVN network router on the uplink network
		ovnVolatileUplinkIPv6: validate.Optional(validate.IsNetworkAddressV6),
	}

	err := n.validate(config, rules)
	if err != nil {
		return err
	}

	// Perform composite key checks after per-key validation.

	// Validate DNS zone names.
	err = n.validateZoneNames(config)
	if err != nil {
		return err
	}

	// Check that if stateless DHCPv6 is enabled and IPv6 subnet is set then the network size
	// must be at least a /64 as both RA and DHCPv6 in OVN (as it generates addresses using EUI64)
	// require at least a /64 subnet to operate.
	if shared.IsTrueOrEmpty(config["ipv6.dhcp"]) && shared.IsFalseOrEmpty(config["ipv6.dhcp.stateful"]) {
		_, ipv6Net, _ := net.ParseCIDR(config["ipv6.address"])
		if ipv6Net != nil {
			ones, _ := ipv6Net.Mask.Size()
			if ones > 64 {
				return errors.New("IPv6 subnet must be at least a /64 when stateless DHCPv6 is enabled")
			}
		}
	}

	// Load the project and uplink network to validate restrictions.
	var p *api.Project
	var uplink *api.Network
	var forwards map[int64]*api.NetworkForward
	var loadBalancers map[int64]*api.NetworkLoadBalancer

	err = n.state.DB.Cluster.Transaction(n.state.ShutdownCtx, func(ctx context.Context, tx *db.ClusterTx) error {
		project, err := dbCluster.GetProject(ctx, tx.Tx(), n.project)
		if err != nil {
			return err
		}

		p, err = project.ToAPI(ctx, tx.Tx())
		if err != nil {
			return err
		}

		// Check uplink network is valid and allowed in project.
		uplinkNetworkName, err := n.validateUplinkNetwork(ctx, tx, p, config["network"])
		if err != nil {
			return fmt.Errorf("Failed loading network restrictions from project %q: %w", n.project, err)
		}

		// Get uplink network for routes.
		_, uplink, _, err = tx.GetNetworkInAnyState(ctx, api.ProjectDefaultName, uplinkNetworkName)
		if err != nil {
			return fmt.Errorf("Failed loading uplink network %q: %w", uplinkNetworkName, err)
		}

		memberSpecific := false // OVN doesn't support per-member forwards or load-balancers.

		// Get network forwards for validation later.
		forwards, err = tx.GetNetworkForwards(ctx, n.ID(), memberSpecific)
		if err != nil {
			return fmt.Errorf("Failed loading network forwards: %w", err)
		}

		// Get network load-balancers for validation later.
		loadBalancers, err = tx.GetNetworkLoadBalancers(ctx, n.ID(), memberSpecific)
		if err != nil {
			return fmt.Errorf("Failed loading network load balancers: %w", err)
		}

		return nil
	})
	if err != nil {
		return err
	}

	// Check the uplink router addresses that the config sets or changes.
	err = n.validateUplinkRouterAddresses(config, p, uplink)
	if err != nil {
		return err
	}

	// A new uplink also has to allow what is already on our logical router.
	if n.config["network"] != "" && n.config["network"] != uplink.Name {
		err = n.validateRouterForUplink(config, uplink, forwards, loadBalancers)
		if err != nil {
			return err
		}
	}

	// Get project restricted routes.
	projectRestrictedSubnets, err := n.projectRestrictedSubnets(p, uplink.Name)
	if err != nil {
		return err
	}

	// Parse the network's address subnets for further checks.
	netSubnets := make(map[string]*net.IPNet)

	// Subnets to check for conflicts with other networks/NICs.
	var externalSubnets []*net.IPNet

	for _, keyPrefix := range []string{"ipv4", "ipv6"} {
		addressKey := keyPrefix + ".address"
		if validate.IsOneOf("", "none", "auto")(config[addressKey]) == nil {
			continue // Explicit subnet not specified.
		}

		_, ipNet, err := net.ParseCIDR(config[addressKey])
		if err != nil {
			return fmt.Errorf("Failed parsing %q: %w", addressKey, err)
		}

		netSubnets[addressKey] = ipNet

		// If NAT disabled, record the external subnets that are being requested.
		if shared.IsFalseOrEmpty(config[keyPrefix+".nat"]) {
			// Add to list to check for conflicts.
			externalSubnets = append(externalSubnets, ipNet)
		}
	}

	// Check SNAT addresses specified are allowed to be used based on uplink's ovn.ingress_mode setting.
	var externalSNATSubnets []*net.IPNet // Subnets to check for conflicts with other networks/NICs.
	for _, keyPrefix := range []string{"ipv4", "ipv6"} {
		snatAddressKey := keyPrefix + ".nat.address"
		if config[snatAddressKey] != "" {
			if uplink.Config["ovn.ingress_mode"] != "routed" {
				return fmt.Errorf(`Cannot specify %q when uplink ovn.ingress_mode is not "routed"`, snatAddressKey)
			}

			subnetSize := 128
			if keyPrefix == "ipv4" {
				subnetSize = 32
			}

			_, snatIPNet, err := net.ParseCIDR(fmt.Sprintf("%s/%d", config[snatAddressKey], subnetSize))
			if err != nil {
				return fmt.Errorf("Failed parsing %q: %w", snatAddressKey, err)
			}

			// Add to list to check for conflicts.
			externalSNATSubnets = append(externalSNATSubnets, snatIPNet)
		}
	}

	if len(externalSubnets) > 0 || len(externalSNATSubnets) > 0 {
		externalSubnetsInUse, err := n.getExternalSubnetInUse(config["network"])
		if err != nil {
			return err
		}

		// Check if uplink has routed ingress anycast mode enabled, as this relaxes the overlap checks.
		ipv4UplinkAnycast := n.uplinkHasIngressRoutedAnycastIPv4(uplink)
		ipv6UplinkAnycast := n.uplinkHasIngressRoutedAnycastIPv6(uplink)

		// Get uplink routes.
		uplinkRoutes, err := n.uplinkRoutes(uplink)
		if err != nil {
			return err
		}

		for _, externalSubnet := range externalSubnets {
			// Check the external subnet is allowed within both the uplink's external routes and any
			// project restricted subnets.
			err = n.validateExternalSubnet(uplinkRoutes, projectRestrictedSubnets, externalSubnet)
			if err != nil {
				return err
			}

			// Skip overlap checks if external subnet's protocol has anycast mode enabled on uplink.
			if externalSubnet.IP.To4() == nil {
				if ipv6UplinkAnycast {
					continue
				}
			} else if ipv4UplinkAnycast {
				continue
			}

			// Check the external subnet doesn't fall within any existing OVN network external subnets.
			for _, externalSubnetUser := range externalSubnetsInUse {
				// Skip our own network (but not NIC devices on our own network).
				if externalSubnetUser.usageType != subnetUsageInstance && externalSubnetUser.networkProject == n.project && externalSubnetUser.networkName == n.name {
					continue
				}

				if SubnetContains(&externalSubnetUser.subnet, externalSubnet) || SubnetContains(externalSubnet, &externalSubnetUser.subnet) {
					// This error is purposefully vague so that it doesn't reveal any names of
					// resources potentially outside of the network's project.
					return fmt.Errorf("External subnet %q overlaps with another network or NIC", externalSubnet.String())
				}
			}
		}

		for _, externalSNATSubnet := range externalSNATSubnets {
			// Check the external subnet is allowed within both the uplink's external routes and any
			// project restricted subnets.
			err = n.validateExternalSubnet(uplinkRoutes, projectRestrictedSubnets, externalSNATSubnet)
			if err != nil {
				return err
			}

			// Skip overlap checks if external subnet's protocol has anycast mode enabled on uplink.
			if externalSNATSubnet.IP.To4() == nil {
				if ipv6UplinkAnycast {
					continue
				}
			} else if ipv4UplinkAnycast {
				continue
			}

			// Check the external subnet doesn't fall within any existing OVN network external subnets.
			for _, externalSubnetUser := range externalSubnetsInUse {
				// Skip our own network (including NIC devices on our own network).
				// Because we may want to specify the SNAT address as the same address as one of
				// the NICs in our network.
				if externalSubnetUser.networkProject == n.project && externalSubnetUser.networkName == n.name {
					continue
				}

				if SubnetContains(&externalSubnetUser.subnet, externalSNATSubnet) || SubnetContains(externalSNATSubnet, &externalSubnetUser.subnet) {
					// This error is purposefully vague so that it doesn't reveal any names of
					// resources potentially outside of the network's project.
					return fmt.Errorf("NAT address %q overlaps with another OVN network or NIC", externalSNATSubnet.IP.String())
				}
			}
		}
	}

	// Check any existing network forward target addresses are suitable for this network's subnet.
	for _, forward := range forwards {
		if forward.Config["target_address"] != "" {
			defaultTargetIP := net.ParseIP(forward.Config["target_address"])

			netSubnet := netSubnets["ipv4.address"]
			if defaultTargetIP.To4() == nil {
				netSubnet = netSubnets["ipv6.address"]
			}

			if !SubnetContainsIP(netSubnet, defaultTargetIP) {
				return api.StatusErrorf(http.StatusBadRequest, "Network forward for %q has a default target address %q that is not within the network subnet", forward.ListenAddress, defaultTargetIP.String())
			}
		}

		for _, port := range forward.Ports {
			targetIP := net.ParseIP(port.TargetAddress)

			netSubnet := netSubnets["ipv4.address"]
			if targetIP.To4() == nil {
				netSubnet = netSubnets["ipv6.address"]
			}

			if !SubnetContainsIP(netSubnet, targetIP) {
				return api.StatusErrorf(http.StatusBadRequest, "Network forward for %q has a port target address %q that is not within the network subnet", forward.ListenAddress, targetIP.String())
			}
		}
	}

	// Check any existing network load balancer backend addresses are suitable for this network's subnet.
	for _, loadBalancer := range loadBalancers {
		for _, port := range loadBalancer.Backends {
			targetIP := net.ParseIP(port.TargetAddress)

			netSubnet := netSubnets["ipv4.address"]
			if targetIP.To4() == nil {
				netSubnet = netSubnets["ipv6.address"]
			}

			if !SubnetContainsIP(netSubnet, targetIP) {
				return api.StatusErrorf(http.StatusBadRequest, "Network load balancer for %q has a backend target address %q that is not within the network subnet", loadBalancer.ListenAddress, targetIP.String())
			}
		}
	}

	// Check Security ACLs exist.
	if config["security.acls"] != "" {
		err = acl.Exists(context.TODO(), n.state, n.project, shared.SplitNTrimSpace(config["security.acls"], ",", -1, true)...)
		if err != nil {
			return err
		}
	}

	// Check that ipv6.l3only mode is used with ipv6.dhcp.stateful.
	// As otherwise the router advertisements will configure an address using the subnet's mask.
	if shared.IsTrue(config["ipv6.l3only"]) && shared.IsTrueOrEmpty(config["ipv6.dhcp"]) && shared.IsFalseOrEmpty(config["ipv6.dhcp.stateful"]) {
		return errors.New("The ipv6.dhcp.stateful setting must be enabled when using ipv6.l3only mode with ipv6.dhcp enabled")
	}

	return nil
}

// getBridgeMTU returns MTU that should be used for the bridge and instance devices.
// Will also be used to configure the OVN DHCP and IPv6 RA options. Returns 0 if the bridge.mtu is not set/invalid.
func (n *ovn) getBridgeMTU() uint32 {
	if n.config["bridge.mtu"] != "" {
		mtu, err := strconv.ParseUint(n.config["bridge.mtu"], 10, 32)
		if err != nil {
			return 0
		}

		return uint32(mtu)
	}

	return 0
}

// getUnderlayInfo returns the MTU for the underlay network interface and the encapsulation IP for OVN tunnels.
func (n *ovn) getUnderlayInfo() (uint32, net.IP, error) {
	// findMTUFromIP searches all interfaces on the host looking for one that has specified IP.
	findMTUFromIP := func(findIP net.IP) (uint32, error) {
		// Look for interface that has the OVN encapsulation IP assigned.
		ifaces, err := net.Interfaces()
		if err != nil {
			return 0, fmt.Errorf("Failed getting local network interfaces: %w", err)
		}

		for _, iface := range ifaces {
			addrs, err := iface.Addrs()
			if err != nil {
				continue
			}

			for _, addr := range addrs {
				ip, _, err := net.ParseCIDR(addr.String())
				if err != nil {
					continue
				}

				if ip.Equal(findIP) {
					underlayMTU, err := GetDevMTU(iface.Name)
					if err != nil {
						return 0, fmt.Errorf("Failed getting MTU for %q: %w", iface.Name, err)
					}

					return underlayMTU, nil // Found what we were looking for.
				}
			}
		}

		return 0, fmt.Errorf("No matching interface found for OVN encapsulation IP %q", findIP.String())
	}

	ovs := openvswitch.NewOVS()
	encapIP, err := ovs.OVNEncapIP()
	if err != nil {
		return 0, nil, fmt.Errorf("Failed getting OVN encapsulation IP from OVS: %w", err)
	}

	underlayMTU, err := findMTUFromIP(encapIP)
	if err != nil {
		return 0, nil, err
	}

	return underlayMTU, encapIP, nil
}

// getOptimalBridgeMTU returns the MTU that can be used for the bridge and instance devices based on the MTU value
// of the OVN underlay network interface. This assumes that the OVN tunnel mechanism used is geneve and that the
// same underlying network settings (MTU and encapsulation IP family) are used on all OVN nodes.
func (n *ovn) getOptimalBridgeMTU() (uint32, error) {
	// Get underlay MTU and encapsulation IP.
	underlayMTU, encapIP, err := n.getUnderlayInfo()
	if err != nil {
		return 0, fmt.Errorf("Failed getting OVN underlay info: %w", err)
	}

	// Encapsulation family is IPv6.
	if encapIP.To4() == nil {
		// If the underlay's MTU is large enough to accommodate a 1500 overlay MTU and the geneve tunnel
		// overhead of 78 bytes (when used with IPv6 encapsulation) then indicate 1500 MTU can be used.
		if underlayMTU >= 1578 {
			return 1500, nil
		}

		// Default to 1422 which can work with an underlay MTU of 1500.
		return 1422, nil
	}

	// If the underlay's MTU is large enough to accommodate a 1500 overlay MTU and the geneve tunnel
	// overhead of 58 bytes (when used with IPv4 encapsulation) then indicate 1500 MTU can be used.
	if underlayMTU >= 1558 {
		return 1500, nil
	}

	// Default to 1442 which can work with underlay MTU of 1500.
	return 1442, nil
}

// getNetworkPrefix returns OVN network prefix to use for object names.
func (n *ovn) getNetworkPrefix() string {
	return acl.OVNNetworkPrefix(n.id)
}

// getChassisGroup returns OVN chassis group name to use.
func (n *ovn) getChassisGroupName() openvswitch.OVNChassisGroup {
	return openvswitch.OVNChassisGroup(n.getNetworkPrefix())
}

// getRouterName returns OVN logical router name to use.
func (n *ovn) getRouterName() openvswitch.OVNRouter {
	return openvswitch.OVNRouter(n.getNetworkPrefix() + "-lr")
}

// getRouterExtPortName returns OVN logical router external port name to use.
func (n *ovn) getRouterExtPortName() openvswitch.OVNRouterPort {
	return openvswitch.OVNRouterPort(fmt.Sprintf("%s-lrp-ext", n.getRouterName()))
}

// getRouterIntPortName returns OVN logical router internal port name to use.
func (n *ovn) getRouterIntPortName() openvswitch.OVNRouterPort {
	return openvswitch.OVNRouterPort(fmt.Sprintf("%s-lrp-int", n.getRouterName()))
}

// getRouterMAC returns OVN router MAC address to use for ports. Uses a stable seed to return stable random MAC.
func (n *ovn) getRouterMAC() (net.HardwareAddr, error) {
	return n.getRouterMACFromConfig(n.config["bridge.hwaddr"])
}

// getRouterExtMAC returns OVN router MAC address to use for the port on the uplink network.
func (n *ovn) getRouterExtMAC(p *api.Project) (net.HardwareAddr, error) {
	// Don't let restricted projects choose their MAC address on the shared uplink.
	if shared.IsTrue(p.Config["restricted"]) {
		return n.getRouterMACFromConfig("")
	}

	return n.getRouterMAC()
}

// getRouterMACFromConfig parses the supplied router MAC address or generates a stable random one if empty.
func (n *ovn) getRouterMACFromConfig(hwAddr string) (net.HardwareAddr, error) {
	if hwAddr == "" {
		// Load server certificate. This is needs to be the same certificate for all nodes in a cluster.
		cert, err := util.LoadCert(n.state.OS.VarDir)
		if err != nil {
			return nil, err
		}

		// Generate the random seed, this uses the server certificate fingerprint (to ensure that multiple
		// standalone nodes on the same external network don't generate the same MAC for their networks).
		// It relies on the certificate being the same for all nodes in a cluster to allow the same MAC to
		// be generated on each bridge interface in the network.
		seed := fmt.Sprintf("%s.%d.%d", cert.Fingerprint(), 0, n.ID())
		r, err := util.GetStableRandomGenerator(seed)
		if err != nil {
			return nil, fmt.Errorf("Failed generating stable random router MAC: %w", err)
		}

		hwAddr = randomHwaddr(r)
		n.logger.Debug("Stable MAC generated", logger.Ctx{"seed": seed, "hwAddr": hwAddr})
	}

	mac, err := net.ParseMAC(hwAddr)
	if err != nil {
		return nil, fmt.Errorf("Failed parsing router MAC address %q: %w", mac, err)
	}

	return mac, nil
}

// getRouterIntPortIPv4Net returns OVN logical router internal port IPv4 address and subnet.
func (n *ovn) getRouterIntPortIPv4Net() string {
	return n.config["ipv4.address"]
}

// parseRouterIntPortIPv4Net returns OVN logical router internal port IPv4 address and subnet parsed (if set).
func (n *ovn) parseRouterIntPortIPv4Net() (net.IP, *net.IPNet, error) {
	ipNet := n.getRouterIntPortIPv4Net()

	if validate.IsOneOf("none", "")(ipNet) != nil {
		routerIntPortIPv4, routerIntPortIPv4Net, err := net.ParseCIDR(ipNet)
		if err != nil {
			return nil, nil, fmt.Errorf("Failed parsing router's internal port IPv4 Net: %w", err)
		}

		return routerIntPortIPv4, routerIntPortIPv4Net, nil
	}

	return nil, nil, nil
}

// getRouterIntPortIPv4Net returns OVN logical router internal port IPv6 address and subnet.
func (n *ovn) getRouterIntPortIPv6Net() string {
	return n.config["ipv6.address"]
}

// parseRouterIntPortIPv6Net returns OVN logical router internal port IPv6 address and subnet parsed (if set).
func (n *ovn) parseRouterIntPortIPv6Net() (net.IP, *net.IPNet, error) {
	ipNet := n.getRouterIntPortIPv6Net()

	if validate.IsOneOf("none", "")(ipNet) != nil {
		routerIntPortIPv6, routerIntPortIPv6Net, err := net.ParseCIDR(ipNet)
		if err != nil {
			return nil, nil, fmt.Errorf("Failed parsing router's internal port IPv6 Net: %w", err)
		}

		return routerIntPortIPv6, routerIntPortIPv6Net, nil
	}

	return nil, nil, nil
}

// getDomainName returns OVN DHCP domain name.
func (n *ovn) getDomainName() string {
	if n.config["dns.domain"] != "" {
		return n.config["dns.domain"]
	}

	return "lxd"
}

// getDNSSearchList returns OVN DHCP DNS search list. If no search list set returns getDomainName() as list.
func (n *ovn) getDNSSearchList() []string {
	if n.config["dns.search"] != "" {
		return shared.SplitNTrimSpace(n.config["dns.search"], ",", -1, false)
	}

	return []string{n.getDomainName()}
}

// getExtSwitchName returns OVN  logical external switch name.
func (n *ovn) getExtSwitchName() openvswitch.OVNSwitch {
	return openvswitch.OVNSwitch(n.getNetworkPrefix() + "-ls-ext")
}

// getExtSwitchRouterPortName returns OVN logical external switch router port name.
func (n *ovn) getExtSwitchRouterPortName() openvswitch.OVNSwitchPort {
	return openvswitch.OVNSwitchPort(fmt.Sprintf("%s-lsp-router", n.getExtSwitchName()))
}

// getExtSwitchProviderPortName returns OVN logical external switch provider port name.
func (n *ovn) getExtSwitchProviderPortName() openvswitch.OVNSwitchPort {
	return openvswitch.OVNSwitchPort(fmt.Sprintf("%s-lsp-provider", n.getExtSwitchName()))
}

// getIntSwitchName returns OVN logical internal switch name.
func (n *ovn) getIntSwitchName() openvswitch.OVNSwitch {
	return acl.OVNIntSwitchName(n.id)
}

// getIntSwitchRouterPortName returns OVN logical internal switch router port name.
func (n *ovn) getIntSwitchRouterPortName() openvswitch.OVNSwitchPort {
	return acl.OVNIntSwitchRouterPortName(n.id)
}

// getIntSwitchInstancePortPrefix returns OVN logical internal switch instance port name prefix.
func (n *ovn) getIntSwitchInstancePortPrefix() string {
	return n.getNetworkPrefix() + "-instance"
}

// getLoadBalancerName returns OVN load balancer name to use for a listen address.
func (n *ovn) getLoadBalancerName(listenAddress string) openvswitch.OVNLoadBalancer {
	return openvswitch.OVNLoadBalancer(fmt.Sprintf("%s-lb-%s", n.getNetworkPrefix(), listenAddress))
}

// getLogicalRouterPeerPortName returns OVN logical router port name to use for a peer connection.
func (n *ovn) getLogicalRouterPeerPortName(peerNetworkID int64) openvswitch.OVNRouterPort {
	return openvswitch.OVNRouterPort(fmt.Sprintf("%s-lrp-peer-net%d", n.getRouterName(), peerNetworkID))
}

// validateUplinkRouterAddresses checks that each uplink router address that config sets or changes is in the
// uplink's allocation space, is free, and is in the project's uplink IP quota.
func (n *ovn) validateUplinkRouterAddresses(config map[string]string, p *api.Project, uplink *api.Network) error {
	// A single member inserts the network record as created before it creates the network, so use the
	// state of the local member.
	node, found := n.nodes[n.state.DB.Cluster.GetNodeID()]
	created := found && db.NetworkStateToAPIStatus(node.State) == api.NetworkStatusCreated

	changedKeys := make([]string, 0, 2)
	addedKeys := make(map[string]bool, 2)
	for _, key := range []string{ovnVolatileUplinkIPv4, ovnVolatileUplinkIPv6} {
		if config[key] == "" {
			continue
		}

		// The stored address of a created network passed these checks when it was set.
		if created && config[key] == n.config[key] {
			continue
		}

		changedKeys = append(changedKeys, key)

		// An address adds to the project's count when it does not replace an address of a created network.
		addedKeys[key] = !created || n.config[key] == ""
	}

	if len(changedKeys) == 0 {
		return nil
	}

	ipv4QuotaAvailable := true
	ipv6QuotaAvailable := true

	if addedKeys[ovnVolatileUplinkIPv4] || addedKeys[ovnVolatileUplinkIPv6] {
		var err error

		ipv4QuotaAvailable, ipv6QuotaAvailable, err = n.uplinkRouterIPQuotaAvailable(p, uplink.Name)
		if err != nil {
			return err
		}
	}

	subnetsInUse, err := n.getExternalSubnetInUse(uplink.Name)
	if err != nil {
		return err
	}

	gatewaysInUse, err := ovnUplinkGatewayUsage(uplink)
	if err != nil {
		return err
	}

	subnetsInUse = append(subnetsInUse, gatewaysInUse...)

	for _, key := range changedKeys {
		uplinkIP := net.ParseIP(config[key])
		if uplinkIP == nil {
			return fmt.Errorf("Invalid uplink IP %q in %q", config[key], key)
		}

		keyPrefix := "ipv6"
		quotaAvailable := ipv6QuotaAvailable
		if uplinkIP.To4() != nil {
			keyPrefix = "ipv4"
			quotaAvailable = ipv4QuotaAvailable
		}

		if addedKeys[key] && !quotaAvailable {
			return fmt.Errorf("Project quota for uplink IPs on network %q is exhausted", uplink.Name)
		}

		err = ovnUplinkContainsRouterIP(uplink, keyPrefix, uplinkIP)
		if err != nil {
			return err
		}

		uplinkIPNet, err := ParseIPToNet(uplinkIP.String())
		if err != nil {
			return fmt.Errorf("Failed parsing %q: %w", key, err)
		}

		for _, usage := range subnetsInUse {
			// The network can share its router address with its own forwards and load balancers.
			if usage.networkProject == n.project && usage.networkName == n.name {
				continue
			}

			if SubnetContains(&usage.subnet, uplinkIPNet) || SubnetContains(uplinkIPNet, &usage.subnet) {
				// The error does not name the user of the address, which can be in a different project.
				return fmt.Errorf("Uplink IP %q overlaps with the uplink gateway or another network or NIC", uplinkIP.String())
			}
		}
	}

	return nil
}

// uplinkRouterIPQuotaAvailable checks if the project has quota available to add an uplink router address to this
// network, and does not count the addresses of this network.
func (n *ovn) uplinkRouterIPQuotaAvailable(p *api.Project, uplinkName string) (ipv4QuotaAvailable bool, ipv6QuotaAvailable bool, err error) {
	err = n.state.DB.Cluster.Transaction(n.state.ShutdownCtx, func(ctx context.Context, tx *db.ClusterTx) error {
		projectNetworks, err := tx.GetCreatedNetworksByProject(ctx, n.project)
		if err != nil {
			return fmt.Errorf("Failed loading networks of project %q: %w", n.project, err)
		}

		// The network record can have the added addresses before the network is created.
		delete(projectNetworks, n.id)

		ipv4QuotaAvailable, ipv6QuotaAvailable, err = n.projectUplinkIPQuotaAvailable(ctx, tx, p, uplinkName, projectNetworks)

		return err
	})
	if err != nil {
		return false, false, err
	}

	return ipv4QuotaAvailable, ipv6QuotaAvailable, nil
}

// ovnUplinkContainsRouterIP checks that routerIP is in the uplink's OVN ranges when set, otherwise in the uplink
// subnet, for the address family of keyPrefix.
func ovnUplinkContainsRouterIP(uplink *api.Network, keyPrefix string, routerIP net.IP) error {
	rangeKey := keyPrefix + ".ovn.ranges"

	if uplink.Config[rangeKey] != "" {
		uplinkRanges, err := shared.ParseIPRanges(uplink.Config[rangeKey])
		if err != nil {
			return fmt.Errorf("Failed parsing %s: %w", rangeKey, err)
		}

		for _, uplinkRange := range uplinkRanges {
			if uplinkRange.ContainsIP(routerIP) {
				return nil
			}
		}

		return fmt.Errorf("Uplink IP %q not within allowed ranges specified by uplink network", routerIP.String())
	}

	// A bridge uplink has its subnet in the address key and a physical uplink has it in the gateway key.
	for _, subnetKey := range []string{keyPrefix + ".address", keyPrefix + ".gateway"} {
		if uplink.Config[subnetKey] == "" {
			continue
		}

		_, uplinkSubnet, err := net.ParseCIDR(uplink.Config[subnetKey])
		if err != nil {
			return fmt.Errorf("Failed parsing uplink %q: %w", subnetKey, err)
		}

		if !SubnetContainsIP(uplinkSubnet, routerIP) {
			return fmt.Errorf("Uplink IP %q not within the uplink network subnet", routerIP.String())
		}

		return nil
	}

	return fmt.Errorf("Uplink IP %q cannot be used because the uplink network has no %s subnet", routerIP.String(), keyPrefix)
}

// getUplinkGatewayUsage returns information about usage of external subnets by the uplink's gateways.
func (n *ovn) getUplinkGatewayUsage() ([]externalSubnetUsage, error) {
	var uplinkNetwork *api.Network
	var err error

	uplinkName := n.config["network"]
	if uplinkName == "" {
		return nil, fmt.Errorf(`OVN network %q is missing "network" config option`, n.name)
	}

	err = n.state.DB.Cluster.Transaction(context.TODO(), func(ctx context.Context, tx *db.ClusterTx) error {
		_, uplinkNetwork, _, err = tx.GetNetworkInAnyState(ctx, api.ProjectDefaultName, uplinkName)
		return err
	})
	if err != nil {
		return nil, fmt.Errorf("Failed loading uplink network: %w", err)
	}

	if uplinkNetwork == nil {
		return nil, errors.New("Failed loading uplink network")
	}

	return ovnUplinkGatewayUsage(uplinkNetwork)
}

// ovnUplinkGatewayUsage returns the external subnet usage of the gateways of the given uplink network.
func ovnUplinkGatewayUsage(uplinkNetwork *api.Network) ([]externalSubnetUsage, error) {
	uplinkPhysicalIP4GatewayKey := "ipv4.gateway"        // Uses CIDR notation.
	uplinkPhysicalIP6GatewayKey := "ipv6.gateway"        // Uses CIDR notation.
	uplinkBridgeIP4AddrKey := "ipv4.address"             // Uses CIDR notation.
	uplinkBridgeIP6AddrKey := "ipv6.address"             // Uses CIDR notation.
	uplinkBridgeIP4DHCPGatewayKey := "ipv4.dhcp.gateway" // Uses bare IP.

	subnetsInUse := make([]externalSubnetUsage, 0, 5)

	// Parse IPs in CIDR notation and record usage.
	for _, key := range []string{uplinkPhysicalIP4GatewayKey, uplinkPhysicalIP6GatewayKey, uplinkBridgeIP4AddrKey, uplinkBridgeIP6AddrKey} {
		if uplinkNetwork.Config[key] != "" {
			bareIP, _, _ := strings.Cut(uplinkNetwork.Config[key], "/")

			ipToParse := bareIP + "/32"
			if strings.Contains(bareIP, ":") {
				ipToParse = bareIP + "/128"
			}

			ipNet, err := ParseIPCIDRToNet(ipToParse)
			if err != nil {
				return nil, fmt.Errorf("Failed parsing IP address: %w", err)
			}

			subnetsInUse = append(subnetsInUse, externalSubnetUsage{
				subnet:         *ipNet,
				networkProject: uplinkNetwork.Project,
				networkName:    uplinkNetwork.Name,
				usageType:      subnetUsageGateway,
			})
		}
	}

	// Parse ipv4.dhcp.gateway as bare IP and record usage.
	if uplinkNetwork.Config[uplinkBridgeIP4DHCPGatewayKey] != "" {
		ipNet, err := ParseIPToNet(uplinkNetwork.Config[uplinkBridgeIP4DHCPGatewayKey])
		if err != nil {
			return nil, fmt.Errorf("Failed parsing IP address: %w", err)
		}

		subnetsInUse = append(subnetsInUse, externalSubnetUsage{
			subnet:         *ipNet,
			networkProject: uplinkNetwork.Project,
			networkName:    uplinkNetwork.Name,
			usageType:      subnetUsageGateway,
		})
	}

	return subnetsInUse, nil
}

// setupUplinkPort initialises the uplink connection. Returns the derived ovnUplinkVars settings used
// during the initial creation of the logical network.
func (n *ovn) setupUplinkPort(routerMAC net.HardwareAddr) (*ovnUplinkVars, error) {
	// Uplink network must be in default project.
	uplinkNet, err := LoadByName(n.state, api.ProjectDefaultName, n.config["network"])
	if err != nil {
		return nil, fmt.Errorf("Failed loading uplink network %q: %w", n.config["network"], err)
	}

	switch uplinkNet.Type() {
	case "bridge":
		return n.setupUplinkPortBridge(uplinkNet, routerMAC)
	case "physical":
		return n.setupUplinkPortPhysical(uplinkNet, routerMAC)
	}

	return nil, fmt.Errorf("Failed setting up uplink port, network type %q unsupported as OVN uplink", uplinkNet.Type())
}

// setupUplinkPortBridge allocates external IPs on the uplink bridge.
// Returns the derived ovnUplinkVars settings.
func (n *ovn) setupUplinkPortBridge(uplinkNet Network, routerMAC net.HardwareAddr) (*ovnUplinkVars, error) {
	bridgeNet, ok := uplinkNet.(*bridge)
	if !ok {
		return nil, errors.New("Network is not bridge type")
	}

	err := bridgeNet.checkClusterWideMACSafe(bridgeNet.config)
	if err != nil {
		return nil, fmt.Errorf("Network %q is not suitable for use as OVN uplink: %w", bridgeNet.name, err)
	}

	v, err := n.allocateUplinkPortIPs(uplinkNet, routerMAC)
	if err != nil {
		return nil, fmt.Errorf("Failed allocating uplink port IPs on network %q: %w", uplinkNet.Name(), err)
	}

	return v, nil
}

// setupUplinkPortPhysical allocates external IPs on the uplink network.
// Returns the derived ovnUplinkVars settings.
func (n *ovn) setupUplinkPortPhysical(uplinkNet Network, routerMAC net.HardwareAddr) (*ovnUplinkVars, error) {
	v, err := n.allocateUplinkPortIPs(uplinkNet, routerMAC)
	if err != nil {
		return nil, fmt.Errorf("Failed allocating uplink port IPs on network %q: %w", uplinkNet.Name(), err)
	}

	return v, nil
}

// allocateUplinkPortIPs attempts to find a free IP in the uplink network's OVN ranges and then stores it in
// ovnVolatileUplinkIPv4 and ovnVolatileUplinkIPv6 config keys on this network. Returns ovnUplinkVars settings.
func (n *ovn) allocateUplinkPortIPs(uplinkNet Network, routerMAC net.HardwareAddr) (*ovnUplinkVars, error) {
	v := &ovnUplinkVars{}

	uplinkNetConf := uplinkNet.Config()

	// Uplink derived settings.
	v.extSwitchProviderName = uplinkNet.Name()

	// Detect uplink gateway setting.
	uplinkIPv4CIDR := uplinkNetConf["ipv4.address"]
	if uplinkIPv4CIDR == "" {
		uplinkIPv4CIDR = uplinkNetConf["ipv4.gateway"]
	}

	uplinkIPv6CIDR := uplinkNetConf["ipv6.address"]
	if uplinkIPv6CIDR == "" {
		uplinkIPv6CIDR = uplinkNetConf["ipv6.gateway"]
	}

	// Optional uplink values.
	uplinkIPv4, uplinkIPv4Net, err := net.ParseCIDR(uplinkIPv4CIDR)
	if err == nil {
		v.dnsIPv4 = []net.IP{uplinkIPv4}
		v.routerExtGwIPv4 = uplinkIPv4
	}

	uplinkIPv6, uplinkIPv6Net, err := net.ParseCIDR(uplinkIPv6CIDR)
	if err == nil {
		v.dnsIPv6 = []net.IP{uplinkIPv6}
		v.routerExtGwIPv6 = uplinkIPv6
	}

	// Detect optional DNS server list.
	if uplinkNetConf["dns.nameservers"] != "" {
		// Reset nameservers.
		v.dnsIPv4 = nil
		v.dnsIPv6 = nil

		nsList := shared.SplitNTrimSpace(uplinkNetConf["dns.nameservers"], ",", -1, false)
		for _, ns := range nsList {
			nsIP := net.ParseIP(ns)
			if nsIP == nil {
				return nil, errors.New("Invalid uplink nameserver")
			}

			if nsIP.To4() == nil {
				v.dnsIPv6 = append(v.dnsIPv6, nsIP)
			} else {
				v.dnsIPv4 = append(v.dnsIPv4, nsIP)
			}
		}
	}

	// Parse existing allocated IPs for this network on the uplink network (if not set yet, will be nil).
	routerExtPortIPv4 := net.ParseIP(n.config[ovnVolatileUplinkIPv4])
	routerExtPortIPv6 := net.ParseIP(n.config[ovnVolatileUplinkIPv6])

	// Get project's config.
	var p *api.Project
	var ipv4QuotaAvailable bool
	var ipv6QuotaAvailable bool

	err = n.state.DB.Cluster.Transaction(n.state.ShutdownCtx, func(ctx context.Context, tx *db.ClusterTx) error {
		dbProject, err := dbCluster.GetProject(ctx, tx.Tx(), n.project)
		if err != nil {
			return err
		}

		p, err = dbProject.ToAPI(ctx, tx.Tx())
		if err != nil {
			return err
		}

		// Check if we have quota available for the addresses we want to allocate for the new network.
		ipv4QuotaAvailable, ipv6QuotaAvailable, err = n.projectUplinkIPQuotaAvailable(ctx, tx, p, uplinkNet.Name(), nil)
		return err
	})
	if err != nil {
		return nil, err
	}

	allocatingIPV4 := uplinkIPv4Net != nil && routerExtPortIPv4 == nil
	allocatingIPV6 := uplinkIPv6Net != nil && routerExtPortIPv6 == nil

	// A quota check result is only relevant if we intent to allocate an IP fot that quota's protocol.
	if allocatingIPV4 && !ipv4QuotaAvailable || allocatingIPV6 && !ipv6QuotaAvailable {
		return nil, fmt.Errorf("Project quota for uplink IPs on network %q is exhausted", uplinkNet.Name())
	}

	// Decide whether we need to allocate new IP(s) and go to the expense of retrieving all allocated IPs.
	if (allocatingIPV4) || (allocatingIPV6) {
		err := n.state.DB.Cluster.Transaction(context.TODO(), func(ctx context.Context, tx *db.ClusterTx) error {
			allAllocatedIPv4, allAllocatedIPv6, err := n.uplinkAllAllocatedIPs(ctx, tx, uplinkNet.Name())
			if err != nil {
				return fmt.Errorf("Failed getting all allocated IPs for uplink: %w", err)
			}

			if allocatingIPV4 {
				if uplinkNetConf["ipv4.ovn.ranges"] == "" {
					return errors.New(`Missing required "ipv4.ovn.ranges" config key on uplink network`)
				}

				dhcpSubnet := uplinkNet.DHCPv4Subnet()
				allowedNets := []*net.IPNet{}

				if dhcpSubnet != nil {
					allowedNets = append(allowedNets, dhcpSubnet)
				} else {
					allowedNets = append(allowedNets, uplinkIPv4Net)
				}

				ipRanges, err := shared.ParseIPRanges(uplinkNetConf["ipv4.ovn.ranges"], allowedNets...)
				if err != nil {
					return fmt.Errorf("Failed parsing uplink IPv4 OVN ranges: %w", err)
				}

				routerExtPortIPv4, err = n.uplinkAllocateIP(ipRanges, allAllocatedIPv4)
				if err != nil {
					return fmt.Errorf("Failed allocating uplink IPv4 address: %w", err)
				}

				n.config[ovnVolatileUplinkIPv4] = routerExtPortIPv4.String()
			}

			if allocatingIPV6 {
				// If IPv6 OVN ranges are specified by the uplink, allocate from them.
				if uplinkNetConf["ipv6.ovn.ranges"] != "" {
					dhcpSubnet := uplinkNet.DHCPv6Subnet()
					allowedNets := []*net.IPNet{}

					if dhcpSubnet != nil {
						allowedNets = append(allowedNets, dhcpSubnet)
					} else {
						allowedNets = append(allowedNets, uplinkIPv6Net)
					}

					ipRanges, err := shared.ParseIPRanges(uplinkNetConf["ipv6.ovn.ranges"], allowedNets...)
					if err != nil {
						return fmt.Errorf("Failed parsing uplink IPv6 OVN ranges: %w", err)
					}

					routerExtPortIPv6, err = n.uplinkAllocateIP(ipRanges, allAllocatedIPv6)
					if err != nil {
						return fmt.Errorf("Failed allocating uplink IPv6 address: %w", err)
					}
				} else {
					// Otherwise use EUI64 derived from MAC address.
					routerExtPortIPv6, err = eui64.ParseMAC(uplinkIPv6Net.IP, routerMAC)
					if err != nil {
						return err
					}
				}

				n.config[ovnVolatileUplinkIPv6] = routerExtPortIPv6.String()
			}

			err = tx.UpdateNetwork(ctx, n.project, n.name, n.description, n.config)
			if err != nil {
				return fmt.Errorf("Failed saving allocated uplink network IPs: %w", err)
			}

			return nil
		})
		if err != nil {
			return nil, err
		}
	}

	// Configure variables needed to configure OVN router.
	if uplinkIPv4Net != nil && routerExtPortIPv4 != nil {
		routerExtPortIPv4Net := &net.IPNet{
			Mask: uplinkIPv4Net.Mask,
			IP:   routerExtPortIPv4,
		}

		v.routerExtPortIPv4Net = routerExtPortIPv4Net.String()
	}

	if uplinkIPv6Net != nil {
		routerExtPortIPv6Net := &net.IPNet{
			Mask: uplinkIPv6Net.Mask,
			IP:   routerExtPortIPv6,
		}

		v.routerExtPortIPv6Net = routerExtPortIPv6Net.String()
	}

	return v, nil
}

// uplinkAllAllocatedIPs gets a list of all IPv4 and IPv6 addresses allocated to OVN networks connected to uplink.
func (n *ovn) uplinkAllAllocatedIPs(ctx context.Context, tx *db.ClusterTx, uplinkNetName string) (v4IPs []net.IP, v6IPs []net.IP, err error) {
	// Get all managed networks across all projects.
	projectNetworks, err := tx.GetCreatedNetworks(ctx)
	if err != nil {
		return nil, nil, fmt.Errorf("Failed loading all networks: %w", err)
	}

	for _, networks := range projectNetworks {
		for _, netInfo := range networks {
			if netInfo.Type != "ovn" || netInfo.Config["network"] != uplinkNetName {
				continue
			}

			for _, k := range []string{ovnVolatileUplinkIPv4, ovnVolatileUplinkIPv6} {
				if netInfo.Config[k] != "" {
					ip := net.ParseIP(netInfo.Config[k])
					if ip != nil {
						if ip.To4() != nil {
							v4IPs = append(v4IPs, ip)
						} else {
							v6IPs = append(v6IPs, ip)
						}
					}
				}
			}
		}
	}

	return v4IPs, v6IPs, nil
}

// uplinkAllocateIP allocates a free IP from one of the IP ranges.
func (n *ovn) uplinkAllocateIP(ipRanges []*shared.IPRange, allAllocated []net.IP) (net.IP, error) {
	for _, ipRange := range ipRanges {
		inc := big.NewInt(1)

		// Convert IPs in range to native representations to allow incrementing and comparison.
		startIP := ipRange.Start.To4()
		if startIP == nil {
			startIP = ipRange.Start.To16()
		}

		endIP := ipRange.End.To4()
		if endIP == nil {
			endIP = ipRange.End.To16()
		}

		startBig := big.NewInt(0)
		startBig.SetBytes(startIP)
		endBig := big.NewInt(0)
		endBig.SetBytes(endIP)

		// Iterate through IPs in range, return the first unallocated one found.
		for startBig.Cmp(endBig) <= 0 {
			ip := net.IP(startBig.Bytes())

			// Check IP is not already allocated.
			freeIP := true
			if slices.ContainsFunc(allAllocated, ip.Equal) {
				freeIP = false
			}

			if !freeIP {
				startBig.Add(startBig, inc)
				continue
			}

			return ip, nil
		}
	}

	return nil, errors.New("No free IPs available")
}

// startUplinkPort performs any network start up logic needed to connect the uplink connection to OVN.
func (n *ovn) startUplinkPort() error {
	// Uplink network must be in default project.
	uplinkNet, err := LoadByName(n.state, api.ProjectDefaultName, n.config["network"])
	if err != nil {
		return fmt.Errorf("Failed loading uplink network %q: %w", n.config["network"], err)
	}

	// Lock uplink network so that if multiple OVN networks are trying to connect to the same uplink we don't
	// race each other setting up the connection.
	unlock, err := locking.Lock(context.TODO(), n.uplinkOperationLockName(uplinkNet))
	if err != nil {
		return err
	}

	defer unlock()

	switch uplinkNet.Type() {
	case "bridge":
		return n.startUplinkPortBridge(uplinkNet)
	case "physical":
		return n.startUplinkPortPhysical(uplinkNet)
	}

	return fmt.Errorf("Failed starting uplink port, network type %q unsupported as OVN uplink", uplinkNet.Type())
}

// uplinkOperationLockName returns the lock name to use for operations on the uplink network.
func (n *ovn) uplinkOperationLockName(uplinkNet Network) string {
	return "network.ovn." + uplinkNet.Name()
}

// uplinkPortBridgeVars returns the uplink port bridge variables needed for port start/stop.
func (n *ovn) uplinkPortBridgeVars(uplinkNet Network) *ovnUplinkPortBridgeVars {
	ovsBridge := "lxdovn" + strconv.FormatInt(uplinkNet.ID(), 10)

	return &ovnUplinkPortBridgeVars{
		ovsBridge: ovsBridge,
		uplinkEnd: ovsBridge + "a",
		ovsEnd:    ovsBridge + "b",
	}
}

// startUplinkPortBridge creates veth pair (if doesn't exist), creates OVS bridge (if doesn't exist) and
// connects veth pair to uplink bridge and OVS bridge.
func (n *ovn) startUplinkPortBridge(uplinkNet Network) error {
	if uplinkNet.Config()["bridge.driver"] != "openvswitch" {
		return n.startUplinkPortBridgeNative(uplinkNet, uplinkNet.Name())
	}

	return n.startUplinkPortBridgeOVS(uplinkNet, uplinkNet.Name())
}

// startUplinkPortBridgeNative connects an OVN logical router to an uplink native bridge.
func (n *ovn) startUplinkPortBridgeNative(uplinkNet Network, bridgeDevice string) error {
	// Do this after gaining lock so that on failure we revert before release locking.
	revert := revert.New()
	defer revert.Fail()

	// If uplink is a native bridge, then use a separate OVS bridge with veth pair connection to native bridge.
	vars := n.uplinkPortBridgeVars(uplinkNet)

	// Create veth pair if needed.
	if !InterfaceExists(vars.uplinkEnd) && !InterfaceExists(vars.ovsEnd) {
		veth := &ip.Veth{
			Name: vars.uplinkEnd,
			Peer: ip.Link{
				Name: vars.ovsEnd,
			},
		}

		err := veth.Add()
		if err != nil {
			return fmt.Errorf("Failed creating the uplink veth interfaces %q and %q: %w", vars.uplinkEnd, vars.ovsEnd, err)
		}

		revert.Add(func() { _ = veth.Delete() })
	}

	// Ensure that the veth interfaces inherit the uplink bridge's MTU (which the OVS bridge also inherits).
	uplinkNetConfig := uplinkNet.Config()

	// Uplink may have type "bridge" or "physical"
	uplinkNetMTU, hasBridgeMTU := uplinkNetConfig["bridge.mtu"]
	if !hasBridgeMTU {
		uplinkNetMTU = uplinkNetConfig["mtu"]
	}

	if uplinkNetMTU != "" {
		mtu, err := strconv.ParseUint(uplinkNetMTU, 10, 32)
		if err != nil {
			return fmt.Errorf("Invalid uplink MTU %q: %w", uplinkNetMTU, err)
		}

		uplinkEndLink := &ip.Link{Name: vars.uplinkEnd}
		err = uplinkEndLink.SetMTU(uint32(mtu))
		if err != nil {
			return fmt.Errorf("Failed setting MTU %q on %q: %w", uplinkNetMTU, uplinkEndLink.Name, err)
		}

		ovsEndLink := &ip.Link{Name: vars.ovsEnd}
		err = ovsEndLink.SetMTU(uint32(mtu))
		if err != nil {
			return fmt.Errorf("Failed setting MTU %q on %q: %w", uplinkNetMTU, ovsEndLink.Name, err)
		}
	}

	// Ensure correct sysctls are set on uplink veth interfaces to avoid getting IPv6 link-local addresses.
	if shared.PathExists("/proc/sys/net/ipv6") {
		for _, iface := range []string{vars.uplinkEnd, vars.ovsEnd} {
			err := util.SysctlSet(fmt.Sprintf("net/ipv6/conf/%s/disable_ipv6", iface), "1")
			if err != nil {
				return fmt.Errorf("Failed disabling IPv6 on uplink veth interface %q: %w", iface, err)
			}

			err = util.SysctlSet(fmt.Sprintf("net/ipv6/conf/%s/forwarding", iface), "0")
			if err != nil {
				return fmt.Errorf("Failed disabling IPv6 forwarding on uplink veth interface %q: %w", iface, err)
			}
		}
	}

	// Connect uplink end of veth pair to uplink bridge and bring up.
	link := &ip.Link{Name: vars.uplinkEnd}
	err := link.SetMaster(bridgeDevice)
	if err != nil {
		return fmt.Errorf("Failed connecting uplink veth interface %q to uplink bridge %q: %w", vars.uplinkEnd, bridgeDevice, err)
	}

	link = &ip.Link{Name: vars.uplinkEnd}
	err = link.SetUp()
	if err != nil {
		return fmt.Errorf("Failed bringing up uplink veth interface %q: %w", vars.uplinkEnd, err)
	}

	// Add VLAN filter entry to the uplink end of the veth interface.
	if uplinkNetConfig["vlan"] != "" {
		err = link.BridgeVLANAdd(uplinkNetConfig["vlan"], true, true, false)
		if err != nil {
			return fmt.Errorf("Failed configuring VLAN for uplink veth interface %q: %w", vars.uplinkEnd, err)
		}
	}

	// Ensure uplink OVS end veth interface is up.
	link = &ip.Link{Name: vars.ovsEnd}
	err = link.SetUp()
	if err != nil {
		return fmt.Errorf("Failed bringing up uplink veth interface %q: %w", vars.ovsEnd, err)
	}

	// Create uplink OVS bridge if needed.
	ovs := openvswitch.NewOVS()
	err = ovs.BridgeAdd(vars.ovsBridge, true, nil, 0)
	if err != nil {
		return fmt.Errorf("Failed creating uplink OVS bridge %q: %w", vars.ovsBridge, err)
	}

	// Connect OVS end veth interface to OVS bridge.
	err = ovs.BridgePortAdd(vars.ovsBridge, vars.ovsEnd, true)
	if err != nil {
		return fmt.Errorf("Failed connecting uplink veth interface %q to uplink OVS bridge %q: %w", vars.ovsEnd, vars.ovsBridge, err)
	}

	// Associate OVS bridge to logical OVN provider.
	err = ovs.OVNBridgeMappingAdd(vars.ovsBridge, uplinkNet.Name())
	if err != nil {
		return fmt.Errorf("Failed associating uplink OVS bridge %q to OVN provider %q: %w", vars.ovsBridge, uplinkNet.Name(), err)
	}

	// Attempt to learn uplink MAC.
	n.pingOVNRouter()

	revert.Success()
	return nil
}

// startUplinkPortBridgeOVS connects an OVN logical router to an uplink OVS bridge.
func (n *ovn) startUplinkPortBridgeOVS(uplinkNet Network, bridgeDevice string) error {
	// Do this after gaining lock so that on failure we revert before release locking.
	revert := revert.New()
	defer revert.Fail()

	// If uplink is an openvswitch bridge, have OVN logical provider connect directly to it.
	ovs := openvswitch.NewOVS()
	err := ovs.OVNBridgeMappingAdd(bridgeDevice, uplinkNet.Name())
	if err != nil {
		return fmt.Errorf("Failed associating uplink OVS bridge %q to OVN provider %q: %w", bridgeDevice, uplinkNet.Name(), err)
	}

	// Attempt to learn uplink MAC.
	n.pingOVNRouter()

	revert.Success()
	return nil
}

// pingOVNRouter pings the OVN router's external IP addresses to attempt to trigger MAC learning on uplink.
// This is to work around a bug in some versions of OVN.
func (n *ovn) pingOVNRouter() {
	var ips []net.IP

	for _, key := range []string{ovnVolatileUplinkIPv4, ovnVolatileUplinkIPv6} {
		ip := net.ParseIP(n.config[key])
		if ip != nil {
			ips = append(ips, ip)
		}
	}

	for i := range ips {
		ip := ips[i] // Local var

		// Now that the OVN router is connected to the uplink bridge, attempt to ping the OVN
		// router's external IPv6 from the LXD host running the uplink bridge in an attempt to trigger the
		// OVN router to learn the uplink gateway's MAC address. This is to work around a bug in
		// older versions of OVN that meant that the OVN router would not attempt to learn the external
		// uplink IPv6 gateway MAC address when using SNAT, meaning that external IPv6 connectivity
		// wouldn't work until the next router advertisement was sent (which could be several minutes).
		// By pinging the OVN router's external IP this will trigger an NDP request from the uplink bridge
		// which will cause the OVN router to learn its MAC address.
		go func() {
			var err error

			// Try several attempts as it can take a few seconds for the network to come up.
			for range 5 {
				err = pingIP(context.TODO(), ip)
				if err == nil {
					n.logger.Debug("OVN router external IP address reachable", logger.Ctx{"ip": ip.String()})
					return
				}

				time.Sleep(time.Second)
			}

			// We would expect this on a chassis node that isn't the active router gateway, it doesn't
			// always indicate a problem.
			n.logger.Debug("OVN router external IP address unreachable", logger.Ctx{"ip": ip.String(), "err": err})
		}()
	}
}

// startUplinkPortPhysical creates OVS bridge (if doesn't exist) and connects uplink interface to the OVS bridge.
func (n *ovn) startUplinkPortPhysical(uplinkNet Network) error {
	// Do this after gaining lock so that on failure we revert before release locking.
	revert := revert.New()
	defer revert.Fail()

	uplinkConfig := uplinkNet.Config()
	uplinkHostName := GetHostDevice(uplinkConfig["parent"], uplinkConfig["vlan"])

	if !InterfaceExists(uplinkHostName) {
		return fmt.Errorf("Uplink network %q is not started (interface %q is missing)", uplinkNet.Name(), uplinkHostName)
	}

	// Detect if uplink interface is a native bridge.
	if IsNativeBridge(uplinkHostName) {
		return n.startUplinkPortBridgeNative(uplinkNet, uplinkHostName)
	}

	// Handle case where uplink interface is bridge and VLAN is specified.
	if IsNativeBridge(uplinkConfig["parent"]) && uplinkConfig["vlan"] != "" {
		return n.startUplinkPortBridgeNative(uplinkNet, uplinkConfig["parent"])
	}

	// Detect if uplink interface is a OVS bridge.
	ovs := openvswitch.NewOVS()
	isOVSBridge, _ := ovs.BridgeExists(uplinkHostName)
	if isOVSBridge {
		return n.startUplinkPortBridgeOVS(uplinkNet, uplinkHostName)
	}

	// If uplink is a normal physical interface, then use a separate OVS bridge and connect uplink to it.
	vars := n.uplinkPortBridgeVars(uplinkNet)

	// Check no global unicast IPs defined on uplink, as that may indicate it is in use by another application.
	addresses, _, err := InterfaceStatus(uplinkHostName)
	if err != nil {
		return fmt.Errorf("Failed getting interface status for %q: %w", uplinkHostName, err)
	}

	if len(addresses) > 0 {
		return fmt.Errorf("Cannot start network as uplink network interface %q has one or more IP addresses configured on it", uplinkHostName)
	}

	// Ensure correct sysctls are set on uplink interface to avoid getting IPv6 link-local addresses.
	err = util.SysctlSet(fmt.Sprintf("net/ipv6/conf/%s/disable_ipv6", uplinkHostName), "1")
	if err != nil {
		return fmt.Errorf("Failed disabling IPv6 on uplink interface %q: %w", uplinkHostName, err)
	}

	err = util.SysctlSet(fmt.Sprintf("net/ipv6/conf/%s/forwarding", uplinkHostName), "0")
	if err != nil {
		return fmt.Errorf("Failed disabling IPv6 forwarding on uplink interface %q: %w", uplinkHostName, err)
	}

	// Create uplink OVS bridge if needed.
	err = ovs.BridgeAdd(vars.ovsBridge, true, nil, 0)
	if err != nil {
		return fmt.Errorf("Failed creating uplink OVS bridge %q: %w", vars.ovsBridge, err)
	}

	// Connect OVS end veth interface to OVS bridge.
	err = ovs.BridgePortAdd(vars.ovsBridge, uplinkHostName, true)
	if err != nil {
		return fmt.Errorf("Failed connecting uplink interface %q to uplink OVS bridge %q: %w", uplinkHostName, vars.ovsBridge, err)
	}

	// Associate OVS bridge to logical OVN provider.
	err = ovs.OVNBridgeMappingAdd(vars.ovsBridge, uplinkNet.Name())
	if err != nil {
		return fmt.Errorf("Failed associating uplink OVS bridge %q to OVN provider %q: %w", vars.ovsBridge, uplinkNet.Name(), err)
	}

	// Bring uplink interface up.
	link := &ip.Link{Name: uplinkHostName}
	err = link.SetUp()
	if err != nil {
		return fmt.Errorf("Failed bringing up uplink interface %q: %w", uplinkHostName, err)
	}

	// Attempt to learn uplink MAC.
	n.pingOVNRouter()

	revert.Success()
	return nil
}

// checkUplinkUse checks if uplink network is used by another OVN network.
func (n *ovn) checkUplinkUse() (bool, error) {
	// Get all managed networks across all projects.
	var err error
	var projectNetworks map[string]map[int64]api.Network

	err = n.state.DB.Cluster.Transaction(context.TODO(), func(ctx context.Context, tx *db.ClusterTx) error {
		projectNetworks, err = tx.GetCreatedNetworks(ctx)
		return err
	})
	if err != nil {
		return false, fmt.Errorf("Failed loading all networks: %w", err)
	}

	for projectName, networks := range projectNetworks {
		for _, network := range networks {
			if (projectName == n.project && network.Name == n.name) || network.Type != "ovn" {
				continue // Ignore our own DB record or non OVN networks.
			}

			// Check if another network is using our uplink.
			if network.Config["network"] == n.config["network"] {
				return true, nil
			}
		}
	}

	return false, nil
}

// deleteUplinkPort deletes the uplink connection.
func (n *ovn) deleteUplinkPort() error {
	// Uplink network must be in default project.
	if n.config["network"] != "" {
		uplinkNet, err := LoadByName(n.state, api.ProjectDefaultName, n.config["network"])
		if err != nil {
			return fmt.Errorf("Failed loading uplink network %q: %w", n.config["network"], err)
		}

		// Lock uplink network so we don't race each other networks using the OVS uplink bridge.
		unlock, err := locking.Lock(context.TODO(), n.uplinkOperationLockName(uplinkNet))
		if err != nil {
			return err
		}

		defer unlock()

		switch uplinkNet.Type() {
		case "bridge":
			return n.deleteUplinkPortBridge(uplinkNet)
		case "physical":
			return n.deleteUplinkPortPhysical(uplinkNet)
		}

		return fmt.Errorf("Failed deleting uplink port, network type %q unsupported as OVN uplink", uplinkNet.Type())
	}

	return nil
}

// deleteUplinkPortBridge disconnects the uplink port from the bridge and performs any cleanup.
func (n *ovn) deleteUplinkPortBridge(uplinkNet Network) error {
	if uplinkNet.Config()["bridge.driver"] != "openvswitch" {
		return n.deleteUplinkPortBridgeNative(uplinkNet)
	}

	return n.deleteUplinkPortBridgeOVS(uplinkNet, uplinkNet.Name())
}

// deleteUplinkPortBridge deletes uplink OVS bridge, OVN bridge mappings and veth interfaces if not in use.
func (n *ovn) deleteUplinkPortBridgeNative(uplinkNet Network) error {
	// Check OVS uplink bridge exists, if it does, check whether the uplink network is in use.
	removeVeths := false
	vars := n.uplinkPortBridgeVars(uplinkNet)
	if InterfaceExists(vars.ovsBridge) {
		uplinkUsed, err := n.checkUplinkUse()
		if err != nil {
			return err
		}

		// Remove OVS bridge if the uplink network isn't used by any other OVN networks.
		if !uplinkUsed {
			removeVeths = true

			ovs := openvswitch.NewOVS()
			err = ovs.OVNBridgeMappingDelete(vars.ovsBridge, uplinkNet.Name())
			if err != nil {
				return err
			}

			err = ovs.BridgeDelete(vars.ovsBridge)
			if err != nil {
				return err
			}
		}
	} else {
		removeVeths = true // Remove the veths if OVS bridge already gone.
	}

	// Remove the veth interfaces if they exist.
	if removeVeths {
		if InterfaceExists(vars.uplinkEnd) {
			link := &ip.Link{Name: vars.uplinkEnd}
			err := link.Delete()
			if err != nil {
				return fmt.Errorf("Failed deleting the uplink veth interface %q: %w", vars.uplinkEnd, err)
			}
		}

		if InterfaceExists(vars.ovsEnd) {
			link := &ip.Link{Name: vars.ovsEnd}
			err := link.Delete()
			if err != nil {
				return fmt.Errorf("Failed deleting the uplink veth interface %q: %w", vars.ovsEnd, err)
			}
		}
	}

	return nil
}

// deleteUplinkPortBridge deletes OVN bridge mappings if not in use.
func (n *ovn) deleteUplinkPortBridgeOVS(uplinkNet Network, ovsBridge string) error {
	uplinkUsed, err := n.checkUplinkUse()
	if err != nil {
		return err
	}

	// Remove uplink OVS bridge mapping if not in use by other OVN networks.
	if !uplinkUsed {
		ovs := openvswitch.NewOVS()
		err = ovs.OVNBridgeMappingDelete(ovsBridge, uplinkNet.Name())
		if err != nil {
			return err
		}
	}

	return nil
}

// deleteUplinkPortPhysical deletes uplink OVS bridge and OVN bridge mappings if not in use.
func (n *ovn) deleteUplinkPortPhysical(uplinkNet Network) error {
	uplinkConfig := uplinkNet.Config()
	uplinkHostName := GetHostDevice(uplinkConfig["parent"], uplinkConfig["vlan"])

	// Detect if uplink interface is a native bridge.
	if IsNativeBridge(uplinkHostName) || (IsNativeBridge(uplinkConfig["parent"]) && uplinkConfig["vlan"] != "") {
		return n.deleteUplinkPortBridgeNative(uplinkNet)
	}

	// Detect if uplink interface is a OVS bridge.
	ovs := openvswitch.NewOVS()
	isOVSBridge, _ := ovs.BridgeExists(uplinkHostName)
	if isOVSBridge {
		return n.deleteUplinkPortBridgeOVS(uplinkNet, uplinkHostName)
	}

	// Otherwise if uplink is normal physical interface, attempt cleanup of OVS bridge.

	// Check OVS uplink bridge exists, if it does, check whether the uplink network is in use.
	releaseIF := false
	vars := n.uplinkPortBridgeVars(uplinkNet)
	if InterfaceExists(vars.ovsBridge) {
		uplinkUsed, err := n.checkUplinkUse()
		if err != nil {
			return err
		}

		// Remove OVS bridge if the uplink network isn't used by any other OVN networks.
		if !uplinkUsed {
			releaseIF = true

			ovs := openvswitch.NewOVS()
			err = ovs.OVNBridgeMappingDelete(vars.ovsBridge, uplinkNet.Name())
			if err != nil {
				return err
			}

			err = ovs.BridgeDelete(vars.ovsBridge)
			if err != nil {
				return err
			}
		}
	} else {
		releaseIF = true // Bring uplink interface down if not needed.
	}

	// Bring down uplink interface if not used and exists.
	if releaseIF && InterfaceExists(uplinkHostName) {
		link := &ip.Link{Name: uplinkHostName}
		err := link.SetDown()
		if err != nil {
			return fmt.Errorf("Failed bringing down uplink interface %q: %w", uplinkHostName, err)
		}
	}

	return nil
}

// FillConfig fills requested config with any default values.
func (n *ovn) FillConfig(config map[string]string) error {
	if config["ipv4.address"] == "" {
		config["ipv4.address"] = "auto"
	}

	if config["ipv6.address"] == "" {
		content, err := os.ReadFile("/proc/sys/net/ipv6/conf/default/disable_ipv6")
		if err == nil && string(content) == "0\n" {
			config["ipv6.address"] = "auto"
		}
	}

	// Now replace any "auto" keys with generated values.
	err := n.populateAutoConfig(config)
	if err != nil {
		return fmt.Errorf("Failed generating auto config: %w", err)
	}

	return nil
}

// populateAutoConfig replaces "auto" in config with generated values.
func (n *ovn) populateAutoConfig(config map[string]string) error {
	changedConfig := false

	if config["ipv4.address"] == "auto" {
		subnet, err := randomSubnetV4()
		if err != nil {
			return err
		}

		config["ipv4.address"] = subnet

		if config["ipv4.nat"] == "" {
			config["ipv4.nat"] = "true"
		}

		changedConfig = true
	}

	if config["ipv6.address"] == "auto" {
		subnet, err := randomSubnetV6()
		if err != nil {
			return err
		}

		config["ipv6.address"] = subnet

		if config["ipv6.nat"] == "" {
			config["ipv6.nat"] = "true"
		}

		changedConfig = true
	}

	// Re-validate config if changed.
	if changedConfig && n.state != nil {
		return n.Validate(config)
	}

	return nil
}

// Create sets up network in OVN Northbound database.
func (n *ovn) Create(clientType request.ClientType) error {
	n.logger.Debug("Create", logger.Ctx{"clientType": clientType, "config": n.config})

	// We only need to setup the OVN Northbound database once, not on every clustered node.
	if clientType == request.ClientTypeNormal {
		err := n.setup(false)
		if err != nil {
			return err
		}
	}

	return nil
}

// validateUplinkNetwork checks if uplink network is allowed, and if empty string is supplied then tries to select
// an uplink network from the allowedUplinkNetworks() list if there is only one allowed network.
// Returns chosen uplink network name to use.
func (n *ovn) validateUplinkNetwork(ctx context.Context, tx *db.ClusterTx, p *api.Project, uplinkNetworkName string) (string, error) {
	allowedUplinkNetworks, err := AllowedUplinkNetworks(ctx, tx, p.Config)
	if err != nil {
		return "", err
	}

	if uplinkNetworkName != "" {
		if !slices.Contains(allowedUplinkNetworks, uplinkNetworkName) {
			return "", fmt.Errorf(`Option "network" value %q is not one of the allowed uplink networks in project`, uplinkNetworkName)
		}

		return uplinkNetworkName, nil
	}

	allowedNetworkCount := len(allowedUplinkNetworks)

	switch allowedNetworkCount {
	case 0:
		return "", errors.New(`No allowed uplink networks in project`)
	case 1:
		// If there is only one allowed uplink network then use it if not specified by user.
		return allowedUplinkNetworks[0], nil
	}

	return "", errors.New(`Option "network" is required`)
}

// getDHCPv4Reservations returns a list of DHCP IPv4 reservations for this network.
func (n *ovn) getDHCPv4Reservations() ([]shared.IPRange, error) {
	routerIntPortIPv4, ipv4Net, err := n.parseRouterIntPortIPv4Net()
	if err != nil {
		return nil, fmt.Errorf("Failed parsing router's internal port IPv4 Net for DHCP reservation: %w", err)
	}

	var dhcpReserveIPv4s []shared.IPRange

	if routerIntPortIPv4 != nil {
		if n.config["ipv4.dhcp.ranges"] == "" {
			dhcpReserveIPv4s = []shared.IPRange{{Start: routerIntPortIPv4}}
		} else {
			allowedNets := []*net.IPNet{n.DHCPv4Subnet()}
			dhcpRanges, err := shared.ParseIPRanges(n.config["ipv4.dhcp.ranges"], allowedNets...)
			if err != nil {
				return nil, err
			}

			// Get the list of IP ranges that are "outside" of the "ipv4.dhcp.ranges".
			// This is needed because we want to write these IPs into the "exclude_ips"
			// field on the OVN network to prevent DHCP from using them.
			reservedIPs, err := complementRangesIP4(dhcpRanges, ipv4Net)
			if err != nil {
				return nil, err
			}

			dhcpReserveIPv4s = append(dhcpReserveIPv4s, reservedIPs...)

			// Add the router IP in the reserved IP list, if it is not there yet.
			if !ipInRanges(routerIntPortIPv4.To4(), dhcpReserveIPv4s) {
				dhcpReserveIPv4s = append(dhcpReserveIPv4s, shared.IPRange{Start: routerIntPortIPv4})
			}
		}
	}

	return dhcpReserveIPv4s, nil
}

func (n *ovn) setup(update bool) error {
	// If we are in mock mode, just no-op.
	if n.state.OS.MockMode {
		return nil
	}

	n.logger.Debug("Setting up network")

	revert := revert.New()
	defer revert.Fail()

	client, err := openvswitch.NewOVN(n.state.GlobalConfig.NetworkOVNNorthboundConnection(), n.state.GlobalConfig.NetworkOVNSSL)
	if err != nil {
		return fmt.Errorf("Failed getting OVN client: %w", err)
	}

	var routerExtPortIPv4, routerExtPortIPv6 net.IP
	var routerExtPortIPv4Net, routerExtPortIPv6Net *net.IPNet

	// Record updated config so we can store back into DB and n.config variable.
	updatedConfig := make(map[string]string)

	// Load the project to get uplink network restrictions.
	var p *api.Project
	var projectID int64
	var uplinkNetwork string

	err = n.state.DB.Cluster.Transaction(context.TODO(), func(ctx context.Context, tx *db.ClusterTx) error {
		project, err := dbCluster.GetProject(ctx, tx.Tx(), n.project)
		if err != nil {
			return err
		}

		projectID = int64(project.ID)

		p, err = project.ToAPI(ctx, tx.Tx())
		if err != nil {
			return err
		}

		// Check project restrictions and get uplink network to use.
		uplinkNetwork, err = n.validateUplinkNetwork(ctx, tx, p, n.config["network"])
		if err != nil {
			return fmt.Errorf("Failed loading network restrictions from project %q: %w", n.project, err)
		}

		return nil
	})
	if err != nil {
		return err
	}

	// Ensure automatically selected uplink network is saved into "network" key.
	if uplinkNetwork != n.config["network"] {
		updatedConfig["network"] = uplinkNetwork
	}

	// Get bridge MTU to use.
	bridgeMTU := n.getBridgeMTU()
	if bridgeMTU == 0 {
		// If no manual bridge MTU specified, derive it from the underlay network.
		bridgeMTU, err = n.getOptimalBridgeMTU()
		if err != nil {
			return fmt.Errorf("Failed getting optimal bridge MTU: %w", err)
		}

		// Save to config so the value can be read by instances connecting to network.
		updatedConfig["bridge.mtu"] = strconv.FormatUint(uint64(bridgeMTU), 10)
	}

	// Get a list of all reserved IPv4 addresses that must not be used by the network's DHCP.
	dhcpReserveIPv4s, err := n.getDHCPv4Reservations()
	if err != nil {
		return fmt.Errorf("Failed getting DHCPv4 IP reservations: %w", err)
	}

	// Apply any config dynamically generated to the current config and store back to DB in single transaction.
	if len(updatedConfig) > 0 {
		maps.Copy(n.config, updatedConfig)

		err := n.state.DB.Cluster.Transaction(context.TODO(), func(ctx context.Context, tx *db.ClusterTx) error {
			err = tx.UpdateNetwork(ctx, n.project, n.name, n.description, n.config)
			if err != nil {
				return fmt.Errorf("Failed saving updated network config: %w", err)
			}

			return nil
		})
		if err != nil {
			return err
		}
	}

	// Get router MAC address.
	routerMAC, err := n.getRouterMAC()
	if err != nil {
		return err
	}

	// Get router MAC address on the uplink network.
	routerExtMAC, err := n.getRouterExtMAC(p)
	if err != nil {
		return err
	}

	// Setup uplink port (do this first to check uplink is suitable).
	uplinkNet, err := n.setupUplinkPort(routerExtMAC)
	if err != nil {
		return err
	}

	// Parse router IP config.
	if uplinkNet.routerExtPortIPv4Net != "" {
		routerExtPortIPv4, routerExtPortIPv4Net, err = net.ParseCIDR(uplinkNet.routerExtPortIPv4Net)
		if err != nil {
			return fmt.Errorf("Failed parsing router's external uplink port IPv4 Net: %w", err)
		}
	}

	if uplinkNet.routerExtPortIPv6Net != "" {
		routerExtPortIPv6, routerExtPortIPv6Net, err = net.ParseCIDR(uplinkNet.routerExtPortIPv6Net)
		if err != nil {
			return fmt.Errorf("Failed parsing router's external uplink port IPv6 Net: %w", err)
		}
	}

	routerIntPortIPv4, routerIntPortIPv4Net, err := n.parseRouterIntPortIPv4Net()
	if err != nil {
		return fmt.Errorf("Failed parsing router's internal port IPv4 Net: %w", err)
	}

	routerIntPortIPv6, routerIntPortIPv6Net, err := n.parseRouterIntPortIPv6Net()
	if err != nil {
		return fmt.Errorf("Failed parsing router's internal port IPv6 Net: %w", err)
	}

	// Create chassis group.
	err = client.ChassisGroupAdd(n.getChassisGroupName(), update)
	if err != nil {
		return err
	}

	if !update {
		revert.Add(func() { _ = client.ChassisGroupDelete(n.getChassisGroupName()) })
	}

	// Create logical router.
	err = client.LogicalRouterAdd(n.getRouterName(), update)
	if err != nil {
		return fmt.Errorf("Failed adding router: %w", err)
	}

	if !update {
		revert.Add(func() { _ = client.LogicalRouterDelete(n.getRouterName()) })
	}

	// Configure logical router.

	// Generate external router port IPs (in CIDR format).
	extRouterIPs := []*net.IPNet{}
	if routerExtPortIPv4Net != nil {
		extRouterIPs = append(extRouterIPs, &net.IPNet{
			IP:   routerExtPortIPv4,
			Mask: routerExtPortIPv4Net.Mask,
		})
	}

	if routerExtPortIPv6Net != nil {
		extRouterIPs = append(extRouterIPs, &net.IPNet{
			IP:   routerExtPortIPv6,
			Mask: routerExtPortIPv6Net.Mask,
		})
	}

	if len(extRouterIPs) > 0 {
		err = client.LogicalSwitchAdd(n.getExtSwitchName(), update)
		if err != nil {
			return fmt.Errorf("Failed adding external switch: %w", err)
		}

		if !update {
			revert.Add(func() { _ = client.LogicalSwitchDelete(n.getExtSwitchName()) })
		}

		// Create external router port.
		err = client.LogicalRouterPortAdd(n.getRouterName(), n.getRouterExtPortName(), routerExtMAC, bridgeMTU, extRouterIPs, update)
		if err != nil {
			return fmt.Errorf("Failed adding external router port: %w", err)
		}

		if !update {
			revert.Add(func() { _ = client.LogicalRouterPortDelete(n.getRouterExtPortName()) })
		}

		// Associate external router port to chassis group.
		err = client.LogicalRouterPortLinkChassisGroup(n.getRouterExtPortName(), n.getChassisGroupName())
		if err != nil {
			return fmt.Errorf("Failed linking external router port to chassis group: %w", err)
		}

		// Create external switch port and link to router port.
		err = client.LogicalSwitchPortAdd(n.getExtSwitchName(), n.getExtSwitchRouterPortName(), nil, update)
		if err != nil {
			return fmt.Errorf("Failed adding external switch router port: %w", err)
		}

		if !update {
			revert.Add(func() { _ = client.LogicalSwitchPortDelete(n.getExtSwitchRouterPortName()) })
		}

		err = client.LogicalSwitchPortLinkRouter(n.getExtSwitchRouterPortName(), n.getRouterExtPortName())
		if err != nil {
			return fmt.Errorf("Failed linking external router port to external switch port: %w", err)
		}

		// Create external switch port and link to external provider network.
		err = client.LogicalSwitchPortAdd(n.getExtSwitchName(), n.getExtSwitchProviderPortName(), nil, update)
		if err != nil {
			return fmt.Errorf("Failed adding external switch provider port: %w", err)
		}

		if !update {
			revert.Add(func() { _ = client.LogicalSwitchPortDelete(n.getExtSwitchProviderPortName()) })
		}

		err = client.LogicalSwitchPortLinkProviderNetwork(n.getExtSwitchProviderPortName(), uplinkNet.extSwitchProviderName)
		if err != nil {
			return fmt.Errorf("Failed linking external switch provider port to external provider network: %w", err)
		}

		// Remove any existing SNAT rules on update. As currently these are only defined from the network
		// config rather than from any instance NIC config, so we can re-create the active config below.
		if update {
			err = client.LogicalRouterSNATDeleteAll(n.getRouterName())
			if err != nil {
				return fmt.Errorf("Failed removing existing router SNAT rules: %w", err)
			}
		}

		// Add SNAT rules.
		if shared.IsTrue(n.config["ipv4.nat"]) && routerIntPortIPv4Net != nil && routerExtPortIPv4 != nil {
			snatIP := routerExtPortIPv4

			if n.config["ipv4.nat.address"] != "" {
				snatIP = net.ParseIP(n.config["ipv4.nat.address"])
				if snatIP == nil {
					return fmt.Errorf("Failed parsing %q", "ipv4.nat.address")
				}
			}

			err = client.LogicalRouterSNATAdd(n.getRouterName(), routerIntPortIPv4Net, snatIP, update)
			if err != nil {
				return fmt.Errorf("Failed adding router IPv4 SNAT rule: %w", err)
			}
		}

		if shared.IsTrue(n.config["ipv6.nat"]) && routerIntPortIPv6Net != nil && routerExtPortIPv6 != nil {
			snatIP := routerExtPortIPv6

			if n.config["ipv6.nat.address"] != "" {
				snatIP = net.ParseIP(n.config["ipv6.nat.address"])
				if snatIP == nil {
					return fmt.Errorf("Failed parsing %q", "ipv6.nat.address")
				}
			}

			err = client.LogicalRouterSNATAdd(n.getRouterName(), routerIntPortIPv6Net, snatIP, update)
			if err != nil {
				return fmt.Errorf("Failed adding router IPv6 SNAT rule: %w", err)
			}
		}

		// Clear default routes (if existing) and re-apply based on current config.
		defaultIPv4Route := net.IPNet{IP: net.IPv4zero, Mask: net.CIDRMask(0, 32)}
		defaultIPv6Route := net.IPNet{IP: net.IPv6zero, Mask: net.CIDRMask(0, 128)}
		deleteRoutes := []openvswitch.OVNRouterRoute{
			{Prefix: defaultIPv4Route, Port: n.getRouterExtPortName()},
			{Prefix: defaultIPv6Route, Port: n.getRouterExtPortName()},
		}

		if routerIntPortIPv4Net != nil && shared.IsFalseOrEmpty(n.config["ipv4.l3only"]) {
			deleteRoutes = append(deleteRoutes, openvswitch.OVNRouterRoute{Prefix: *routerIntPortIPv4Net, Discard: true})
		}

		if routerIntPortIPv6Net != nil && shared.IsFalseOrEmpty(n.config["ipv6.l3only"]) {
			deleteRoutes = append(deleteRoutes, openvswitch.OVNRouterRoute{Prefix: *routerIntPortIPv6Net, Discard: true})
		}

		defaultRoutes := n.routerBaseRoutes(routerIntPortIPv4Net, routerIntPortIPv6Net, uplinkNet.routerExtGwIPv4, uplinkNet.routerExtGwIPv6)

		if len(deleteRoutes) > 0 {
			err = client.LogicalRouterRouteDelete(n.getRouterName(), deleteRoutes...)
			if err != nil {
				return fmt.Errorf("Failed removing default routes: %w", err)
			}
		}

		// Don't replace the routes of running NICs for the same prefixes, such as a NIC routing the default
		// route through an instance. They are restored when the NIC's routes are removed.
		if update && len(defaultRoutes) > 0 {
			existingRoutes, err := client.LogicalRouterRoutes(n.getRouterName())
			if err != nil {
				return fmt.Errorf("Failed getting static routes: %w", err)
			}

			defaultRoutes = ovnRoutesNotRouted(defaultRoutes, existingRoutes)
		}

		if len(defaultRoutes) > 0 {
			err = client.LogicalRouterRouteAdd(n.getRouterName(), update, defaultRoutes...)
			if err != nil {
				return fmt.Errorf("Failed adding default routes: %w", err)
			}
		}
	}

	// Gather internal router port IPs (in CIDR format).
	intRouterIPs := []*net.IPNet{}
	intSubnets := []net.IPNet{}

	if routerIntPortIPv4Net != nil {
		intRouterIPNet := &net.IPNet{
			IP:   routerIntPortIPv4,
			Mask: routerIntPortIPv4Net.Mask,
		}

		// In l3only mode the router's internal IP has a /32 mask instead of the internal subnet's mask.
		if shared.IsTrue(n.config["ipv4.l3only"]) {
			intRouterIPNet.Mask = net.CIDRMask(32, 32)
		}

		intRouterIPs = append(intRouterIPs, intRouterIPNet)
		intSubnets = append(intSubnets, *routerIntPortIPv4Net)
	}

	if routerIntPortIPv6Net != nil {
		intRouterIPNet := &net.IPNet{
			IP:   routerIntPortIPv6,
			Mask: routerIntPortIPv6Net.Mask,
		}

		// In l3only mode the router's internal IP has a /128 mask instead of the internal subnet's mask.
		if shared.IsTrue(n.config["ipv6.l3only"]) {
			intRouterIPNet.Mask = net.CIDRMask(128, 128)
		}

		intRouterIPs = append(intRouterIPs, intRouterIPNet)
		intSubnets = append(intSubnets, *routerIntPortIPv6Net)
	}

	if len(intRouterIPs) <= 0 {
		return errors.New("No internal IPs defined for network router")
	}

	// Create internal logical switch if not updating.
	err = client.LogicalSwitchAdd(n.getIntSwitchName(), update)
	if err != nil {
		return fmt.Errorf("Failed adding internal switch: %w", err)
	}

	if !update {
		revert.Add(func() { _ = client.LogicalSwitchDelete(n.getIntSwitchName()) })
	}

	// Setup IP allocation config on logical switch.
	err = client.LogicalSwitchSetIPAllocation(n.getIntSwitchName(), &openvswitch.OVNIPAllocationOpts{
		PrefixIPv4:  routerIntPortIPv4Net,
		PrefixIPv6:  routerIntPortIPv6Net,
		ExcludeIPv4: dhcpReserveIPv4s,
	})
	if err != nil {
		return fmt.Errorf("Failed setting IP allocation settings on internal switch: %w", err)
	}

	// Create internal switch address sets and add subnets to address set.
	if update {
		err = client.AddressSetAdd(acl.OVNIntSwitchPortGroupAddressSetPrefix(n.ID()), intSubnets...)
		if err != nil {
			return fmt.Errorf("Failed adding internal subnet address set entries: %w", err)
		}
	} else {
		err = client.AddressSetCreate(acl.OVNIntSwitchPortGroupAddressSetPrefix(n.ID()), intSubnets...)
		if err != nil {
			return fmt.Errorf("Failed creating internal subnet address set entries: %w", err)
		}

		revert.Add(func() { _ = client.AddressSetDelete(acl.OVNIntSwitchPortGroupAddressSetPrefix(n.ID())) })
	}

	// Apply router security policy.
	err = n.logicalRouterPolicySetup(client)
	if err != nil {
		return fmt.Errorf("Failed applying router security policy: %w", err)
	}

	// Create internal router port.
	err = client.LogicalRouterPortAdd(n.getRouterName(), n.getRouterIntPortName(), routerMAC, bridgeMTU, intRouterIPs, update)
	if err != nil {
		return fmt.Errorf("Failed adding internal router port: %w", err)
	}

	if !update {
		revert.Add(func() { _ = client.LogicalRouterPortDelete(n.getRouterIntPortName()) })
	}

	// Configure DHCP option sets.
	var dhcpv4UUID, dhcpv6UUID openvswitch.OVNDHCPOptionsUUID
	dhcpV4Subnet := n.DHCPv4Subnet()
	dhcpV6Subnet := n.DHCPv6Subnet()

	if update {
		// Find first existing DHCP options set for IPv4 and IPv6 and update them instead of adding sets.
		existingOpts, err := client.LogicalSwitchDHCPOptionsGet(n.getIntSwitchName())
		if err != nil {
			return fmt.Errorf("Failed getting existing DHCP settings for internal switch: %w", err)
		}

		// DHCP option records to delete if DHCP is being disabled.
		var deleteDHCPRecords []openvswitch.OVNDHCPOptionsUUID

		for _, existingOpt := range existingOpts {
			if existingOpt.CIDR.IP.To4() == nil {
				if dhcpv6UUID == "" {
					dhcpv6UUID = existingOpt.UUID

					if dhcpV6Subnet == nil {
						deleteDHCPRecords = append(deleteDHCPRecords, dhcpv6UUID)
					}
				}
			} else {
				if dhcpv4UUID == "" {
					dhcpv4UUID = existingOpt.UUID

					if dhcpV4Subnet == nil {
						deleteDHCPRecords = append(deleteDHCPRecords, dhcpv4UUID)
					}
				}
			}
		}

		if len(deleteDHCPRecords) > 0 {
			err = client.LogicalSwitchDHCPOptionsDelete(n.getIntSwitchName(), deleteDHCPRecords...)
			if err != nil {
				return fmt.Errorf("Failed deleting existing DHCP settings for internal switch: %w", err)
			}
		}
	}

	// Create DHCPv4 options for internal switch.
	if dhcpV4Subnet != nil {
		// In l3only mode we configure the DHCPv4 server to request the instances use a /32 subnet mask.
		var dhcpV4Netmask string
		if shared.IsTrue(n.config["ipv4.l3only"]) {
			dhcpV4Netmask = "255.255.255.255"
		}

		err = client.LogicalSwitchDHCPv4OptionsSet(n.getIntSwitchName(), dhcpv4UUID, dhcpV4Subnet, &openvswitch.OVNDHCPv4Opts{
			ServerID:           routerIntPortIPv4,
			ServerMAC:          routerMAC,
			Router:             routerIntPortIPv4,
			RecursiveDNSServer: uplinkNet.dnsIPv4,
			DomainName:         n.getDomainName(),
			LeaseTime:          time.Hour * 1,
			MTU:                bridgeMTU,
			Netmask:            dhcpV4Netmask,
		})
		if err != nil {
			return fmt.Errorf("Failed adding DHCPv4 settings for internal switch: %w", err)
		}
	}

	// Create DHCPv6 options for internal switch.
	if dhcpV6Subnet != nil {
		err = client.LogicalSwitchDHCPv6OptionsSet(n.getIntSwitchName(), dhcpv6UUID, dhcpV6Subnet, &openvswitch.OVNDHCPv6Opts{
			ServerID:           routerMAC,
			RecursiveDNSServer: uplinkNet.dnsIPv6,
			DNSSearchList:      n.getDNSSearchList(),
		})
		if err != nil {
			return fmt.Errorf("Failed adding DHCPv6 settings for internal switch: %w", err)
		}
	}

	// Set IPv6 router advertisement settings.
	if routerIntPortIPv6Net != nil {
		adressMode := openvswitch.OVNIPv6AddressModeSLAAC
		if dhcpV6Subnet != nil {
			adressMode = openvswitch.OVNIPv6AddressModeDHCPStateless
			if shared.IsTrue(n.config["ipv6.dhcp.stateful"]) {
				adressMode = openvswitch.OVNIPv6AddressModeDHCPStateful
			}
		}

		var recursiveDNSServer net.IP
		if len(uplinkNet.dnsIPv6) > 0 {
			recursiveDNSServer = uplinkNet.dnsIPv6[0] // OVN only supports 1 RA DNS server.
		}

		err = client.LogicalRouterPortSetIPv6Advertisements(n.getRouterIntPortName(), &openvswitch.OVNIPv6RAOpts{
			AddressMode:        adressMode,
			SendPeriodic:       true,
			DNSSearchList:      n.getDNSSearchList(),
			RecursiveDNSServer: recursiveDNSServer,
			MTU:                bridgeMTU,

			// Keep these low until we support DNS search domains via DHCPv4, as otherwise RA DNSSL
			// won't take effect until advert after DHCPv4 has run on instance.
			MinInterval: time.Second * 30,
			MaxInterval: time.Minute * 1,
		})
		if err != nil {
			return fmt.Errorf("Failed setting internal router port IPv6 advertisement settings: %w", err)
		}
	} else {
		err = client.LogicalRouterPortDeleteIPv6Advertisements(n.getRouterIntPortName())
		if err != nil {
			return fmt.Errorf("Failed removing internal router port IPv6 advertisement settings: %w", err)
		}
	}

	// Create internal switch port and link to router port.
	err = client.LogicalSwitchPortAdd(n.getIntSwitchName(), n.getIntSwitchRouterPortName(), nil, update)
	if err != nil {
		return fmt.Errorf("Failed adding internal switch router port: %w", err)
	}

	if !update {
		revert.Add(func() { _ = client.LogicalSwitchPortDelete(n.getIntSwitchRouterPortName()) })
	}

	err = client.LogicalSwitchPortLinkRouter(n.getIntSwitchRouterPortName(), n.getRouterIntPortName())
	if err != nil {
		return fmt.Errorf("Failed linking internal router port to internal switch port: %w", err)
	}

	// Apply baseline ACL rules to internal logical switch.
	err = acl.OVNApplyNetworkBaselineRules(client, n.getIntSwitchName(), n.getIntSwitchRouterPortName(), intRouterIPs, append(uplinkNet.dnsIPv4, uplinkNet.dnsIPv6...))
	if err != nil {
		return fmt.Errorf("Failed applying baseline ACL rules to internal switch: %w", err)
	}

	// Create network port group if needed.
	err = n.ensureNetworkPortGroup(projectID)
	if err != nil {
		return fmt.Errorf("Failed setting up network port group: %w", err)
	}

	// Ensure any network assigned security ACL port groups are created ready for instance NICs to use.
	securityACLS := shared.SplitNTrimSpace(n.config["security.acls"], ",", -1, true)
	if len(securityACLS) > 0 {
		var aclNameIDs map[string]int64

		err := n.state.DB.Cluster.Transaction(context.TODO(), func(ctx context.Context, tx *db.ClusterTx) error {
			var err error

			// Get map of ACL names to DB IDs (used for generating OVN port group names).
			aclNameIDs, err = tx.GetNetworkACLIDsByNames(ctx, n.Project())

			return err
		})
		if err != nil {
			return fmt.Errorf("Failed getting network ACL IDs for security ACL setup: %w", err)
		}

		// Request our network is setup with the specified ACLs.
		aclNets := map[string]acl.NetworkACLUsage{
			n.Name(): {Name: n.Name(), Type: n.Type(), ID: n.ID(), Config: n.Config()},
		}

		cleanup, err := acl.OVNEnsureACLs(context.TODO(), n.state, n.logger, client, n.Project(), aclNameIDs, aclNets, securityACLS, false)
		if err != nil {
			return fmt.Errorf("Failed ensuring security ACLs are configured in OVN for network: %w", err)
		}

		revert.Add(cleanup)
	}

	revert.Success()
	return nil
}

// logicalRouterPolicySetup applies the security policy to the logical router (clearing any existing policies).
// Optionally excludePeers takes a list of peer network IDs to exclude from the router policy. This is useful
// when removing a peer connection as it allows the security policy to be removed from OVN for that peer before the
// peer connection has been removed from the database.
func (n *ovn) logicalRouterPolicySetup(client *openvswitch.OVN, excludePeers ...int64) error {
	extRouterPort := n.getRouterExtPortName()
	intRouterPort := n.getRouterIntPortName()
	addrSetPrefix := acl.OVNIntSwitchPortGroupAddressSetPrefix(n.ID())

	policies := []openvswitch.OVNRouterPolicy{
		{
			// Allow IPv6 packets arriving from internal router port with valid source address.
			Priority: ovnRouterPolicyPeerAllowPriority,
			Match:    fmt.Sprintf(`(inport == "%s" && ip6 && ip6.src == $%s_ip6)`, intRouterPort, addrSetPrefix),
			Action:   "allow",
		},
		{
			// Allow IPv4 packets arriving from internal router port with valid source address.
			Priority: ovnRouterPolicyPeerAllowPriority,
			Match:    fmt.Sprintf(`(inport == "%s" && ip4 && ip4.src == $%s_ip4)`, intRouterPort, addrSetPrefix),
			Action:   "allow",
		},
		{
			// Drop all other traffic arriving from internal router port.
			// This prevents packets with a source address that is not valid to be dropped, and ensures
			// that we can use the internal address set in ACL rules and trust that this represents all
			// possible routed traffic from the internal network.
			Priority: ovnRouterPolicyPeerDropPriority,
			Match:    fmt.Sprintf(`(inport == "%s")`, intRouterPort),
			Action:   "drop",
		},
	}

	// Add rules to drop inbound traffic arriving on external uplink port with an internal source address.
	// This prevents spoofing of the internal address set that ACL rules (@internal/@external) rely on.
	dropPolicies, err := ovnUplinkSpoofingDropPolicies(client, extRouterPort, addrSetPrefix, "")
	if err != nil {
		return err
	}

	policies = append(policies, dropPolicies...)

	// Add rules to drop inbound traffic arriving on external uplink port from peer connection addresses.
	// This prevents source address spoofing of peer connection routes from the external network, which in
	// turn allows us to use the peer connection's address set for referencing traffic from the peer in ACL.
	err = n.forPeers(func(targetOVNNet *ovn) error {
		if slices.Contains(excludePeers, targetOVNNet.ID()) {
			return nil // Don't setup rules for this peer network connection.
		}

		targetAddrSetPrefix := acl.OVNIntSwitchPortGroupAddressSetPrefix(targetOVNNet.ID())

		// Associate the rules with the local peering port so we can identify them later if needed.
		comment := n.getLogicalRouterPeerPortName(targetOVNNet.ID())
		dropPolicies, err := ovnUplinkSpoofingDropPolicies(client, extRouterPort, targetAddrSetPrefix, " // "+string(comment))
		if err != nil {
			return err
		}

		policies = append(policies, dropPolicies...)

		return nil
	})
	if err != nil {
		return err
	}

	return client.LogicalRouterPolicyApply(n.getRouterName(), policies...)
}

// ovnUplinkSpoofingDropPolicies returns the router policies dropping traffic that arrives on the uplink port with
// a source address in the given address sets. An IP family is skipped if its address set contains a default route
// (e.g. from a NIC routing 0.0.0.0/0 to an instance acting as a gateway), as the address set then contains every
// address and the policy would drop all traffic arriving from the uplink.
func ovnUplinkSpoofingDropPolicies(client *openvswitch.OVN, extRouterPort openvswitch.OVNRouterPort, addrSetPrefix openvswitch.OVNAddressSet, comment string) ([]openvswitch.OVNRouterPolicy, error) {
	policies := make([]openvswitch.OVNRouterPolicy, 0, 2)
	for _, family := range []struct {
		version     uint
		defaultCIDR string
	}{
		{version: 6, defaultCIDR: "::/0"},
		{version: 4, defaultCIDR: "0.0.0.0/0"},
	} {
		addresses, err := client.AddressSetAddresses(addrSetPrefix, family.version)
		if err != nil {
			return nil, fmt.Errorf("Failed getting address set %q entries: %w", fmt.Sprintf("%s_ip%d", addrSetPrefix, family.version), err)
		}

		if slices.Contains(addresses, family.defaultCIDR) {
			continue
		}

		policies = append(policies, openvswitch.OVNRouterPolicy{
			Priority: ovnRouterPolicyPeerDropPriority,
			Match:    fmt.Sprintf(`(inport == "%s" && ip%d && ip%d.src == $%s_ip%d)%s`, extRouterPort, family.version, family.version, addrSetPrefix, family.version, comment),
			Action:   "drop",
		})
	}

	return policies, nil
}

// routerPoliciesRefresh re-applies the router policies of the network and its peers if any of the prefixes is a
// default route, as the uplink spoofing policies depend on whether the address set contains one.
func (n *ovn) routerPoliciesRefresh(client *openvswitch.OVN, prefixes []net.IPNet) error {
	hasDefaultRoute := slices.ContainsFunc(prefixes, func(prefix net.IPNet) bool {
		ones, _ := prefix.Mask.Size()
		return ones == 0
	})
	if !hasDefaultRoute {
		return nil
	}

	err := n.logicalRouterPolicySetup(client)
	if err != nil {
		return fmt.Errorf("Failed applying local router security policy: %w", err)
	}

	return n.forPeers(func(targetOVNNet *ovn) error {
		err := targetOVNNet.logicalRouterPolicySetup(client)
		if err != nil {
			return fmt.Errorf("Failed applying router security policy of peer network %q in project %q: %w", targetOVNNet.Name(), targetOVNNet.Project(), err)
		}

		return nil
	})
}

// RouterPolicySetup re-applies the security policies of the network's logical router.
func (n *ovn) RouterPolicySetup() error {
	client, err := openvswitch.NewOVN(n.state.GlobalConfig.NetworkOVNNorthboundConnection(), n.state.GlobalConfig.NetworkOVNSSL)
	if err != nil {
		return fmt.Errorf("Failed getting OVN client: %w", err)
	}

	return n.logicalRouterPolicySetup(client)
}

// ensureNetworkPortGroup ensures that the network level port group (used for classifying NICs connected to this
// network as internal) exists.
func (n *ovn) ensureNetworkPortGroup(projectID int64) error {
	client, err := openvswitch.NewOVN(n.state.GlobalConfig.NetworkOVNNorthboundConnection(), n.state.GlobalConfig.NetworkOVNSSL)
	if err != nil {
		return fmt.Errorf("Failed getting OVN client: %w", err)
	}

	// Create port group (if needed) for NICs to classify as internal.
	intPortGroupName := acl.OVNIntSwitchPortGroupName(n.ID())
	intPortGroupUUID, _, err := client.PortGroupInfo(intPortGroupName)
	if err != nil {
		return fmt.Errorf("Failed getting port group UUID for network %q setup: %w", n.Name(), err)
	}

	if intPortGroupUUID == "" {
		// Create internal port group and associate it with the logical switch, so that it will be
		// removed when the logical switch is removed.
		err = client.PortGroupAdd(projectID, intPortGroupName, "", n.getIntSwitchName())
		if err != nil {
			return fmt.Errorf("Failed creating port group %q for network %q setup: %w", intPortGroupName, n.Name(), err)
		}
	}

	return nil
}

// addChassisGroupEntry adds an entry for the local OVS chassis to the OVN logical network's chassis group.
// The chassis priority value is a stable-random value derived from chassis group name and node ID. This is so we
// don't end up using the same chassis for the primary uplink chassis for all OVN networks in a cluster.
func (n *ovn) addChassisGroupEntry() error {
	client, err := openvswitch.NewOVN(n.state.GlobalConfig.NetworkOVNNorthboundConnection(), n.state.GlobalConfig.NetworkOVNSSL)
	if err != nil {
		return fmt.Errorf("Failed getting OVN client: %w", err)
	}

	// Get local chassis ID for chassis group.
	ovs := openvswitch.NewOVS()
	chassisID, err := ovs.ChassisID()
	if err != nil {
		return fmt.Errorf("Failed getting OVS Chassis ID: %w", err)
	}

	// Seed the stable random number generator with the chassis group name.
	// This way each OVN network will have its own random seed, so that we don't end up using the same chassis
	// for the primary uplink chassis for all OVN networks in a cluster.
	chassisGroupName := n.getChassisGroupName()
	r, err := util.GetStableRandomGenerator(string(chassisGroupName))
	if err != nil {
		return fmt.Errorf("Failed generating stable random chassis group priority: %w", err)
	}

	// Get all members in cluster.
	ourMemberID := int(n.state.DB.Cluster.GetNodeID())
	var memberIDs []int
	err = n.state.DB.Cluster.Transaction(context.TODO(), func(ctx context.Context, tx *db.ClusterTx) error {
		members, err := tx.GetNodes(ctx)
		if err != nil {
			return fmt.Errorf("Failed getting cluster members for adding chassis group entry: %w", err)
		}

		for _, member := range members {
			memberIDs = append(memberIDs, int(member.ID))
		}

		return nil
	})
	if err != nil {
		return err
	}

	// Sort the nodes based on ID for stable priority generation.
	sort.Ints(memberIDs)

	// Generate a random priority from the seed for each node until we find a match for our node ID.
	// In this way the chassis priority for this node will be set to a per-node stable random value.
	var priority uint
	for _, memberID := range memberIDs {
		priority = uint(r.Intn(ovnChassisPriorityMax + 1))
		if memberID == ourMemberID {
			break
		}
	}

	err = client.ChassisGroupChassisAdd(chassisGroupName, chassisID, priority)
	if err != nil {
		return fmt.Errorf("Failed adding OVS chassis %q with priority %d to chassis group %q: %w", chassisID, priority, chassisGroupName, err)
	}

	n.logger.Debug("Chassis group entry added", logger.Ctx{"chassisGroup": chassisGroupName, "memberID": ourMemberID, "priority": priority})

	return nil
}

// deleteChassisGroupEntry deletes an entry for the local OVS chassis from the OVN logical network's chassis group.
func (n *ovn) deleteChassisGroupEntry() error {
	client, err := openvswitch.NewOVN(n.state.GlobalConfig.NetworkOVNNorthboundConnection(), n.state.GlobalConfig.NetworkOVNSSL)
	if err != nil {
		return fmt.Errorf("Failed getting OVN client: %w", err)
	}

	// Remove local chassis from chassis group.
	ovs := openvswitch.NewOVS()
	chassisID, err := ovs.ChassisID()
	if err != nil {
		return fmt.Errorf("Failed getting OVS Chassis ID: %w", err)
	}

	err = client.ChassisGroupChassisDelete(n.getChassisGroupName(), chassisID)
	if err != nil {
		return fmt.Errorf("Failed deleting OVS chassis %q from chassis group %q: %w", chassisID, n.getChassisGroupName(), err)
	}

	return nil
}

// Delete deletes a network.
func (n *ovn) Delete(clientType request.ClientType) error {
	n.logger.Debug("Delete", logger.Ctx{"clientType": clientType})

	err := n.Stop()
	if err != nil {
		return err
	}

	if clientType == request.ClientTypeNormal {
		client, err := openvswitch.NewOVN(n.state.GlobalConfig.NetworkOVNNorthboundConnection(), n.state.GlobalConfig.NetworkOVNSSL)
		if err != nil {
			return fmt.Errorf("Failed getting OVN client: %w", err)
		}

		err = client.LogicalRouterDelete(n.getRouterName())
		if err != nil {
			return err
		}

		err = client.LogicalSwitchDelete(n.getExtSwitchName())
		if err != nil {
			return err
		}

		err = client.LogicalSwitchDelete(n.getIntSwitchName())
		if err != nil {
			return err
		}

		err = client.AddressSetDelete(acl.OVNIntSwitchPortGroupAddressSetPrefix(n.ID()))
		if err != nil {
			return err
		}

		err = client.LogicalRouterPortDelete(n.getRouterExtPortName())
		if err != nil {
			return err
		}

		err = client.LogicalRouterPortDelete(n.getRouterIntPortName())
		if err != nil {
			return err
		}

		err = client.LogicalSwitchPortDelete(n.getExtSwitchRouterPortName())
		if err != nil {
			return err
		}

		err = client.LogicalSwitchPortDelete(n.getExtSwitchProviderPortName())
		if err != nil {
			return err
		}

		err = client.LogicalSwitchPortDelete(n.getIntSwitchRouterPortName())
		if err != nil {
			return err
		}

		// Must be done after logical router removal.
		err = client.ChassisGroupDelete(n.getChassisGroupName())
		if err != nil {
			return err
		}

		// Check for port groups that will become unused (and need deleting) as this network is deleted.
		securityACLs := shared.SplitNTrimSpace(n.config["security.acls"], ",", -1, true)
		if len(securityACLs) > 0 {
			err = acl.OVNPortGroupDeleteIfUnused(context.TODO(), n.state, n.logger, client, n.project, &api.Network{Name: n.name}, "")
			if err != nil {
				return fmt.Errorf("Failed removing unused OVN port groups: %w", err)
			}
		}

		// Delete any network forwards and load balancers.
		memberSpecific := false // OVN doesn't support per-member forwards.

		var forwardListenAddresses map[int64]string
		var loadBalancerListenAddresses map[int64]string

		err = n.state.DB.Cluster.Transaction(context.TODO(), func(ctx context.Context, tx *db.ClusterTx) error {
			forwardListenAddresses, err = tx.GetNetworkForwardListenAddresses(ctx, n.ID(), memberSpecific)
			if err != nil {
				return fmt.Errorf("Failed loading network forwards: %w", err)
			}

			loadBalancerListenAddresses, err = tx.GetNetworkLoadBalancerListenAddresses(ctx, n.ID(), memberSpecific)
			if err != nil {
				return fmt.Errorf("Failed loading network forwards: %w", err)
			}

			return nil
		})
		if err != nil {
			return err
		}

		loadBalancers := make([]openvswitch.OVNLoadBalancer, 0, len(forwardListenAddresses)+len(loadBalancerListenAddresses))
		for _, listenAddress := range forwardListenAddresses {
			loadBalancers = append(loadBalancers, n.getLoadBalancerName(listenAddress))
		}

		for _, listenAddress := range loadBalancerListenAddresses {
			loadBalancers = append(loadBalancers, n.getLoadBalancerName(listenAddress))
		}

		err = client.LoadBalancerDelete(loadBalancers...)
		if err != nil {
			return fmt.Errorf("Failed deleting network forwards and load balancers: %w", err)
		}
	}

	return n.delete()
}

// Rename renames a network.
func (n *ovn) Rename(newName string) error {
	n.logger.Debug("Rename", logger.Ctx{"newName": newName})

	// Rename common steps.
	err := n.rename(newName)
	if err != nil {
		return err
	}

	return nil
}

// chassisEnabled checks the cluster config to see if this particular
// member should act as an OVN chassis.
func (n *ovn) chassisEnabled(ctx context.Context, tx *db.ClusterTx) (bool, error) {
	// Get the member info.
	memberID := tx.GetNodeID()
	members, err := tx.GetNodes(ctx)
	if err != nil {
		return false, fmt.Errorf("Failed getting cluster members: %w", err)
	}

	// Determine whether to add ourselves as a chassis.
	// If no server has the role, enable the chassis, otherwise only
	// enable if the local server has the role.
	enableChassis := -1

	for _, member := range members {
		hasRole := slices.Contains(member.Roles, db.ClusterRoleOVNChassis)

		if hasRole {
			if member.ID == memberID {
				// Local node has the OVN chassis role, enable chassis.
				enableChassis = 1
				break
			}

			// Some other node has the OVN chassis role, don't enable.
			enableChassis = 0
		}
	}

	return enableChassis != 0, nil
}

// setupChassis ensures the chassis setup matches the given constraints.
// In case the chassis is enabled for the host, add a new entry.
// But only perform this action if the node is not evacuated.
// Otherwise ensure there isn't any group entry setup.
func (n *ovn) setupChassis(chassisEnabled bool, nodeEvacuated bool) error {
	// Handle chassis groups.
	if chassisEnabled && !nodeEvacuated {
		// Add local member's OVS chassis ID to logical chassis group.
		return n.addChassisGroupEntry()
	}

	// Make sure we don't have a group entry.
	return n.deleteChassisGroupEntry()
}

// bgpOwner returns the base BGP owner identifier under which this OVN network's
// own prefixes, forwards and load balancers are registered. The network must
// have an uplink network, as that is where its BGP peers are configured.
//
// An OVN network carries no BGP peers of its own: the peers are configured on the
// uplink network, and each peer is exported only the routes owned by its own
// network or one of that network's sub-owners. The OVN network's routes are
// therefore nested under the owner of the uplink they are advertised to, so that
// the uplink's peers receive them.
func (n *ovn) bgpOwner() (string, error) {
	uplinkName := n.config["network"]
	if uplinkName == "" {
		return "", fmt.Errorf(`OVN network %q is missing "network" config option`, n.name)
	}

	uplinkNet, err := LoadByName(n.state, api.ProjectDefaultName, uplinkName)
	if err != nil {
		return "", fmt.Errorf("Failed loading uplink network %q: %w", uplinkName, err)
	}

	return bgp.OwnerNetworkOVN(uplinkNet.ID(), n.ID()), nil
}

// Start starts adds the local OVS chassis ID to the OVN chass group and starts the local OVS uplink port.
func (n *ovn) Start() error {
	n.logger.Debug("Start")

	revert := revert.New()
	defer revert.Fail()

	var err error

	revert.Add(func() { n.setUnavailable() })

	// Check that uplink network is available.
	if n.config["network"] != "" && !IsAvailable(api.ProjectDefaultName, n.config["network"]) {
		return fmt.Errorf("Uplink network %q is unavailable", n.config["network"])
	}

	var projectID int64
	var chassisEnabled bool
	err = n.state.DB.Cluster.Transaction(context.TODO(), func(ctx context.Context, tx *db.ClusterTx) error {
		// Get the project ID.
		projectID, err = dbCluster.GetProjectID(context.Background(), tx.Tx(), n.project)
		if err != nil {
			return err
		}

		// Check if we should enable the chassis.
		chassisEnabled, err = n.chassisEnabled(ctx, tx)
		return err
	})
	if err != nil {
		return fmt.Errorf("Failed getting details about network %q: %w", n.name, err)
	}

	// Ensure network level port group exists.
	err = n.ensureNetworkPortGroup(projectID)
	if err != nil {
		return err
	}

	nodeEvacuated := n.state.DB.Cluster.LocalNodeIsEvacuated()

	// Handle chassis groups.
	err = n.setupChassis(chassisEnabled, nodeEvacuated)
	if err != nil {
		return err
	}

	err = n.startUplinkPort()
	if err != nil {
		return err
	}

	// Setup BGP.
	if !nodeEvacuated {
		bgpOwner, err := n.bgpOwner()
		if err != nil {
			return fmt.Errorf("Failed determining the BGP owner for network start: %w", err)
		}

		err = n.bgpSetup(nil, bgpOwner, n.Info().LoadBalancers)
		if err != nil {
			return err
		}
	}

	revert.Success()

	// Ensure network is marked as available now its started.
	n.setAvailable()

	return nil
}

// Stop deletes the local OVS uplink port (if unused) and deletes the local OVS chassis ID from the
// OVN chassis group.
func (n *ovn) Stop() error {
	n.logger.Debug("Stop")

	// Delete local OVS chassis ID from logical OVN HA chassis group.
	err := n.deleteChassisGroupEntry()
	if err != nil {
		return err
	}

	// Delete local uplink port if not used by other OVN networks.
	err = n.deleteUplinkPort()
	if err != nil {
		return err
	}

	// Clear BGP.
	bgpOwner, err := n.bgpOwner()
	if err != nil {
		return fmt.Errorf("Failed determining the BGP owner for network stop: %w", err)
	}

	err = n.bgpClear(n.config, bgpOwner)
	if err != nil {
		return err
	}

	return nil
}

// Evacuate the network by removing the chassis and clearing BGP.
func (n *ovn) Evacuate() error {
	n.logger.Debug("Evacuate")

	// Delete local OVS chassis ID from logical OVN HA chassis group.
	err := n.deleteChassisGroupEntry()
	if err != nil {
		return err
	}

	// Clear BGP.
	bgpOwner, err := n.bgpOwner()
	if err != nil {
		return fmt.Errorf("Failed determining the BGP owner for network evacuation: %w", err)
	}

	return n.bgpClear(n.config, bgpOwner)
}

// Restore the network by setting up the chassis and BGP.
func (n *ovn) Restore() error {
	n.logger.Debug("Restore")

	var err error
	var chassisEnabled bool

	err = n.state.DB.Cluster.Transaction(context.TODO(), func(ctx context.Context, tx *db.ClusterTx) error {
		// Check if we should enable the chassis.
		chassisEnabled, err = n.chassisEnabled(ctx, tx)
		return err
	})
	if err != nil {
		return fmt.Errorf("Failed getting details about network %q: %w", n.name, err)
	}

	// Handle chassis groups.
	err = n.setupChassis(chassisEnabled, false)
	if err != nil {
		return err
	}

	// Setup BGP.
	bgpOwner, err := n.bgpOwner()
	if err != nil {
		return fmt.Errorf("Failed determining the BGP owner for network restore: %w", err)
	}

	return n.bgpSetup(nil, bgpOwner, n.Info().LoadBalancers)
}

// instanceNICGetRoutes returns list of routes defined in nicConfig.
func (n *ovn) instanceNICGetRoutes(nicConfig map[string]string) []net.IPNet {
	var routes []net.IPNet

	routeKeys := []string{"ipv4.routes", "ipv4.routes.external", "ipv6.routes", "ipv6.routes.external"}

	for _, key := range routeKeys {
		for _, routeStr := range shared.SplitNTrimSpace(nicConfig[key], ",", -1, true) {
			_, route, err := net.ParseCIDR(routeStr)
			if err != nil {
				continue // Skip invalid routes (should never happen).
			}

			routes = append(routes, *route)
		}
	}

	return routes
}

// Update updates the network. Accepts notification boolean indicating if this update request is coming from a
// cluster notification, in which case do not update the database, just apply local changes needed.
func (n *ovn) Update(newNetwork api.NetworkPut, targetNode string, clientType request.ClientType) error {
	n.logger.Debug("Update", logger.Ctx{"clientType": clientType, "newNetwork": newNetwork})

	err := n.populateAutoConfig(newNetwork.Config)
	if err != nil {
		return fmt.Errorf("Failed generating auto config: %w", err)
	}

	dbUpdateNeeded, changedKeys, oldNetwork, err := n.configChanged(newNetwork)
	if err != nil {
		return err
	}

	if !dbUpdateNeeded {
		return nil // Nothing changed.
	}

	// Check that the uplink volatile IPs haven't been removed incorrectly.
	for _, keyPrefix := range []string{"ipv4", "ipv6"} {
		networkAddrKey := keyPrefix + ".address"
		uplinkAddrKey := ovnVolatileUplinkIPv4

		if keyPrefix == "ipv6" {
			uplinkAddrKey = ovnVolatileUplinkIPv6
		}

		// Only check keys that were previously set, as no uplink address is allocated if the uplink doesn't
		// support that address family (e.g. an uplink without an IPv6 gateway).
		if oldNetwork.Config[uplinkAddrKey] == "" {
			continue
		}

		if newNetwork.Config[uplinkAddrKey] == "" && newNetwork.Config[networkAddrKey] != "" && newNetwork.Config[networkAddrKey] != "none" {
			return fmt.Errorf("Uplink address key %q cannot be empty when network address key %q is populated", uplinkAddrKey, networkAddrKey)
		}
	}

	// If the network as a whole has not had any previous creation attempts, or the node itself is still
	// pending, then don't apply the new settings to the node, just to the database record (ready for the
	// actual global create request to be initiated).
	if n.Status() == api.NetworkStatusPending || n.LocalStatus() == api.NetworkStatusPending {
		return n.update(newNetwork, targetNode, clientType)
	}

	revert := revert.New()
	defer revert.Fail()

	// Define a function which reverts everything.
	revert.Add(func() {
		// Reset changes to all nodes and database.
		_ = n.update(oldNetwork, targetNode, clientType)

		// Reset any change that was made to logical network.
		if clientType == request.ClientTypeNormal {
			_ = n.setup(true)
		}

		_ = n.Start()
	})

	// Stop network before new config applied if uplink network is changing.
	if slices.Contains(changedKeys, "network") {
		err = n.Stop()
		if err != nil {
			return err
		}

		// Remove volatile keys associated with old network in new config.
		delete(newNetwork.Config, ovnVolatileUplinkIPv4)
		delete(newNetwork.Config, ovnVolatileUplinkIPv6)
	}

	// Apply changes to all nodes and database.
	err = n.update(newNetwork, targetNode, clientType)
	if err != nil {
		return err
	}

	// Re-setup the logical network after config applied if needed.
	if len(changedKeys) > 0 && clientType == request.ClientTypeNormal {
		err = n.setup(true)
		if err != nil {
			return err
		}

		// Work out which ACLs have been added and removed.
		oldACLs := shared.SplitNTrimSpace(oldNetwork.Config["security.acls"], ",", -1, true)
		newACLs := shared.SplitNTrimSpace(newNetwork.Config["security.acls"], ",", -1, true)
		removedACLs := []string{}
		for _, oldACL := range oldACLs {
			if !slices.Contains(newACLs, oldACL) {
				removedACLs = append(removedACLs, oldACL)
			}
		}

		addedACLs := []string{}
		for _, newACL := range newACLs {
			if !slices.Contains(oldACLs, newACL) {
				addedACLs = append(addedACLs, newACL)
			}
		}

		// Detect if network default rule config has changed.
		defaultRuleKeys := []string{"security.acls.default.ingress.action", "security.acls.default.egress.action", "security.acls.default.ingress.logged", "security.acls.default.egress.logged"}
		changedDefaultRuleKeys := []string{}
		for _, k := range defaultRuleKeys {
			if slices.Contains(changedKeys, k) {
				changedDefaultRuleKeys = append(changedDefaultRuleKeys, k)
			}
		}

		var aclNameIDs map[string]int64

		err = n.state.DB.Cluster.Transaction(context.TODO(), func(ctx context.Context, tx *db.ClusterTx) error {
			// Get map of ACL names to DB IDs (used for generating OVN port group names).
			aclNameIDs, err = tx.GetNetworkACLIDsByNames(ctx, n.Project())

			return err
		})
		if err != nil {
			return fmt.Errorf("Failed getting network ACL IDs for security ACL update: %w", err)
		}

		addChangeSet := map[openvswitch.OVNPortGroup][]openvswitch.OVNSwitchPortUUID{}
		removeChangeSet := map[openvswitch.OVNPortGroup][]openvswitch.OVNSwitchPortUUID{}

		client, err := openvswitch.NewOVN(n.state.GlobalConfig.NetworkOVNNorthboundConnection(), n.state.GlobalConfig.NetworkOVNSSL)
		if err != nil {
			return fmt.Errorf("Failed getting OVN client: %w", err)
		}

		// Get list of active switch ports (avoids repeated querying of OVN NB).
		activePorts, err := client.LogicalSwitchPorts(n.getIntSwitchName())
		if err != nil {
			return fmt.Errorf("Failed getting active ports: %w", err)
		}

		aclConfigChanged := len(addedACLs) > 0 || len(removedACLs) > 0 || len(changedDefaultRuleKeys) > 0

		var localNICRoutes []net.IPNet

		// Apply ACL changes to running instance NICs that use this network.
		err = UsedByInstanceDevices(n.state, n.Project(), n.Name(), n.Type(), func(inst db.InstanceArgs, nicName string, nicConfig map[string]string) error {
			nicACLs := shared.SplitNTrimSpace(nicConfig["security.acls"], ",", -1, true)

			// Get logical port UUID and name.
			instancePortName := n.getInstanceDevicePortName(inst.Config["volatile.uuid"], nicName)

			portUUID, found := activePorts[instancePortName]
			if !found {
				return nil // No need to update a port that isn't started yet.
			}

			// Update DNS records if dns.domain changed.
			if slices.Contains(changedKeys, "dns.domain") {
				dnsUUID, dnsIPs, err := client.LogicalSwitchPortGetDNS(instancePortName)
				if err != nil {
					return fmt.Errorf("failed getting DNS records for %q: %w", instancePortName, err)
				}

				if dnsUUID != "" && len(dnsIPs) > 0 {
					dnsName := fmt.Sprintf("%s.%s", inst.Name, n.getDomainName())
					_, err = client.LogicalSwitchPortSetDNS(n.getIntSwitchName(), instancePortName, dnsName, dnsIPs)
					if err != nil {
						return fmt.Errorf("failed updating DNS record for %q: %w", dnsName, err)
					}

					n.logger.Debug("Updated instance DNS record", logger.Ctx{"port": instancePortName, "dnsName": dnsName, "ips": dnsIPs})
				}
			}

			// Apply security ACL and default rule changes.
			if aclConfigChanged {
				// Check whether we need to add any of the new ACLs to the NIC.
				for _, addedACL := range addedACLs {
					if slices.Contains(nicACLs, addedACL) {
						continue // NIC already has this ACL applied directly, so no need to add.
					}

					aclID, found := aclNameIDs[addedACL]
					if !found {
						return fmt.Errorf("Cannot find security ACL ID for %q", addedACL)
					}

					// Add NIC port to ACL port group and per-network ACL port group.
					portGroupName := acl.OVNACLPortGroupName(aclID)
					netPortGroupName := acl.OVNACLNetworkPortGroupName(aclID, n.ID())
					acl.OVNPortGroupInstanceNICSchedule(portUUID, addChangeSet, portGroupName, netPortGroupName)
					n.logger.Debug("Scheduled logical port for ACL port group addition", logger.Ctx{"networkACL": addedACL, "portGroup": portGroupName, "netPortGroup": netPortGroupName, "port": instancePortName})
				}

				// Check whether we need to remove any of the removed ACLs from the NIC.
				for _, removedACL := range removedACLs {
					if slices.Contains(nicACLs, removedACL) {
						continue // NIC still has this ACL applied directly, so don't remove.
					}

					aclID, found := aclNameIDs[removedACL]
					if !found {
						return fmt.Errorf("Cannot find security ACL ID for %q", removedACL)
					}

					// Remove NIC port from ACL port group and per-network ACL port group.
					portGroupName := acl.OVNACLPortGroupName(aclID)
					netPortGroupName := acl.OVNACLNetworkPortGroupName(aclID, n.ID())
					acl.OVNPortGroupInstanceNICSchedule(portUUID, removeChangeSet, portGroupName, netPortGroupName)
					n.logger.Debug("Scheduled logical port for ACL port group removal", logger.Ctx{"networkACL": removedACL, "portGroup": portGroupName, "netPortGroup": netPortGroupName, "port": instancePortName})
				}

				// If there are no ACLs being applied to the NIC (either from network or NIC) then
				// we should remove the default rule from the NIC.
				if len(newACLs) <= 0 && len(nicACLs) <= 0 {
					err = client.PortGroupPortClearACLRules(acl.OVNIntSwitchPortGroupName(n.ID()), instancePortName)
					if err != nil {
						return fmt.Errorf("Failed clearing OVN default ACL rules for instance NIC: %w", err)
					}

					n.logger.Debug("Cleared NIC default rules", logger.Ctx{"port": instancePortName})
				} else {
					defaultRuleChange := false

					// If there are ACLs being applied, then decide if the default rule config
					// has changed materially for the NIC and update it if needed.
					for _, k := range changedDefaultRuleKeys {
						// The NIC can't override the action of a network with ACLs.
						_, found := nicConfig[k]
						if found && (len(newACLs) == 0 || !strings.HasSuffix(k, ".action")) {
							continue // Skip if changed key is overridden in NIC.
						}

						defaultRuleChange = true
						break
					}

					// The action set on the NIC starts or stops being used as the network gets or loses its ACLs.
					if (len(oldACLs) == 0) != (len(newACLs) == 0) && (nicConfig["security.acls.default.ingress.action"] != "" || nicConfig["security.acls.default.egress.action"] != "") {
						defaultRuleChange = true
					}

					// If the default rule config has changed materially for this NIC or the
					// network previously didn't have any ACLs applied and now does, then add
					// the default rule to the NIC.
					if defaultRuleChange || len(oldACLs) <= 0 {
						// Set the automatic default ACL rule for the port.
						ingressAction, ingressLogged := n.instanceDeviceACLDefaults(nicConfig, "ingress")
						egressAction, egressLogged := n.instanceDeviceACLDefaults(nicConfig, "egress")

						logPrefix := fmt.Sprintf("%s-%s", inst.Config["volatile.uuid"], nicName)
						err = acl.OVNApplyInstanceNICDefaultRules(client, acl.OVNIntSwitchPortGroupName(n.ID()), logPrefix, instancePortName, ingressAction, ingressLogged, egressAction, egressLogged)
						if err != nil {
							return fmt.Errorf("Failed applying OVN default ACL rules for instance NIC: %w", err)
						}

						n.logger.Debug("Set NIC default rule", logger.Ctx{"port": instancePortName, "ingressAction": ingressAction, "ingressLogged": ingressLogged, "egressAction": egressAction, "egressLogged": egressLogged})
					}
				}
			}

			// Add NIC routes to list.
			localNICRoutes = append(localNICRoutes, n.instanceNICGetRoutes(nicConfig)...)

			return nil
		})
		if err != nil {
			return err
		}

		// Apply add/remove changesets.
		if len(addChangeSet) > 0 || len(removeChangeSet) > 0 {
			n.logger.Debug("Applying ACL port group member change sets")
			err = client.PortGroupMemberChange(addChangeSet, removeChangeSet)
			if err != nil {
				return fmt.Errorf("Failed applying OVN port group member change sets for instance NIC: %w", err)
			}
		}

		// Check if any of the removed ACLs should have any unused port groups deleted.
		if len(removedACLs) > 0 {
			err = acl.OVNPortGroupDeleteIfUnused(context.TODO(), n.state, n.logger, client, n.project, &api.Network{Name: n.name}, "", newACLs...)
			if err != nil {
				return fmt.Errorf("Failed removing unused OVN port groups: %w", err)
			}
		}

		// Ensure all active NIC routes are present in internal switch's address set.
		err = client.AddressSetAdd(acl.OVNIntSwitchPortGroupAddressSetPrefix(n.ID()), localNICRoutes...)
		if err != nil {
			return fmt.Errorf("Failed adding active NIC routes to switch address set: %w", err)
		}

		err = n.routerPoliciesRefresh(client, localNICRoutes)
		if err != nil {
			return err
		}

		// Remove any old unused subnet addresses from the internal switch's address set.
		rebuildPeers := false
		for _, key := range []string{"ipv4.address", "ipv6.address"} {
			if slices.Contains(changedKeys, key) {
				rebuildPeers = true
				_, oldRouterIntPortIPNet, _ := net.ParseCIDR(oldNetwork.Config[key])
				if oldRouterIntPortIPNet != nil {
					err = client.AddressSetRemove(acl.OVNIntSwitchPortGroupAddressSetPrefix(n.ID()), *oldRouterIntPortIPNet)
					if err != nil {
						return fmt.Errorf("Failed removing old network subnet %q from switch address set: %w", oldRouterIntPortIPNet.String(), err)
					}
				}
			}
		}

		if rebuildPeers {
			// Rebuild peering config.
			opts, err := n.peerGetLocalOpts(localNICRoutes)
			if err != nil {
				return err
			}

			err = n.forPeers(func(targetOVNNet *ovn) error {
				err = n.peerSetup(client, targetOVNNet, *opts, false)
				if err != nil {
					return err
				}

				return nil
			})
			if err != nil {
				return err
			}
		}
	}

	// If uplink network is changing, start network after config applied.
	if slices.Contains(changedKeys, "network") {
		err = n.Start()
		if err != nil {
			return err
		}
	} else {
		// Setup BGP.
		bgpOwner, err := n.bgpOwner()
		if err != nil {
			return fmt.Errorf("Failed determining the BGP owner for network update: %w", err)
		}

		err = n.bgpSetup(oldNetwork.Config, bgpOwner, n.Info().LoadBalancers)
		if err != nil {
			return err
		}
	}

	revert.Success()
	return nil
}

// getInstanceDevicePortName returns the switch port name to use for an instance device.
func (n *ovn) getInstanceDevicePortName(instanceUUID string, deviceName string) openvswitch.OVNSwitchPort {
	return openvswitch.OVNSwitchPort(fmt.Sprintf("%s-%s-%s", n.getIntSwitchInstancePortPrefix(), instanceUUID, deviceName))
}

// instanceDevicePortRoutesParse parses the instance NIC device config for internal routes and external routes.
func (n *ovn) instanceDevicePortRoutesParse(deviceConfig map[string]string) (internalRoutes []*net.IPNet, externalRoutes []*net.IPNet, err error) {
	for _, key := range []string{"ipv4.routes", "ipv6.routes"} {
		if deviceConfig[key] == "" {
			continue
		}

		internalRoutes, err = SubnetParseAppend(internalRoutes, shared.SplitNTrimSpace(deviceConfig[key], ",", -1, false)...)
		if err != nil {
			return nil, nil, fmt.Errorf("Invalid %q value: %w", key, err)
		}
	}

	for _, key := range []string{"ipv4.routes.external", "ipv6.routes.external"} {
		if deviceConfig[key] == "" {
			continue
		}

		externalRoutes, err = SubnetParseAppend(externalRoutes, shared.SplitNTrimSpace(deviceConfig[key], ",", -1, false)...)
		if err != nil {
			return nil, nil, fmt.Errorf("Invalid %q value: %w", key, err)
		}
	}

	return internalRoutes, externalRoutes, nil
}

// InstanceDevicePortValidateAddresses checks that no other port on the internal switch holds the NIC's addresses.
// Returns api.StatusError with status code set to http.StatusConflict if conflicting address found.
func (n *ovn) InstanceDevicePortValidateAddresses(instanceUUID string, deviceName string, ipv4Address string, ipv6Address string, hwaddr string) error {
	addresses := make([]net.IP, 0, 3)
	for _, value := range []string{ipv4Address, ipv6Address} {
		address := net.ParseIP(value)
		if address != nil {
			addresses = append(addresses, address)
		}
	}

	// Without a static IPv6 address the port gets the EUI64 one.
	_, routerIntPortIPv6Net, _ := n.parseRouterIntPortIPv6Net()
	mac, _ := net.ParseMAC(hwaddr)
	if ipv6Address == "" && routerIntPortIPv6Net != nil && mac != nil {
		eui64IP, err := eui64.ParseMAC(routerIntPortIPv6Net.IP, mac)
		if err == nil {
			addresses = append(addresses, eui64IP)
		}
	}

	if len(addresses) == 0 {
		return nil
	}

	client, err := openvswitch.NewOVN(n.state.GlobalConfig.NetworkOVNNorthboundConnection(), n.state.GlobalConfig.NetworkOVNSSL)
	if err != nil {
		return fmt.Errorf("Failed getting OVN client: %w", err)
	}

	// The ports also have the dynamic and generated addresses that aren't part of the NIC configs.
	existingPortIPs, err := client.LogicalSwitchIPs(n.getIntSwitchName())
	if err != nil {
		return fmt.Errorf("Failed getting existing switch port IPs: %w", err)
	}

	instancePortName := n.getInstanceDevicePortName(instanceUUID, deviceName)
	for portName, ips := range existingPortIPs {
		// Skip our own port (this allows for its dynamic addresses to be made static).
		if portName == instancePortName {
			continue
		}

		for _, address := range addresses {
			if slices.ContainsFunc(ips, address.Equal) {
				return api.StatusErrorf(http.StatusConflict, "IP address %q already in use on another NIC", address.String())
			}
		}
	}

	return nil
}

// validateRouterForUplink checks the NIC external routes and the external forward and load balancer listen
// addresses of the network against a new uplink. Listen addresses within the network's own subnets (from
// config) are internal and don't use the uplink.
func (n *ovn) validateRouterForUplink(config map[string]string, uplink *api.Network, forwards map[int64]*api.NetworkForward, loadBalancers map[int64]*api.NetworkLoadBalancer) error {
	externalSubnets, err := n.ovnNICExternalRoutes(map[string][]*api.Network{n.project: {{Name: n.name}}})
	if err != nil {
		return err
	}

	listenAddresses := make([]string, 0, len(forwards)+len(loadBalancers))
	for _, forward := range forwards {
		listenAddresses = append(listenAddresses, forward.ListenAddress)
	}

	for _, loadBalancer := range loadBalancers {
		listenAddresses = append(listenAddresses, loadBalancer.ListenAddress)
	}

	internalSubnets := make([]*net.IPNet, 0, 2)
	for _, key := range []string{"ipv4.address", "ipv6.address"} {
		_, internalSubnet, err := net.ParseCIDR(config[key])
		if err == nil {
			internalSubnets = append(internalSubnets, internalSubnet)
		}
	}

	for _, listenAddress := range listenAddresses {
		listenAddressNet, err := ParseIPToNet(listenAddress)
		if err != nil {
			return fmt.Errorf("Failed parsing %q: %w", listenAddress, err)
		}

		if slices.ContainsFunc(internalSubnets, func(internalSubnet *net.IPNet) bool { return internalSubnet.Contains(listenAddressNet.IP) }) {
			continue // Internal listen address.
		}

		externalSubnets = append(externalSubnets, externalSubnetUsage{
			subnet:         *listenAddressNet,
			networkProject: n.project,
			networkName:    n.name,
			usageType:      subnetUsageNetworkForward,
		})
	}

	if len(externalSubnets) == 0 {
		return nil
	}

	uplinkRoutes, err := n.uplinkRoutes(uplink)
	if err != nil {
		return err
	}

	externalSubnetsInUse, err := n.getExternalSubnetInUse(uplink.Name)
	if err != nil {
		return err
	}

	// Load the restricted subnets of the projects involved.
	restrictedSubnets := map[string][]*net.IPNet{}
	err = n.state.DB.Cluster.Transaction(context.TODO(), func(ctx context.Context, tx *db.ClusterTx) error {
		for _, externalSubnet := range externalSubnets {
			for _, projectName := range []string{externalSubnet.networkProject, externalSubnet.instanceProject} {
				_, found := restrictedSubnets[projectName]
				if projectName == "" || found {
					continue
				}

				dbProject, err := dbCluster.GetProject(ctx, tx.Tx(), projectName)
				if err != nil {
					return err
				}

				p, err := dbProject.ToAPI(ctx, tx.Tx())
				if err != nil {
					return err
				}

				restrictedSubnets[projectName], err = n.projectRestrictedSubnets(p, uplink.Name)
				if err != nil {
					return err
				}
			}
		}

		return nil
	})
	if err != nil {
		return fmt.Errorf("Failed loading project network restrictions: %w", err)
	}

	ipv4UplinkAnycast := n.uplinkHasIngressRoutedAnycastIPv4(uplink)
	ipv6UplinkAnycast := n.uplinkHasIngressRoutedAnycastIPv6(uplink)

	for _, externalSubnet := range externalSubnets {
		for _, projectName := range []string{externalSubnet.networkProject, externalSubnet.instanceProject} {
			if projectName == "" {
				continue
			}

			err = n.validateExternalSubnet(uplinkRoutes, restrictedSubnets[projectName], &externalSubnet.subnet)
			if err != nil {
				return err
			}
		}

		// Skip overlap checks if the subnet's protocol has anycast mode enabled on the uplink.
		if externalSubnet.subnet.IP.To4() == nil {
			if ipv6UplinkAnycast {
				continue
			}
		} else if ipv4UplinkAnycast {
			continue
		}

		for _, externalSubnetUser := range externalSubnetsInUse {
			// Skip what is on our own network.
			if externalSubnetUser.networkProject == n.project && externalSubnetUser.networkName == n.name {
				continue
			}

			if SubnetContains(&externalSubnetUser.subnet, &externalSubnet.subnet) || SubnetContains(&externalSubnet.subnet, &externalSubnetUser.subnet) {
				return fmt.Errorf("External subnet %q overlaps with another network or NIC", externalSubnet.subnet.String())
			}
		}
	}

	return nil
}

// ovnPrefixesNotRoutedElsewhere returns the prefixes for which no route other than the NIC's own routes goes
// through the internal router port, leaving out the network's own subnets. The entries for these prefixes in the
// network's address set and on peer routers are shared by all NICs of the network and only belong to the NIC
// when no other NIC routes them.
func ovnPrefixesNotRoutedElsewhere(prefixes []net.IPNet, existingRoutes []openvswitch.OVNRouterRoute, nicRoutes []openvswitch.OVNRouterRoute, intPort openvswitch.OVNRouterPort, ownSubnets []string) []net.IPNet {
	unrouted := make([]net.IPNet, 0, len(prefixes))
	for _, prefix := range prefixes {
		if slices.Contains(ownSubnets, prefix.String()) {
			continue
		}

		routedElsewhere := slices.ContainsFunc(existingRoutes, func(existing openvswitch.OVNRouterRoute) bool {
			if existing.Port != intPort || existing.Prefix.String() != prefix.String() {
				return false
			}

			// Ignore the NIC's own routes.
			return !slices.ContainsFunc(nicRoutes, func(nicRoute openvswitch.OVNRouterRoute) bool {
				return nicRoute.Prefix.String() == existing.Prefix.String() && nicRoute.NextHop.Equal(existing.NextHop)
			})
		})

		if !routedElsewhere {
			unrouted = append(unrouted, prefix)
		}
	}

	return unrouted
}

// ownSubnets returns the network's own internal subnets.
func (n *ovn) ownSubnets() []string {
	ownSubnets := []string{}
	for _, key := range []string{"ipv4.address", "ipv6.address"} {
		_, ownSubnet, err := net.ParseCIDR(n.config[key])
		if err == nil {
			ownSubnets = append(ownSubnets, ownSubnet.String())
		}
	}

	return ownSubnets
}

// nicPrefixesNotRoutedElsewhere returns the prefixes of a NIC that no other NIC of the network routes, see
// ovnPrefixesNotRoutedElsewhere.
func (n *ovn) nicPrefixesNotRoutedElsewhere(client *openvswitch.OVN, prefixes []net.IPNet, nicRoutes []openvswitch.OVNRouterRoute) ([]net.IPNet, error) {
	existingRoutes, err := client.LogicalRouterRoutes(n.getRouterName())
	if err != nil {
		return nil, fmt.Errorf("Failed getting static routes: %w", err)
	}

	return ovnPrefixesNotRoutedElsewhere(prefixes, existingRoutes, nicRoutes, n.getRouterIntPortName(), n.ownSubnets()), nil
}

// ovnPeerRouteConflict returns an error if any of the peering's routes would replace an existing route for the
// same prefix that doesn't go through the peering port.
func ovnPeerRouteConflict(existingRoutes []openvswitch.OVNRouterRoute, routes []net.IPNet, peerPort openvswitch.OVNRouterPort) error {
	for _, route := range routes {
		for _, existing := range existingRoutes {
			if existing.Port != peerPort && existing.Prefix.String() == route.String() {
				return api.StatusErrorf(http.StatusConflict, "Route %q conflicts with an existing route", route.String())
			}
		}
	}

	return nil
}

// routerBaseRoutes returns the routes the network's setup adds to its router: the default routes towards the
// uplink gateways and, in l3only mode, the discard routes for the internal subnets.
func (n *ovn) routerBaseRoutes(intIPv4Net *net.IPNet, intIPv6Net *net.IPNet, gwIPv4 net.IP, gwIPv6 net.IP) []openvswitch.OVNRouterRoute {
	routes := make([]openvswitch.OVNRouterRoute, 0, 4)

	// If l3only mode is enabled then each instance IP will get its own /32 or /128 route added when the
	// instance NIC starts. However to stop packets toward unknown IPs within the internal subnet escaping
	// onto the uplink network we add a less specific discard route for the whole internal subnet.
	if intIPv4Net != nil && shared.IsTrue(n.config["ipv4.l3only"]) {
		routes = append(routes, openvswitch.OVNRouterRoute{Prefix: *intIPv4Net, Discard: true})
	}

	if intIPv6Net != nil && shared.IsTrue(n.config["ipv6.l3only"]) {
		routes = append(routes, openvswitch.OVNRouterRoute{Prefix: *intIPv6Net, Discard: true})
	}

	if gwIPv4 != nil {
		routes = append(routes, openvswitch.OVNRouterRoute{
			Prefix:  net.IPNet{IP: net.IPv4zero, Mask: net.CIDRMask(0, 32)},
			NextHop: gwIPv4,
			Port:    n.getRouterExtPortName(),
		})
	}

	if gwIPv6 != nil {
		routes = append(routes, openvswitch.OVNRouterRoute{
			Prefix:  net.IPNet{IP: net.IPv6zero, Mask: net.CIDRMask(0, 128)},
			NextHop: gwIPv6,
			Port:    n.getRouterExtPortName(),
		})
	}

	return routes
}

// restoreRouterBaseRoutes re-adds the router's default and discard routes for the given prefixes, which a
// NIC's routes may have replaced. Routes are only restored for prefixes the router has no route for anymore,
// so another NIC's or a peered network's route for the same prefix isn't replaced.
// Returns the router's routes before restoring.
func (n *ovn) restoreRouterBaseRoutes(client *openvswitch.OVN, uplinkConfig map[string]string, prefixes []net.IPNet) ([]openvswitch.OVNRouterRoute, error) {
	existingRoutes, err := client.LogicalRouterRoutes(n.getRouterName())
	if err != nil {
		return nil, fmt.Errorf("Failed getting static routes: %w", err)
	}

	_, intIPv4Net, _ := n.parseRouterIntPortIPv4Net()
	_, intIPv6Net, _ := n.parseRouterIntPortIPv6Net()

	gwIPv4 := ovnUplinkGateway(uplinkConfig, "ipv4")
	gwIPv6 := ovnUplinkGateway(uplinkConfig, "ipv6")

	restoreRoutes := []openvswitch.OVNRouterRoute{}
	for _, route := range n.routerBaseRoutes(intIPv4Net, intIPv6Net, gwIPv4, gwIPv6) {
		if !slices.ContainsFunc(prefixes, func(prefix net.IPNet) bool { return prefix.String() == route.Prefix.String() }) {
			continue
		}

		restoreRoutes = append(restoreRoutes, route)
	}

	// Skip the prefixes that are still routed, e.g. by the NIC that owns the route.
	restoreRoutes = ovnRoutesNotRouted(restoreRoutes, existingRoutes)

	if len(restoreRoutes) > 0 {
		err = client.LogicalRouterRouteAdd(n.getRouterName(), true, restoreRoutes...)
		if err != nil {
			return nil, err
		}
	}

	return existingRoutes, nil
}

// ovnRoutesNotRouted returns the routes whose prefix has no route in existingRoutes.
func ovnRoutesNotRouted(routes []openvswitch.OVNRouterRoute, existingRoutes []openvswitch.OVNRouterRoute) []openvswitch.OVNRouterRoute {
	notRouted := make([]openvswitch.OVNRouterRoute, 0, len(routes))
	for _, route := range routes {
		routed := slices.ContainsFunc(existingRoutes, func(existing openvswitch.OVNRouterRoute) bool {
			return existing.Prefix.String() == route.Prefix.String()
		})
		if !routed {
			notRouted = append(notRouted, route)
		}
	}

	return notRouted
}

// ovnUplinkGateway returns the uplink's gateway IP for the given IP family ("ipv4" or "ipv6"), if any.
func ovnUplinkGateway(uplinkConfig map[string]string, family string) net.IP {
	gatewayCIDR := uplinkConfig[family+".address"]
	if gatewayCIDR == "" {
		gatewayCIDR = uplinkConfig[family+".gateway"]
	}

	gatewayIP, _, err := net.ParseCIDR(gatewayCIDR)
	if err != nil {
		return nil
	}

	return gatewayIP
}

// ovnNICRouteConflict returns an error if any of a NIC's routes would replace an existing route on the NIC
// network's own router that goes to another NIC or a peered network. The router's default routes towards
// the uplink and its discard routes may be replaced, they are restored when the NIC's routes are removed.
func ovnNICRouteConflict(existingRoutes []openvswitch.OVNRouterRoute, routes []openvswitch.OVNRouterRoute, extPort openvswitch.OVNRouterPort) error {
	protected := make([]openvswitch.OVNRouterRoute, 0, len(existingRoutes))
	for _, existing := range existingRoutes {
		if existing.Discard || existing.Port == extPort {
			continue
		}

		protected = append(protected, existing)
	}

	return ovnRouteConflict(protected, routes)
}

// ovnRouteConflict returns an error if any of the routes would replace an existing route for the same
// prefix going to a different next hop or port.
func ovnRouteConflict(existingRoutes []openvswitch.OVNRouterRoute, routes []openvswitch.OVNRouterRoute) error {
	for _, route := range routes {
		for _, existing := range existingRoutes {
			if existing.Prefix.String() != route.Prefix.String() {
				continue
			}

			if existing.Discard == route.Discard && existing.NextHop.Equal(route.NextHop) && existing.Port == route.Port {
				continue // Same route.
			}

			return api.StatusErrorf(http.StatusConflict, "Route %q conflicts with an existing route", route.Prefix.String())
		}
	}

	return nil
}

// InstanceDevicePortValidateExternalRoutes validates the external routes for an OVN instance port.
func (n *ovn) InstanceDevicePortValidateExternalRoutes(instanceProject api.Project, deviceInstance instance.Instance, deviceName string, portExternalRoutes []*net.IPNet) error {
	var p *api.Project
	var uplink *api.Network

	err := n.state.DB.Cluster.Transaction(context.TODO(), func(ctx context.Context, tx *db.ClusterTx) error {
		var err error

		// Get uplink routes.
		_, uplink, _, err = tx.GetNetworkInAnyState(ctx, api.ProjectDefaultName, n.config["network"])

		return err
	})
	if err != nil {
		return fmt.Errorf("Failed loading uplink network %q: %w", n.config["network"], err)
	}

	uplinkRoutes, err := n.uplinkRoutes(uplink)
	if err != nil {
		return err
	}

	// Check port's external routes are suffciently small when using l2proxy ingress mode on uplink.
	if slices.Contains([]string{"l2proxy", ""}, uplink.Config["ovn.ingress_mode"]) {
		for _, portExternalRoute := range portExternalRoutes {
			rOnes, rBits := portExternalRoute.Mask.Size()
			if rBits > 32 && rOnes < 122 {
				return fmt.Errorf("External route %q is too large. Maximum size for IPv6 external route is /122", portExternalRoute.String())
			} else if rOnes < 26 {
				return fmt.Errorf("External route %q is too large. Maximum size for IPv4 external route is /26", portExternalRoute.String())
			}
		}
	}

	// Load the project to get uplink network restrictions.
	err = n.state.DB.Cluster.Transaction(context.TODO(), func(ctx context.Context, tx *db.ClusterTx) error {
		project, err := dbCluster.GetProject(ctx, tx.Tx(), n.project)
		if err != nil {
			return err
		}

		p, err = project.ToAPI(ctx, tx.Tx())

		return err
	})
	if err != nil {
		return fmt.Errorf("Failed loading network restrictions from project %q: %w", n.project, err)
	}

	externalSubnetsInUse, err := n.getExternalSubnetInUse(n.config["network"])
	if err != nil {
		return err
	}

	// Get project restricted routes.
	projectRestrictedSubnets, err := n.projectRestrictedSubnets(p, n.config["network"])
	if err != nil {
		return err
	}

	// Get the restricted subnets of the instance's project when it uses a network from another project.
	var instanceRestrictedSubnets []*net.IPNet
	if instanceProject.Name != n.project {
		instanceRestrictedSubnets, err = n.projectRestrictedSubnets(&instanceProject, n.config["network"])
		if err != nil {
			return err
		}
	}

	// Only the network's own project and unrestricted projects may use the network's SNAT address.
	snatAllowed := instanceProject.Name == n.project || shared.IsFalseOrEmpty(instanceProject.Config["restricted"])

	// Check if uplink has routed ingress anycast mode enabled, as this relaxes the overlap checks.
	ipv4UplinkAnycast := n.uplinkHasIngressRoutedAnycastIPv4(uplink)
	ipv6UplinkAnycast := n.uplinkHasIngressRoutedAnycastIPv6(uplink)

	for _, portExternalRoute := range portExternalRoutes {
		// Check the external port route is allowed within both the uplink's external routes and any
		// project restricted subnets.
		err = n.validateExternalSubnet(uplinkRoutes, projectRestrictedSubnets, portExternalRoute)
		if err != nil {
			return err
		}

		// Check the external port route is allowed within the instance project's restricted subnets too.
		if instanceRestrictedSubnets != nil {
			err = n.validateExternalSubnet(uplinkRoutes, instanceRestrictedSubnets, portExternalRoute)
			if err != nil {
				return err
			}
		}

		// Relax overlap checks if the external route's protocol has anycast mode enabled on the uplink.
		anycast := ipv4UplinkAnycast
		if portExternalRoute.IP.To4() == nil {
			anycast = ipv6UplinkAnycast
		}

		// Check the external port route doesn't fall within any existing OVN network external subnets.
		for _, externalSubnetUser := range externalSubnetsInUse {
			// Skip our own network's SNAT address (as it can be used for NICs in the network).
			// This is only allowed for the network's own project and unrestricted projects, as the
			// address is shared by all the instances behind the network's SNAT.
			if snatAllowed && externalSubnetUser.usageType == subnetUsageNetworkSNAT && externalSubnetUser.networkProject == n.project && externalSubnetUser.networkName == n.name {
				continue
			}

			if deviceInstance == nil {
				// Skip checking instance devices during profile validation, only do this when
				// an instance is supplied.
				if externalSubnetUser.instanceDevice != "" {
					continue
				}
			} else {
				// Skip our own NIC device.
				// An empty device name leaves all of the instance's own NICs out of the overlap checks.
				if externalSubnetUser.instanceProject == deviceInstance.Project().Name && externalSubnetUser.instanceName == deviceInstance.Name() && (deviceName == "" || externalSubnetUser.instanceDevice == deviceName) {
					continue
				}
			}

			if anycast {
				// External routes on the same network are managed by prefix and cannot be shared between NICs.
				if externalSubnetUser.usageType == subnetUsageInstance && externalSubnetUser.networkProject == n.project && externalSubnetUser.networkName == n.name && externalSubnetUser.subnet.String() == portExternalRoute.String() {
					return fmt.Errorf("External route %q is already used by another NIC on the same network", portExternalRoute.String())
				}

				continue
			}

			if SubnetContains(&externalSubnetUser.subnet, portExternalRoute) || SubnetContains(portExternalRoute, &externalSubnetUser.subnet) {
				// This error is purposefully vague so that it doesn't reveal any names of
				// resources potentially outside of the network's project.
				return fmt.Errorf("External subnet %q overlaps with another network or NIC", portExternalRoute.String())
			}
		}
	}

	return nil
}

// InstanceDevicePortAdd creates the logical switch port for an instance NIC, configures its IPs, DNS records,
// routes, and DNAT/SNAT rules. It is idempotent and can be called multiple times safely.
// In addition it also configures the security ACL port group memberships and default ACL rules.
// It accepts a list of ACLs being removed from the NIC device (if called as part of a NIC update).
// Returns the logical switch port name.
func (n *ovn) InstanceDevicePortAdd(opts *OVNInstanceNICSetupOpts, securityACLsRemove []string) (openvswitch.OVNSwitchPort, error) {
	if opts.InstanceUUID == "" {
		return "", errors.New("Instance UUID is required")
	}

	mac, err := net.ParseMAC(opts.DeviceConfig["hwaddr"])
	if err != nil {
		return "", err
	}

	internalRoutes, externalRoutes, err := n.instanceDevicePortRoutesParse(opts.DeviceConfig)
	if err != nil {
		return "", fmt.Errorf("Failed parsing NIC device routes: %w", err)
	}

	instancePortName := n.getInstanceDevicePortName(opts.InstanceUUID, opts.DeviceName)
	dhcpv4Subnet := n.DHCPv4Subnet()
	dhcpv6Subnet := n.DHCPv6Subnet()

	var staticIPs []net.IP

	revert := revert.New()
	defer revert.Fail()

	client, err := openvswitch.NewOVN(n.state.GlobalConfig.NetworkOVNNorthboundConnection(), n.state.GlobalConfig.NetworkOVNSSL)
	if err != nil {
		return "", fmt.Errorf("Failed getting OVN client: %w", err)
	}

	// Logical switch port setup section.
	{
		// Port will need dynamic IPs if DHCP is enabled on network or if the device has routes.
		needDynamicIPv4 := dhcpv4Subnet != nil || opts.DeviceConfig["ipv4.routes"] != "" || opts.DeviceConfig["ipv4.routes.external"] != ""
		needDynamicIPv6 := dhcpv6Subnet != nil || opts.DeviceConfig["ipv6.routes"] != "" || opts.DeviceConfig["ipv6.routes.external"] != ""

		for _, key := range []string{"ipv4.address", "ipv6.address"} {
			if opts.DeviceConfig[key] == "" {
				continue
			}

			ip := net.ParseIP(opts.DeviceConfig[key])
			if ip == nil {
				return "", fmt.Errorf("Invalid %s value %q", key, opts.DeviceConfig[key])
			}

			// Cancel the dynamic IP request if static IP is configured.
			if ip.To4() == nil {
				needDynamicIPv6 = false
			} else {
				needDynamicIPv4 = false
			}

			staticIPs = append(staticIPs, ip)
		}

		findDHCPOptionSet := func(options []openvswitch.OVNDHCPOptsSet, subnet net.IPNet) (optID openvswitch.OVNDHCPOptionsUUID, err error) {
			for _, option := range options {
				if option.CIDR.String() == subnet.String() {
					if optID != "" {
						return "", fmt.Errorf("Multiple matching DHCP option sets found for switch %q and subnet %q", n.getIntSwitchName(), subnet.String())
					}

					// Don't return here in order to check for duplicates to detect inconsistencies.
					optID = option.UUID
				}
			}

			if optID == "" {
				return "", fmt.Errorf("Could not find instance port DHCP options for subnet %q", subnet.String())
			}

			return optID, nil
		}

		var dhcpV4ID, dhcpv6ID openvswitch.OVNDHCPOptionsUUID

		if dhcpv4Subnet != nil || dhcpv6Subnet != nil {
			// Find existing DHCP options set for IPv4 and IPv6 and update them instead of adding sets.
			existingOpts, err := client.LogicalSwitchDHCPOptionsGet(n.getIntSwitchName())
			if err != nil {
				return "", fmt.Errorf("Failed getting existing DHCP settings for internal switch: %w", err)
			}

			if dhcpv4Subnet != nil {
				dhcpV4ID, err = findDHCPOptionSet(existingOpts, *dhcpv4Subnet)
				if err != nil {
					return "", err
				}
			}

			if dhcpv6Subnet != nil {
				dhcpv6ID, err = findDHCPOptionSet(existingOpts, *dhcpv6Subnet)
				if err != nil {
					return "", err
				}
			}
		}

		// If port only needs dynamic IPv6 address then generate EUI64 address and request that statically.
		// This works around a limitation in OVN where we can only request dynamic IPs for both protocols.
		if !needDynamicIPv4 && needDynamicIPv6 {
			// Don't use dhcpv6Subnet here as it will be nil if ipv6.dhcp=false, but we still need to
			// parse the network IPv6 subnet when device has routes.
			_, subnet, err := n.parseRouterIntPortIPv6Net()
			if err != nil {
				return "", fmt.Errorf("Failed getting subnet for EUI64 for instance port %q: %w", mac.String(), err)
			}

			eui64IP, err := eui64.ParseMAC(subnet.IP, mac)
			if err != nil {
				return "", fmt.Errorf("Failed generating EUI64 for instance port %q: %w", mac.String(), err)
			}

			// Add EUI64 to list of static IPs for instance port.
			staticIPs = append(staticIPs, eui64IP)
		}

		var nestedPortParentName openvswitch.OVNSwitchPort
		var nestedPortVLAN uint16
		if opts.DeviceConfig["nested"] != "" {
			nestedPortParentName = n.getInstanceDevicePortName(opts.InstanceUUID, opts.DeviceConfig["nested"])
			nestedPortVLANInt64, err := strconv.ParseUint(opts.DeviceConfig["vlan"], 10, 16)
			if err != nil {
				return "", fmt.Errorf("Invalid VLAN ID %q: %w", opts.DeviceConfig["vlan"], err)
			}

			nestedPortVLAN = uint16(nestedPortVLANInt64)
		}

		// Add port with mayExist set to true, so that if instance port already exists, we don't fail and
		// continue below to configure the port as needed.
		err = client.LogicalSwitchPortAdd(n.getIntSwitchName(), instancePortName, &openvswitch.OVNSwitchPortOpts{
			DHCPv4OptsID: dhcpV4ID,
			DHCPv6OptsID: dhcpv6ID,
			MAC:          mac,
			IPs:          staticIPs,
			DynamicIPs:   len(staticIPs) == 0 && (needDynamicIPv4 || needDynamicIPv6),
			Parent:       nestedPortParentName,
			VLAN:         nestedPortVLAN,
			Location:     n.state.ServerName,
		}, true)
		if err != nil {
			return "", err
		}

		revert.Add(func() { _ = client.LogicalSwitchPortDelete(instancePortName) })
	}

	// Add DNS records for port's IPs, and retrieve the IP addresses used.
	var dnsIPv4, dnsIPv6 net.IP
	dnsIPs := make([]net.IP, 0, 2)

	// checkAndStoreIP checks if the supplied IP is valid and can be used for a missing DNS IP.
	// If the found IP is needed, stores into the relevant dnsIPv{X} variable and into dnsIPs slice.
	checkAndStoreIP := func(ip net.IP) {
		if ip != nil {
			isV4 := ip.To4() != nil
			if dnsIPv4 == nil && isV4 {
				dnsIPv4 = ip
			} else if dnsIPv6 == nil && !isV4 {
				dnsIPv6 = ip
			}

			dnsIPs = append(dnsIPs, ip)
		}
	}

	// Populate DNS IP variables with any static IPs first before checking if we need to extract dynamic IPs.
	for _, staticIP := range staticIPs {
		checkAndStoreIP(staticIP)
	}

	// Get dynamic IPs for switch port if any IPs not assigned statically.
	if dnsIPv4 == nil || dnsIPv6 == nil {
		var dynamicIPs []net.IP

		// Retry a few times in case port has not yet allocated dynamic IPs.
		for range 5 {
			dynamicIPs, err = client.LogicalSwitchPortDynamicIPs(instancePortName)
			if err != nil {
				return "", err
			}

			if len(dynamicIPs) > 0 {
				break
			}

			time.Sleep(250 * time.Millisecond)
		}

		for _, dynamicIP := range dynamicIPs {
			// Try and find the first IPv4 and IPv6 addresses from the dynamic address list.
			checkAndStoreIP(dynamicIP)
		}

		// Check, after considering all dynamic IPs, whether we have got the required ones.
		if (dnsIPv4 == nil && dhcpv4Subnet != nil) || (dnsIPv6 == nil && dhcpv6Subnet != nil) {
			return "", errors.New("Insufficient dynamic addresses allocated")
		}
	}

	dnsName := fmt.Sprintf("%s.%s", opts.DNSName, n.getDomainName())
	dnsUUID, err := client.LogicalSwitchPortSetDNS(n.getIntSwitchName(), instancePortName, dnsName, dnsIPs)
	if err != nil {
		return "", fmt.Errorf("Failed setting DNS for %q: %w", dnsName, err)
	}

	revert.Add(func() { _ = client.LogicalSwitchPortDeleteDNS(n.getIntSwitchName(), dnsUUID, false) })

	// Publish NIC's IPs on uplink network if NAT is disabled and using l2proxy ingress mode on uplink.
	if slices.Contains([]string{"l2proxy", ""}, opts.UplinkConfig["ovn.ingress_mode"]) {
		for _, k := range []string{"ipv4.nat", "ipv6.nat"} {
			if shared.IsTrue(n.config[k]) {
				continue
			}

			// Select the correct destination IP from the DNS records.
			var ip net.IP

			switch k {
			case "ipv4.nat":
				ip = dnsIPv4
			case "ipv6.nat":
				ip = dnsIPv6
			}

			if ip == nil {
				continue // No qualifying target IP from DNS records.
			}

			err = client.LogicalRouterDNATSNATAdd(n.getRouterName(), ip, ip, true, true)
			if err != nil {
				return "", err
			}

			revert.Add(func() { _ = client.LogicalRouterDNATSNATDelete(n.getRouterName(), ip) })
		}
	}

	routes := make([]openvswitch.OVNRouterRoute, 0, len(internalRoutes)+len(externalRoutes))

	// In l3only mode we add the instance port's IPs as static routes to the router.
	if shared.IsTrue(n.config["ipv4.l3only"]) && dnsIPv4 != nil {
		ipNet := IPToNet(dnsIPv4)
		internalRoutes = append(internalRoutes, &ipNet)
	}

	if shared.IsTrue(n.config["ipv6.l3only"]) && dnsIPv6 != nil {
		ipNet := IPToNet(dnsIPv6)
		internalRoutes = append(internalRoutes, &ipNet)
	}

	// Add each internal route (using the IPs set for DNS as target).
	for _, internalRoute := range internalRoutes {
		targetIP := dnsIPv4
		if internalRoute.IP.To4() == nil {
			targetIP = dnsIPv6
		}

		if targetIP == nil {
			return "", fmt.Errorf("Cannot add static route for %q as target IP is not set", internalRoute.String())
		}

		routes = append(routes, openvswitch.OVNRouterRoute{
			Prefix:  *internalRoute,
			NextHop: targetIP,
			Port:    n.getRouterIntPortName(),
		})
	}

	// Add each external route (using the IPs set for DNS as target).
	for _, externalRoute := range externalRoutes {
		targetIP := dnsIPv4
		if externalRoute.IP.To4() == nil {
			targetIP = dnsIPv6
		}

		if targetIP == nil {
			return "", fmt.Errorf("Cannot add static route for %q as target IP is not set", externalRoute.String())
		}

		routes = append(routes, openvswitch.OVNRouterRoute{
			Prefix:  *externalRoute,
			NextHop: targetIP,
			Port:    n.getRouterIntPortName(),
		})

		// When using l2proxy ingress mode on uplink, in order to advertise the external route to the
		// uplink network using proxy ARP/NDP we need to add a stateless dnat_and_snat rule (as to my
		// knowledge this is the only way to get the OVN router to respond to ARP/NDP requests for IPs that
		// it doesn't actually have). However we have to add each IP in the external route individually as
		// DNAT doesn't support whole subnets.
		if slices.Contains([]string{"l2proxy", ""}, opts.UplinkConfig["ovn.ingress_mode"]) {
			err = SubnetIterate(externalRoute, func(ip net.IP) error {
				err = client.LogicalRouterDNATSNATAdd(n.getRouterName(), ip, ip, true, true)
				if err != nil {
					return err
				}

				revert.Add(func() { _ = client.LogicalRouterDNATSNATDelete(n.getRouterName(), ip) })

				return nil
			})
			if err != nil {
				return "", err
			}
		}
	}

	if len(routes) > 0 {
		// Don't replace another NIC's or a peered network's route on the local router. Its default and
		// discard routes may be replaced, they are restored when the NIC's routes are removed.
		existingRoutes, err := client.LogicalRouterRoutes(n.getRouterName())
		if err != nil {
			return "", fmt.Errorf("Failed getting static routes: %w", err)
		}

		err = ovnNICRouteConflict(existingRoutes, routes, n.getRouterExtPortName())
		if err != nil {
			return "", fmt.Errorf("Failed adding static routes: %w", err)
		}

		// Add routes to local router.
		err = client.LogicalRouterRouteAdd(n.getRouterName(), true, routes...)
		if err != nil {
			return "", err
		}

		routePrefixes := make([]net.IPNet, 0, len(routes))
		for _, route := range routes {
			routePrefixes = append(routePrefixes, route.Prefix)
		}

		revert.Add(func() {
			err := client.LogicalRouterRouteDelete(n.getRouterName(), routes...)
			if err == nil {
				_, _ = n.restoreRouterBaseRoutes(client, opts.UplinkConfig, routePrefixes)
			}
		})

		// Add routes to internal switch's address set for ACL usage.
		err = client.AddressSetAdd(acl.OVNIntSwitchPortGroupAddressSetPrefix(n.ID()), routePrefixes...)
		if err != nil {
			return "", fmt.Errorf("Failed adding switch address set entries: %w", err)
		}

		revert.Add(func() {
			// Keep the entries other NICs of the network still need.
			removePrefixes, err := n.nicPrefixesNotRoutedElsewhere(client, routePrefixes, routes)
			if err == nil {
				_ = client.AddressSetRemove(acl.OVNIntSwitchPortGroupAddressSetPrefix(n.ID()), removePrefixes...)
				_ = n.routerPoliciesRefresh(client, removePrefixes)
			}
		})

		err = n.routerPoliciesRefresh(client, routePrefixes)
		if err != nil {
			return "", err
		}

		routerIntPortIPv4, _, err := n.parseRouterIntPortIPv4Net()
		if err != nil {
			return "", fmt.Errorf("Failed parsing local router's peering port IPv4 Net: %w", err)
		}

		routerIntPortIPv6, _, err := n.parseRouterIntPortIPv6Net()
		if err != nil {
			return "", fmt.Errorf("Failed parsing local router's peering port IPv6 Net: %w", err)
		}

		// Add routes to peer routers, and security policies for each peer port on local router.
		err = n.forPeers(func(targetOVNNet *ovn) error {
			targetRouterName := targetOVNNet.getRouterName()
			targetRouterPort := targetOVNNet.getLogicalRouterPeerPortName(n.ID())
			targetRouterRoutes := make([]openvswitch.OVNRouterRoute, 0, len(routes))
			for _, route := range routes {
				nexthop := routerIntPortIPv4
				if route.Prefix.IP.To4() == nil {
					nexthop = routerIntPortIPv6
				}

				if nexthop == nil {
					continue // Skip routes that cannot be supported by local router.
				}

				targetRouterRoutes = append(targetRouterRoutes, openvswitch.OVNRouterRoute{
					Prefix:  route.Prefix,
					NextHop: nexthop,
					Port:    targetRouterPort,
				})
			}

			// Don't replace the peer network's own routes, such as its default route.
			existingRoutes, err := client.LogicalRouterRoutes(targetRouterName)
			if err != nil {
				return fmt.Errorf("Failed getting static routes of peer network %q in project %q: %w", targetOVNNet.Name(), targetOVNNet.Project(), err)
			}

			err = ovnRouteConflict(existingRoutes, targetRouterRoutes)
			if err != nil {
				return fmt.Errorf("Failed adding static routes to peer network %q in project %q: %w", targetOVNNet.Name(), targetOVNNet.Project(), err)
			}

			err = client.LogicalRouterRouteAdd(targetRouterName, true, targetRouterRoutes...)
			if err != nil {
				return fmt.Errorf("Failed adding static routes to peer network %q in project %q: %w", targetOVNNet.Name(), targetOVNNet.Project(), err)
			}

			revert.Add(func() {
				// Keep the routes other NICs of the network still need.
				removePrefixes, err := n.nicPrefixesNotRoutedElsewhere(client, routePrefixes, routes)
				if err != nil {
					return
				}

				removeRoutes := make([]openvswitch.OVNRouterRoute, 0, len(removePrefixes))
				for _, targetRouterRoute := range targetRouterRoutes {
					if slices.ContainsFunc(removePrefixes, func(prefix net.IPNet) bool { return prefix.String() == targetRouterRoute.Prefix.String() }) {
						removeRoutes = append(removeRoutes, targetRouterRoute)
					}
				}

				_ = client.LogicalRouterRouteDelete(targetRouterName, removeRoutes...)
			})

			return nil
		})
		if err != nil {
			return "", err
		}
	}

	// Merge network and NIC assigned security ACL lists.
	netACLNames := shared.SplitNTrimSpace(n.config["security.acls"], ",", -1, true)
	nicACLNames := shared.SplitNTrimSpace(opts.DeviceConfig["security.acls"], ",", -1, true)

	for _, aclName := range netACLNames {
		if !slices.Contains(nicACLNames, aclName) {
			nicACLNames = append(nicACLNames, aclName)
		}
	}

	// Apply Security ACL port group settings.
	addChangeSet := map[openvswitch.OVNPortGroup][]openvswitch.OVNSwitchPortUUID{}
	removeChangeSet := map[openvswitch.OVNPortGroup][]openvswitch.OVNSwitchPortUUID{}

	// Get logical port UUID.
	portUUID, err := client.LogicalSwitchPortUUID(instancePortName)
	if err != nil {
		return "", fmt.Errorf("Failed getting logical port UUID for security ACL removal: %w", err)
	}

	if portUUID == "" {
		return "", errors.New("Empty logical port UUID for security ACL removal")
	}

	// Add NIC port to network port group (this includes the port in the @internal subject for ACL rules).
	acl.OVNPortGroupInstanceNICSchedule(portUUID, addChangeSet, acl.OVNIntSwitchPortGroupName(n.ID()))
	n.logger.Debug("Scheduled logical port for network port group addition", logger.Ctx{"portGroup": acl.OVNIntSwitchPortGroupName(n.ID()), "port": instancePortName})

	if len(nicACLNames) > 0 || len(securityACLsRemove) > 0 {
		var aclNameIDs map[string]int64

		err = n.state.DB.Cluster.Transaction(context.TODO(), func(ctx context.Context, tx *db.ClusterTx) error {
			// Get map of ACL names to DB IDs (used for generating OVN port group names).
			aclNameIDs, err = tx.GetNetworkACLIDsByNames(ctx, n.Project())

			return err
		})
		if err != nil {
			return "", fmt.Errorf("Failed getting network ACL IDs for security ACL setup: %w", err)
		}

		// Add port to ACLs requested.
		if len(nicACLNames) > 0 {
			// Request our network is setup with the specified ACLs.
			aclNets := map[string]acl.NetworkACLUsage{
				n.Name(): {Name: n.Name(), Type: n.Type(), ID: n.ID(), Config: n.Config()},
			}

			cleanup, err := acl.OVNEnsureACLs(context.TODO(), n.state, n.logger, client, n.Project(), aclNameIDs, aclNets, nicACLNames, false)
			if err != nil {
				return "", fmt.Errorf("Failed ensuring security ACLs are configured in OVN for instance: %w", err)
			}

			revert.Add(cleanup)

			for _, aclName := range nicACLNames {
				aclID, found := aclNameIDs[aclName]
				if !found {
					return "", fmt.Errorf("Cannot find security ACL ID for %q", aclName)
				}

				// Add NIC port to ACL port group and per-network ACL port group.
				portGroupName := acl.OVNACLPortGroupName(aclID)
				netPortGroupName := acl.OVNACLNetworkPortGroupName(aclID, n.ID())
				acl.OVNPortGroupInstanceNICSchedule(portUUID, addChangeSet, portGroupName, netPortGroupName)
				n.logger.Debug("Scheduled logical port for ACL port group addition", logger.Ctx{"networkACL": aclName, "portGroup": portGroupName, "netPortGroup": netPortGroupName, "port": instancePortName})
			}
		}

		// Remove port fom ACLs requested.
		for _, aclName := range securityACLsRemove {
			// Don't remove ACLs that are in the add ACLs list (there are possibly added from
			// the network assigned ACLs).
			if slices.Contains(nicACLNames, aclName) {
				continue
			}

			aclID, found := aclNameIDs[aclName]
			if !found {
				return "", fmt.Errorf("Cannot find security ACL ID for %q", aclName)
			}

			// Remove NIC port from ACL port group and per-network ACL port group.
			portGroupName := acl.OVNACLPortGroupName(aclID)
			netPortGroupName := acl.OVNACLNetworkPortGroupName(aclID, n.ID())
			acl.OVNPortGroupInstanceNICSchedule(portUUID, removeChangeSet, portGroupName, netPortGroupName)
			n.logger.Debug("Scheduled logical port for ACL port group removal", logger.Ctx{"networkACL": aclName, "portGroup": portGroupName, "netPortGroup": netPortGroupName, "port": instancePortName})
		}
	}

	// Add instance NIC switch port to port groups required. Always run this as the addChangeSet should always
	// be populated even if no ACLs being applied, because the NIC port needs to be added to the network level
	// port group.
	n.logger.Debug("Applying instance NIC port group member change sets")
	err = client.PortGroupMemberChange(addChangeSet, removeChangeSet)
	if err != nil {
		return "", fmt.Errorf("Failed applying OVN port group member change sets for instance NIC: %w", err)
	}

	// Set the automatic default ACL rule for the port.
	if len(nicACLNames) > 0 {
		ingressAction, ingressLogged := n.instanceDeviceACLDefaults(opts.DeviceConfig, "ingress")
		egressAction, egressLogged := n.instanceDeviceACLDefaults(opts.DeviceConfig, "egress")

		for actionKey, action := range map[string]string{"security.acls.default.ingress.action": ingressAction, "security.acls.default.egress.action": egressAction} {
			if opts.DeviceConfig[actionKey] != "" && opts.DeviceConfig[actionKey] != action {
				n.logger.Warn("Ignoring NIC default ACL action as the network has ACLs", logger.Ctx{"port": instancePortName, "key": actionKey, "nicAction": opts.DeviceConfig[actionKey], "networkAction": action})
			}
		}

		logPrefix := fmt.Sprintf("%s-%s", opts.InstanceUUID, opts.DeviceName)
		err = acl.OVNApplyInstanceNICDefaultRules(client, acl.OVNIntSwitchPortGroupName(n.ID()), logPrefix, instancePortName, ingressAction, ingressLogged, egressAction, egressLogged)
		if err != nil {
			return "", fmt.Errorf("Failed applying OVN default ACL rules for instance NIC: %w", err)
		}

		n.logger.Debug("Set NIC default rule", logger.Ctx{"port": instancePortName, "ingressAction": ingressAction, "ingressLogged": ingressLogged, "egressAction": egressAction, "egressLogged": egressLogged})
	} else {
		err = client.PortGroupPortClearACLRules(acl.OVNIntSwitchPortGroupName(n.ID()), instancePortName)
		if err != nil {
			return "", fmt.Errorf("Failed clearing OVN default ACL rules for instance NIC: %w", err)
		}

		n.logger.Debug("Cleared NIC default rule", logger.Ctx{"port": instancePortName})
	}

	revert.Success()
	return instancePortName, nil
}

// InstanceDevicePortStart is called after the host side of the device has been configured and the logical switch port is up.
// The passed deviceInstance can be used to trigger any post-start configuration.
func (n *ovn) InstanceDevicePortStart(deviceInstance instance.Instance) error {
	// Update any load balancer referencing this instance.
	err := n.loadBalancerUpdateForInstance(deviceInstance.Name())
	if err != nil {
		return fmt.Errorf("Failed updating load balancer for instance: %w", err)
	}

	return nil
}

// hasACLs returns whether the network has ACLs of its own.
func (n *ovn) hasACLs() bool {
	return len(shared.SplitNTrimSpace(n.config["security.acls"], ",", -1, true)) > 0
}

// instanceDeviceACLDefaults returns the action and logging mode to use for the specified direction's default rule.
// If the security.acls.default.{in,e}gress.action or security.acls.default.{in,e}gress.logged settings are not
// specified in the NIC device config, then the settings on the network are used, and if not specified there then
// it returns "reject" and false respectively.
// The action of a network with ACLs can't be overridden, as it also decides how those ACLs are ordered.
func (n *ovn) instanceDeviceACLDefaults(deviceConfig deviceConfig.Device, direction string) (string, bool) {
	actionKey := fmt.Sprintf("security.acls.default.%s.action", direction)
	defaults := map[string]string{
		actionKey: "reject",
		fmt.Sprintf("security.acls.default.%s.logged", direction): "false",
	}

	for k := range defaults {
		if deviceConfig[k] != "" && (k != actionKey || !n.hasACLs()) {
			defaults[k] = deviceConfig[k]
		} else if n.config[k] != "" {
			defaults[k] = n.config[k]
		}
	}

	return defaults[actionKey], shared.IsTrue(defaults[fmt.Sprintf("security.acls.default.%s.logged", direction)])
}

// instanceDeviceStoredConfigs returns the stored configs of the device for an existing instance or matching profiles.
func (n *ovn) instanceDeviceStoredConfigs(projectName string, deviceInstance instance.Instance, deviceName string) ([]map[string]string, error) {
	var storedConfigs []map[string]string

	if deviceInstance != nil {
		dev, found := deviceInstance.ExpandedDevices()[deviceName]
		if found {
			storedConfigs = append(storedConfigs, dev)
		}

		dev, found = deviceInstance.LocalDevices()[deviceName]
		if found {
			storedConfigs = append(storedConfigs, dev)
		}

		return storedConfigs, nil
	}

	err := n.state.DB.Cluster.Transaction(context.TODO(), func(ctx context.Context, tx *db.ClusterTx) error {
		profiles, err := dbCluster.GetProfiles(ctx, tx.Tx(), dbCluster.ProfileFilter{Project: &projectName})
		if err != nil {
			return err
		}

		profileDevices, err := dbCluster.GetDevices(ctx, tx.Tx(), "profile")
		if err != nil {
			return err
		}

		for _, profile := range profiles {
			devices := profileDevices[profile.ID]
			for _, dev := range devices {
				if dev.Name == deviceName && dev.Type == dbCluster.TypeNIC && dev.Config["network"] == n.name {
					storedConfigs = append(storedConfigs, dev.Config)
				}
			}
		}

		return nil
	})
	if err != nil {
		return nil, err
	}

	return storedConfigs, nil
}

// InstanceDevicePortValidateACLDefaults checks that the NIC doesn't change the default action of a network with ACLs.
func (n *ovn) InstanceDevicePortValidateACLDefaults(instanceProject api.Project, deviceInstance instance.Instance, deviceName string, devConfig deviceConfig.Device) error {
	if !n.hasACLs() {
		return nil
	}

	for _, direction := range []string{"ingress", "egress"} {
		actionKey := fmt.Sprintf("security.acls.default.%s.action", direction)
		netAction, _ := n.instanceDeviceACLDefaults(nil, direction)
		if devConfig[actionKey] == "" || devConfig[actionKey] == netAction {
			continue
		}

		// Values stored before the network got its ACLs are kept (and ignored) so that existing instances remain valid.
		storedConfigs, err := n.instanceDeviceStoredConfigs(project.ProfileProjectFromRecord(&instanceProject), deviceInstance, deviceName)
		if err != nil {
			return err
		}

		if slices.ContainsFunc(storedConfigs, func(storedConfig map[string]string) bool { return storedConfig[actionKey] == devConfig[actionKey] }) {
			continue
		}

		return fmt.Errorf("NIC %q must be %q or unset as network %q has ACLs", actionKey, netAction, n.name)
	}

	return nil
}

// InstanceDevicePortIsUp returns whether the logical switch port is bound to a chassis and up.
func (n *ovn) InstanceDevicePortIsUp(client *openvswitch.OVN, instanceUUID string, deviceName string) (bool, error) {
	if instanceUUID == "" {
		return false, errors.New("Instance UUID is required")
	}

	instancePortName := n.getInstanceDevicePortName(instanceUUID, deviceName)

	portUp, err := client.LogicalSwitchPortIsUp(instancePortName)
	if err != nil {
		return false, fmt.Errorf("Failed getting OVN switch port status: %w", err)
	}

	return portUp, nil
}

// InstanceDevicePortIPs returns the allocated IPs for a device port.
func (n *ovn) InstanceDevicePortIPs(instanceUUID string, deviceName string) ([]net.IP, error) {
	if instanceUUID == "" {
		return nil, errors.New("Instance UUID is required")
	}

	client, err := openvswitch.NewOVN(n.state.GlobalConfig.NetworkOVNNorthboundConnection(), n.state.GlobalConfig.NetworkOVNSSL)
	if err != nil {
		return nil, fmt.Errorf("Failed getting OVN client: %w", err)
	}

	instancePortName := n.getInstanceDevicePortName(instanceUUID, deviceName)

	devIPs, err := client.LogicalSwitchPortIPs(instancePortName)
	if err != nil {
		return nil, fmt.Errorf("Failed getting OVN switch port IPs: %w", err)
	}

	return devIPs, nil
}

// InstanceDevicePortRemove unregisters the NIC device in the OVN database by removing the DNS entry that should
// have been created during InstanceDevicePortAdd(). If the DNS record exists at remove time then this indicates
// the NIC device was successfully added and this function also clears any DHCP reservations for the NIC's IPs.
func (n *ovn) InstanceDevicePortRemove(opts *OVNInstanceNICSetupOpts) error {
	instancePortName := n.getInstanceDevicePortName(opts.InstanceUUID, opts.DeviceName)

	client, err := openvswitch.NewOVN(n.state.GlobalConfig.NetworkOVNNorthboundConnection(), n.state.GlobalConfig.NetworkOVNSSL)
	if err != nil {
		return fmt.Errorf("Failed getting OVN client: %w", err)
	}

	portLocation, err := client.LogicalSwitchPortLocationGet(instancePortName)
	if err != nil {
		return fmt.Errorf("Failed getting instance switch port options: %w", err)
	}

	// Don't delete logical switch port if already active on another chassis (i.e during live cluster move).
	if portLocation != "" && portLocation != n.state.ServerName {
		return nil
	}

	// Update any load balancer referencing this instance.
	err = n.loadBalancerUpdateForInstance(opts.DNSName)
	if err != nil {
		return fmt.Errorf("Failed updating load balancer for instance: %w", err)
	}

	n.logger.Debug("Deleting instance port", logger.Ctx{"port": instancePortName})

	internalRoutes, externalRoutes, err := n.instanceDevicePortRoutesParse(opts.DeviceConfig)
	if err != nil {
		return fmt.Errorf("Failed parsing NIC device routes: %w", err)
	}

	var uplink *api.Network

	err = n.state.DB.Cluster.Transaction(context.TODO(), func(ctx context.Context, tx *db.ClusterTx) error {
		// Load uplink network config.
		_, uplink, _, err = tx.GetNetworkInAnyState(ctx, api.ProjectDefaultName, n.config["network"])

		return err
	})
	if err != nil {
		return fmt.Errorf("Failed loading uplink network %q: %w", n.config["network"], err)
	}

	// Get DNS records.
	dnsUUID, dnsIPs, err := client.LogicalSwitchPortGetDNS(instancePortName)
	if err != nil {
		return err
	}

	// Cleanup logical switch port and associated config.
	err = client.LogicalSwitchPortCleanup(instancePortName, n.getIntSwitchName(), acl.OVNIntSwitchPortGroupName(n.ID()), dnsUUID)
	if err != nil {
		return err
	}

	removeRoutes := make([]net.IPNet, 0, len(dnsIPs)+len(internalRoutes)+len(externalRoutes))
	var removeNATIPs []net.IP

	if len(dnsIPs) > 0 {
		// When using l3only mode the instance port's IPs are added as static routes to the router.
		// So try and remove these in case l3only is (or was) being used.
		for _, dnsIP := range dnsIPs {
			removeRoutes = append(removeRoutes, IPToNet(dnsIP))
		}

		// Delete any associated external IP DNAT rules for the DNS IPs.
		removeNATIPs = append(removeNATIPs, dnsIPs...)
	}

	// Delete internal routes.
	if len(internalRoutes) > 0 {
		for _, internalRoute := range internalRoutes {
			removeRoutes = append(removeRoutes, *internalRoute)
		}
	}

	// Delete external routes.
	for _, externalRoute := range externalRoutes {
		removeRoutes = append(removeRoutes, *externalRoute)

		// Remove the DNAT rules when using l2proxy ingress mode on uplink.
		if slices.Contains([]string{"l2proxy", ""}, uplink.Config["ovn.ingress_mode"]) {
			err = SubnetIterate(externalRoute, func(ip net.IP) error {
				removeNATIPs = append(removeNATIPs, ip)

				return nil
			})
			if err != nil {
				return err
			}
		}
	}

	if len(removeRoutes) > 0 {
		// Delete routes from local router (only those going to the port).
		routes := make([]openvswitch.OVNRouterRoute, 0, len(removeRoutes))
		for _, removeRoute := range removeRoutes {
			for _, dnsIP := range dnsIPs {
				if (dnsIP.To4() == nil) != (removeRoute.IP.To4() == nil) {
					continue
				}

				routes = append(routes, openvswitch.OVNRouterRoute{
					Prefix:  removeRoute,
					NextHop: dnsIP,
					Port:    n.getRouterIntPortName(),
				})
			}
		}

		err = client.LogicalRouterRouteDelete(n.getRouterName(), routes...)
		if err != nil {
			return err
		}

		// Restore the router's default and discard routes the NIC's routes replaced.
		existingRoutes, err := n.restoreRouterBaseRoutes(client, uplink.Config, removeRoutes)
		if err != nil {
			return fmt.Errorf("Failed restoring router routes: %w", err)
		}

		// The switch address set entries and the routes on peer routers are shared by all NICs of the
		// network, so only delete those no other NIC still routes, and keep the network's own subnets.
		sharedRoutes := ovnPrefixesNotRoutedElsewhere(removeRoutes, existingRoutes, routes, n.getRouterIntPortName(), n.ownSubnets())

		err = client.AddressSetRemove(acl.OVNIntSwitchPortGroupAddressSetPrefix(n.ID()), sharedRoutes...)
		if err != nil {
			return fmt.Errorf("Failed deleting switch address set entries: %w", err)
		}

		err = n.routerPoliciesRefresh(client, sharedRoutes)
		if err != nil {
			return err
		}

		// Delete routes from peer routers.
		err = n.forPeers(func(targetOVNNet *ovn) error {
			// Only delete the routes going through the peer port to our router.
			targetRouterName := targetOVNNet.getRouterName()
			targetRouterPort := targetOVNNet.getLogicalRouterPeerPortName(n.ID())
			targetRouterRoutes := make([]openvswitch.OVNRouterRoute, 0, len(sharedRoutes))
			for _, removeRoute := range sharedRoutes {
				targetRouterRoutes = append(targetRouterRoutes, openvswitch.OVNRouterRoute{
					Prefix: removeRoute,
					Port:   targetRouterPort,
				})
			}

			err = client.LogicalRouterRouteDelete(targetRouterName, targetRouterRoutes...)
			if err != nil {
				return fmt.Errorf("Failed deleting static routes from peer network %q in project %q: %w", targetOVNNet.Name(), targetOVNNet.Project(), err)
			}

			return nil
		})
		if err != nil {
			return err
		}
	}

	if len(removeNATIPs) > 0 {
		err = client.LogicalRouterDNATSNATDelete(n.getRouterName(), removeNATIPs...)
		if err != nil {
			return err
		}
	}

	revert := revert.New()
	defer revert.Fail()

	// Remove DNS record if exists.
	if dnsUUID != "" {
		err = client.LogicalSwitchPortDeleteDNS(n.getIntSwitchName(), dnsUUID, true)
		if err != nil {
			return fmt.Errorf("Failed deleting DNS record: %w", err)
		}
	}

	revert.Success()
	return nil
}

// DHCPv4Subnet returns the DHCPv4 subnet (if DHCP is enabled on network).
func (n *ovn) DHCPv4Subnet() *net.IPNet {
	// DHCP is disabled on this network (an empty ipv4.dhcp setting indicates enabled by default).
	if shared.IsFalse(n.config["ipv4.dhcp"]) {
		return nil
	}

	_, subnet, err := n.parseRouterIntPortIPv4Net()
	if err != nil {
		return nil
	}

	return subnet
}

// DHCPv6Subnet returns the DHCPv6 subnet (if DHCP or SLAAC is enabled on network).
func (n *ovn) DHCPv6Subnet() *net.IPNet {
	// DHCP is disabled on this network (an empty ipv6.dhcp setting indicates enabled by default).
	if shared.IsFalse(n.config["ipv6.dhcp"]) {
		return nil
	}

	_, subnet, err := n.parseRouterIntPortIPv6Net()
	if err != nil {
		return nil
	}

	if subnet != nil {
		ones, _ := subnet.Mask.Size()
		if ones > 64 {
			return nil // OVN only supports DHCPv6 allocated using EUI64 (which needs at least a /64).
		}
	}

	return subnet
}

// ovnNetworkExternalSubnets returns a list of external subnets used by OVN networks using the same uplink as this
// OVN network. OVN networks are considered to be using external subnets for their ipv4.address and/or ipv6.address
// if they have NAT disabled, and/or if they have external NAT addresses specified.
func (n *ovn) ovnNetworkExternalSubnets(ovnProjectNetworksWithOurUplink map[string][]*api.Network) ([]externalSubnetUsage, error) {
	externalSubnets := make([]externalSubnetUsage, 0)
	for netProject, networks := range ovnProjectNetworksWithOurUplink {
		for _, netInfo := range networks {
			for _, keyPrefix := range []string{"ipv4", "ipv6"} {
				// If NAT is disabled, then network subnet is an external subnet.
				if shared.IsFalseOrEmpty(netInfo.Config[keyPrefix+".nat"]) {
					key := keyPrefix + ".address"

					_, ipNet, err := net.ParseCIDR(netInfo.Config[key])
					if err != nil {
						continue // Skip invalid/unspecified network addresses.
					}

					externalSubnets = append(externalSubnets, externalSubnetUsage{
						subnet:         *ipNet,
						networkProject: netProject,
						networkName:    netInfo.Name,
						usageType:      subnetUsageNetwork,
					})
				}

				subnetSize := 128
				if keyPrefix == "ipv4" {
					subnetSize = 32
				}

				// Find any external subnets used for network SNAT.
				if netInfo.Config[keyPrefix+".nat.address"] != "" {
					key := keyPrefix + ".nat.address"

					_, ipNet, err := net.ParseCIDR(fmt.Sprintf("%s/%d", netInfo.Config[key], subnetSize))
					if err != nil {
						return nil, fmt.Errorf("Failed parsing %q of %q in project %q: %w", key, netInfo.Name, netProject, err)
					}

					externalSubnets = append(externalSubnets, externalSubnetUsage{
						subnet:         *ipNet,
						networkProject: netProject,
						networkName:    netInfo.Name,
						usageType:      subnetUsageNetworkSNAT,
					})
				}

				// Find the volatile IP for the network.
				if netInfo.Config[fmt.Sprintf("volatile.network.%s.address", keyPrefix)] != "" {
					key := fmt.Sprintf("volatile.network.%s.address", keyPrefix)

					_, ipNet, err := net.ParseCIDR(fmt.Sprintf("%s/%d", netInfo.Config[key], subnetSize))
					if err != nil {
						return nil, fmt.Errorf("Failed parsing %q of %q in project %q: %w", key, netInfo.Name, netProject, err)
					}

					externalSubnets = append(externalSubnets, externalSubnetUsage{
						subnet:         *ipNet,
						networkProject: netProject,
						networkName:    netInfo.Name,
						usageType:      subnetUsageVolatileIP,
					})
				}
			}
		}
	}

	return externalSubnets, nil
}

// ovnNICExternalRoutes returns a list of external routes currently used by OVN NICs that are connected to OVN
// networks that share the same uplink as this network uses.
func (n *ovn) ovnNICExternalRoutes(ovnProjectNetworksWithOurUplink map[string][]*api.Network) ([]externalSubnetUsage, error) {
	instances, err := n.instancesWithProjects()
	if err != nil {
		return nil, err
	}

	return ovnNICExternalRoutesFromInstances(instances, ovnProjectNetworksWithOurUplink), nil
}

// ovnNICExternalRoutesFromInstances returns the external routes of the OVN NICs of the instances that are
// connected to the OVN networks supplied.
func ovnNICExternalRoutesFromInstances(instances []ovnInstanceWithProject, ovnProjectNetworksWithOurUplink map[string][]*api.Network) []externalSubnetUsage {
	externalRoutes := make([]externalSubnetUsage, 0)

	for _, entry := range instances {
		inst := entry.inst

		// Get the instance's effective network project name.
		instNetworkProject := project.NetworkProjectFromRecord(&entry.project)
		devices := instancetype.ExpandInstanceDevices(inst.Devices.Clone(), inst.Profiles)

		// Iterate through each of the instance's devices, looking for OVN NICs that are linked to networks
		// that use our uplink.
		for devName, devConfig := range devices {
			if devConfig["type"] != "nic" {
				continue
			}

			// Check whether the NIC device references one of the OVN networks supplied.
			if !NICUsesNetwork(devConfig, ovnProjectNetworksWithOurUplink[instNetworkProject]...) {
				continue
			}

			// For OVN NICs that are connected to networks that use the same uplink as we do, check
			// if they have any external routes configured, and if so add them to the list to return.
			for _, key := range []string{"ipv4.routes.external", "ipv6.routes.external"} {
				for _, cidr := range shared.SplitNTrimSpace(devConfig[key], ",", -1, true) {
					_, ipNet, _ := net.ParseCIDR(cidr)
					if ipNet == nil {
						// Sip if NIC device doesn't have a valid route.
						continue
					}

					externalRoutes = append(externalRoutes, externalSubnetUsage{
						subnet:          *ipNet,
						networkProject:  instNetworkProject,
						networkName:     devConfig["network"],
						instanceProject: inst.Project,
						instanceName:    inst.Name,
						instanceDevice:  devName,
						usageType:       subnetUsageInstance,
					})
				}
			}
		}
	}

	return externalRoutes
}

// ovnProjectNetworksWithUplink accepts a map of all networks in all projects and returns a filtered map of OVN
// networks that use the uplink specified.
func (n *ovn) ovnProjectNetworksWithUplink(uplink string, projectNetworks map[string]map[int64]api.Network) map[string][]*api.Network {
	ovnProjectNetworksWithOurUplink := make(map[string][]*api.Network)
	for netProject, networks := range projectNetworks {
		for _, ni := range networks {
			network := ni // Local var creating pointer to rather than iterator.

			// Skip non-OVN networks or those networks that don't use the uplink specified.
			if network.Type != "ovn" || network.Config["network"] != uplink {
				continue
			}

			if ovnProjectNetworksWithOurUplink[netProject] == nil {
				ovnProjectNetworksWithOurUplink[netProject] = []*api.Network{&network}
			} else {
				ovnProjectNetworksWithOurUplink[netProject] = append(ovnProjectNetworksWithOurUplink[netProject], &network)
			}
		}
	}

	return ovnProjectNetworksWithOurUplink
}

// uplinkHasIngressRoutedAnycastIPv4 returns true if the uplink network has IPv4 routed ingress anycast enabled.
func (n *ovn) uplinkHasIngressRoutedAnycastIPv4(uplink *api.Network) bool {
	return shared.IsTrue(uplink.Config["ipv4.routes.anycast"]) && uplink.Config["ovn.ingress_mode"] == "routed"
}

// uplinkHasIngressRoutedAnycastIPv6 returns true if the uplink network has routed IPv6 ingress anycast enabled.
func (n *ovn) uplinkHasIngressRoutedAnycastIPv6(uplink *api.Network) bool {
	return shared.IsTrue(uplink.Config["ipv6.routes.anycast"]) && uplink.Config["ovn.ingress_mode"] == "routed"
}

// handleDependencyChange applies changes from uplink network if specific watched keys have changed.
func (n *ovn) handleDependencyChange(uplinkName string, uplinkConfig map[string]string, changedKeys []string) error {
	// Detect changes that need to be applied to the network.
	for _, k := range []string{"dns.nameservers"} {
		if slices.Contains(changedKeys, k) {
			n.logger.Debug("Applying changes from uplink network", logger.Ctx{"uplink": uplinkName})

			// Re-setup logical network in order to apply uplink changes.
			err := n.setup(true)
			if err != nil {
				return err
			}

			break // Only run setup once per notification (all changes will be applied).
		}
	}

	// Add or remove the instance NIC l2proxy DNAT_AND_SNAT rules if uplink's ovn.ingress_mode has changed.
	if slices.Contains(changedKeys, "ovn.ingress_mode") {
		n.logger.Debug("Applying ingress mode changes from uplink network to instance NICs", logger.Ctx{"uplink": uplinkName})

		client, err := openvswitch.NewOVN(n.state.GlobalConfig.NetworkOVNNorthboundConnection(), n.state.GlobalConfig.NetworkOVNSSL)
		if err != nil {
			return fmt.Errorf("Failed getting OVN client: %w", err)
		}

		if slices.Contains([]string{"l2proxy", ""}, uplinkConfig["ovn.ingress_mode"]) {
			// Get list of active switch ports (avoids repeated querying of OVN NB).
			activePorts, err := client.LogicalSwitchPorts(n.getIntSwitchName())
			if err != nil {
				return fmt.Errorf("Failed getting active ports: %w", err)
			}

			// Find all instance NICs that use this network, and re-add the logical OVN instance port.
			// This will restore the l2proxy DNAT_AND_SNAT rules.
			err = n.state.DB.Cluster.Transaction(context.TODO(), func(ctx context.Context, tx *db.ClusterTx) error {
				return tx.InstanceList(ctx, func(inst db.InstanceArgs, p api.Project) error {
					// Get the instance's effective network project name.
					instNetworkProject := project.NetworkProjectFromRecord(&p)

					// Skip instances who's effective network project doesn't match this network's
					// project.
					if n.Project() != instNetworkProject {
						return nil
					}

					devices := instancetype.ExpandInstanceDevices(inst.Devices.Clone(), inst.Profiles)

					// Iterate through each of the instance's devices, looking for NICs that are linked
					// this network.
					for devName, devConfig := range devices {
						if devConfig["type"] != "nic" || n.Name() != devConfig["network"] {
							continue
						}

						// Check if instance port exists, if not then we can skip.
						instanceUUID := inst.Config["volatile.uuid"]
						instancePortName := n.getInstanceDevicePortName(instanceUUID, devName)
						_, found := activePorts[instancePortName]
						if !found {
							continue // No need to update a port that isn't started yet.
						}

						if devConfig["hwaddr"] == "" {
							// Load volatile MAC if no static MAC specified.
							devConfig["hwaddr"] = inst.Config[fmt.Sprintf("volatile.%s.hwaddr", devName)]
						}

						// Re-add logical switch port to apply the l2proxy DNAT_AND_SNAT rules.
						n.logger.Debug("Re-adding instance OVN NIC port to apply ingress mode changes", logger.Ctx{"project": inst.Project, "instance": inst.Name, "device": devName})
						_, err = n.InstanceDevicePortAdd(&OVNInstanceNICSetupOpts{
							InstanceUUID: instanceUUID,
							DNSName:      inst.Name,
							DeviceName:   devName,
							DeviceConfig: devConfig,
							UplinkConfig: uplinkConfig,
						}, nil)
						if err != nil {
							n.logger.Error("Failed re-adding instance OVN NIC port", logger.Ctx{"project": inst.Project, "instance": inst.Name, "err": err})
							continue
						}
					}

					return nil
				})
			})
			if err != nil {
				return fmt.Errorf("Failed adding instance NIC ingress mode l2proxy rules: %w", err)
			}
		} else {
			// Remove all DNAT_AND_SNAT rules if not using l2proxy ingress mode, as currently we only
			// use DNAT_AND_SNAT rules for this feature so it is safe to do.
			err = client.LogicalRouterDNATSNATDeleteAll(n.getRouterName())
			if err != nil {
				return fmt.Errorf("Failed deleting instance NIC ingress mode l2proxy rules: %w", err)
			}
		}
	}

	return nil
}

// forwardFlattenVIPs flattens forwards into format compatible with OVN load balancers.
func (n *ovn) forwardFlattenVIPs(listenAddress net.IP, defaultTargetAddress net.IP, portMaps []*forwardPortMap) []openvswitch.OVNLoadBalancerVIP {
	var vips []openvswitch.OVNLoadBalancerVIP

	if defaultTargetAddress != nil {
		vips = append(vips, openvswitch.OVNLoadBalancerVIP{
			ListenAddress: listenAddress,
			Targets:       []openvswitch.OVNLoadBalancerTarget{{Address: defaultTargetAddress}},
		})
	}

	for _, portMap := range portMaps {
		targetPortsLen := len(portMap.target.ports)

		for i, lp := range portMap.listenPorts {
			targetPort := lp // Default to using same port as listen port for target port.

			if targetPortsLen == 1 {
				// If a single target port is specified, forward all listen ports to it.
				targetPort = portMap.target.ports[0]
			} else if targetPortsLen > 1 {
				// If more than 1 target port specified, use listen port index to get the
				// target port to use.
				targetPort = portMap.target.ports[i]
			}

			vips = append(vips, openvswitch.OVNLoadBalancerVIP{
				ListenAddress: listenAddress,
				Protocol:      portMap.protocol,
				ListenPort:    lp,
				Targets: []openvswitch.OVNLoadBalancerTarget{
					{
						Address: portMap.target.address,
						Port:    targetPort,
					},
				},
			})
		}
	}

	return vips
}

// allocateUplinkAddress performs common steps between creating network forwards and load balancers.
// This includes validating the provided listen address or auto-allocating one if needed.
func (n *ovn) allocateUplinkAddress(listenIPAddress net.IP) (net.IP, error) {
	// Load the project to get uplink network restrictions.
	var p *api.Project
	var uplink *api.Network
	var ipv4QuotaAvailable bool
	var ipv6QuotaAvailable bool

	err := n.state.DB.Cluster.Transaction(n.state.ShutdownCtx, func(ctx context.Context, tx *db.ClusterTx) error {
		project, err := dbCluster.GetProject(ctx, tx.Tx(), n.project)
		if err != nil {
			return fmt.Errorf("Failed loading network restrictions from project %q: %w", n.project, err)
		}

		p, err = project.ToAPI(ctx, tx.Tx())
		if err != nil {
			return fmt.Errorf("Failed loading network restrictions from project %q: %w", n.project, err)
		}

		// Get uplink routes.
		_, uplink, _, err = tx.GetNetworkInAnyState(ctx, api.ProjectDefaultName, n.config["network"])
		if err != nil {
			return fmt.Errorf("Failed loading uplink network %q: %w", n.config["network"], err)
		}

		// Check project quotas for uplink IPs in this uplink.
		ipv4QuotaAvailable, ipv6QuotaAvailable, err = n.projectUplinkIPQuotaAvailable(ctx, tx, p, uplink.Name, nil)
		return err
	})
	if err != nil {
		return nil, err
	}

	uplinkRoutes, err := n.uplinkRoutes(uplink)
	if err != nil {
		return nil, err
	}

	// Get project restricted routes.
	projectRestrictedSubnets, err := n.projectRestrictedSubnets(p, n.config["network"])
	if err != nil {
		return nil, err
	}

	usingIPV6 := listenIPAddress.To4() == nil

	// If there is no quota available for the required protocol, return an error.
	if usingIPV6 && !ipv6QuotaAvailable || !usingIPV6 && !ipv4QuotaAvailable {
		return nil, fmt.Errorf("Project quota for uplink IPs on network %q is exhausted", uplink.Name)
	}

	externalSubnetsInUse, err := n.getExternalSubnetInUse(n.config["network"])
	if err != nil {
		return nil, err
	}

	gatewaysInUse, err := n.getUplinkGatewayUsage()
	if err != nil {
		return nil, err
	}

	externalSubnetsInUse = append(externalSubnetsInUse, gatewaysInUse...)

	// We're auto-allocating the external IP address if the given listen address is unspecified.
	if listenIPAddress.IsUnspecified() {
		// Retrieve the raw address from listenAddressNet.
		proposedAddress := listenIPAddress.String()

		ipVersion := 4
		if proposedAddress == net.IPv6zero.String() {
			ipVersion = 6
		}

		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()

		listenIPAddress, err = n.randomExternalAddress(ctx, ipVersion, uplinkRoutes, projectRestrictedSubnets, externalSubnetsInUse, n.checkAddressNotInUse)
		if err != nil {
			return nil, fmt.Errorf("Failed allocating an IPv%d address: %w", ipVersion, err)
		}

		return listenIPAddress, nil
	}

	// Check if the listen address is an internal OVN IP and validate accordingly.
	isInternalAddr, err := n.checkInternalAddressNotInUse(listenIPAddress)
	if err != nil {
		return nil, err
	} else if isInternalAddr {
		// Listen address is an internal OVN IP and is safe to allocate at this point.
		return listenIPAddress, nil
	}

	// Use subnet instead of address to use validateExternalSubnet.
	listenAddressNet, err := ParseIPToNet(listenIPAddress.String())
	if err != nil {
		return nil, err
	}

	// Check if the listen address subnet is allowed within both the uplink's external routes and any
	// project restricted subnets.
	err = n.validateExternalSubnet(uplinkRoutes, projectRestrictedSubnets, listenAddressNet)
	if err != nil {
		return nil, err
	}

	isValid, err := n.checkAddressNotInUse(listenAddressNet, externalSubnetsInUse)
	if err != nil {
		return nil, err
	} else if !isValid {
		// This error is purposefully vague so that it doesn't reveal any names of
		// resources potentially outside of the network's project.
		return nil, fmt.Errorf("Listen address %q overlaps with another network or NIC", listenIPAddress.String())
	}

	return listenIPAddress, nil
}

// forwardValidate validates the forward request.
func (n *ovn) forwardValidate(listenAddress net.IP, forward api.NetworkForwardPut) ([]*forwardPortMap, error) {
	err := n.checkAddressNotInOVNRange(listenAddress)
	if err != nil {
		return nil, err
	}

	return n.common.forwardValidate(listenAddress, forward)
}

// ForwardCreate creates a network forward.
func (n *ovn) ForwardCreate(forward api.NetworkForwardsPost, clientType request.ClientType) (net.IP, error) {
	revert := revert.New()
	defer revert.Fail()

	var err error

	// Convert listen address to net.IP.
	listenIPAddress := net.ParseIP(forward.ListenAddress)
	if listenIPAddress == nil {
		return nil, fmt.Errorf("Failed parsing %q: Invalid IP representation", forward.ListenAddress)
	}

	if clientType == request.ClientTypeNormal {
		memberSpecific := false // OVN doesn't support per-member forwards.

		listenIPAddress, err = n.allocateUplinkAddress(listenIPAddress)
		if err != nil {
			return nil, err
		}

		// If address was automatically allocated, update the forward's listen address.
		forward.ListenAddress = listenIPAddress.String()

		portMaps, err := n.forwardValidate(listenIPAddress, forward.NetworkForwardPut)
		if err != nil {
			return nil, err
		}

		client, err := openvswitch.NewOVN(n.state.GlobalConfig.NetworkOVNNorthboundConnection(), n.state.GlobalConfig.NetworkOVNSSL)
		if err != nil {
			return nil, fmt.Errorf("Failed getting OVN client: %w", err)
		}

		var forwardID int64

		err = n.state.DB.Cluster.Transaction(context.TODO(), func(ctx context.Context, tx *db.ClusterTx) error {
			// Create forward DB record.
			forwardID, err = tx.CreateNetworkForward(ctx, n.ID(), memberSpecific, &forward)

			return err
		})
		if err != nil {
			return nil, err
		}

		revert.Add(func() {
			_ = n.state.DB.Cluster.Transaction(context.TODO(), func(ctx context.Context, tx *db.ClusterTx) error {
				return tx.DeleteNetworkForward(ctx, n.ID(), forwardID)
			})

			_ = client.LoadBalancerDelete(n.getLoadBalancerName(forward.ListenAddress))

			bgpOwner, err := n.bgpOwner()
			if err == nil {
				_ = n.forwardBGPSetupPrefixes(bgpOwner)
			}
		})

		vips := n.forwardFlattenVIPs(net.ParseIP(forward.ListenAddress), net.ParseIP(forward.Config["target_address"]), portMaps)

		err = client.LoadBalancerApply(n.getLoadBalancerName(forward.ListenAddress), []openvswitch.OVNRouter{n.getRouterName()}, []openvswitch.OVNSwitch{n.getIntSwitchName()}, vips...)
		if err != nil {
			return nil, fmt.Errorf("Failed applying OVN load balancer: %w", err)
		}

		// Notify all other members to refresh their BGP prefixes.
		notifier, err := cluster.NewOperationNotifier(n.state, n.state.Endpoints.NetworkCert(), n.state.ServerCert(), cluster.NotifyAll)
		if err != nil {
			return nil, err
		}

		err = notifier(func(member db.NodeInfo, client lxd.InstanceServer) error {
			op, err := client.UseProject(n.project).CreateNetworkForward(n.name, forward)
			if err == nil {
				err = op.Wait()
			}

			return err
		})
		if err != nil {
			return nil, err
		}
	}

	// Refresh exported BGP prefixes on local member.
	bgpOwner, err := n.bgpOwner()
	if err != nil {
		return nil, fmt.Errorf("Failed determining the BGP owner for the address forwards: %w", err)
	}

	err = n.forwardBGPSetupPrefixes(bgpOwner)
	if err != nil {
		return nil, fmt.Errorf("Failed applying BGP prefixes for address forwards: %w", err)
	}

	revert.Success()
	return listenIPAddress, nil
}

// ForwardUpdate updates a network forward.
func (n *ovn) ForwardUpdate(listenAddress string, req api.NetworkForwardPut, clientType request.ClientType) error {
	revert := revert.New()
	defer revert.Fail()

	if clientType == request.ClientTypeNormal {
		memberSpecific := false // OVN doesn't support per-member forwards.

		var curForwardID int64
		var curForward *api.NetworkForward

		err := n.state.DB.Cluster.Transaction(context.TODO(), func(ctx context.Context, tx *db.ClusterTx) error {
			var err error

			curForwardID, curForward, err = tx.GetNetworkForward(ctx, n.ID(), memberSpecific, listenAddress)

			return err
		})
		if err != nil {
			return err
		}

		portMaps, err := n.forwardValidate(net.ParseIP(curForward.ListenAddress), req)
		if err != nil {
			return err
		}

		curForwardEtagHash, err := util.EtagHash(curForward.Etag())
		if err != nil {
			return err
		}

		newForward := api.NetworkForward{
			ListenAddress: curForward.ListenAddress,
		}

		newForward.SetWritable(req)

		newForwardEtagHash, err := util.EtagHash(newForward.Etag())
		if err != nil {
			return err
		}

		if curForwardEtagHash == newForwardEtagHash {
			return nil // Nothing has changed.
		}

		client, err := openvswitch.NewOVN(n.state.GlobalConfig.NetworkOVNNorthboundConnection(), n.state.GlobalConfig.NetworkOVNSSL)
		if err != nil {
			return fmt.Errorf("Failed getting OVN client: %w", err)
		}

		vips := n.forwardFlattenVIPs(net.ParseIP(newForward.ListenAddress), net.ParseIP(newForward.Config["target_address"]), portMaps)
		err = client.LoadBalancerApply(n.getLoadBalancerName(newForward.ListenAddress), []openvswitch.OVNRouter{n.getRouterName()}, []openvswitch.OVNSwitch{n.getIntSwitchName()}, vips...)
		if err != nil {
			return fmt.Errorf("Failed applying OVN load balancer: %w", err)
		}

		revert.Add(func() {
			// Apply old settings to OVN on failure.
			portMaps, err := n.forwardValidate(net.ParseIP(curForward.ListenAddress), curForward.Writable())
			if err == nil {
				vips := n.forwardFlattenVIPs(net.ParseIP(curForward.ListenAddress), net.ParseIP(curForward.Config["target_address"]), portMaps)
				_ = client.LoadBalancerApply(n.getLoadBalancerName(curForward.ListenAddress), []openvswitch.OVNRouter{n.getRouterName()}, []openvswitch.OVNSwitch{n.getIntSwitchName()}, vips...)

				bgpOwner, err := n.bgpOwner()
				if err == nil {
					_ = n.forwardBGPSetupPrefixes(bgpOwner)
				}
			}
		})

		err = n.state.DB.Cluster.Transaction(context.TODO(), func(ctx context.Context, tx *db.ClusterTx) error {
			return tx.UpdateNetworkForward(ctx, n.ID(), curForwardID, newForward.Writable())
		})
		if err != nil {
			return err
		}

		revert.Add(func() {
			_ = n.state.DB.Cluster.Transaction(context.TODO(), func(ctx context.Context, tx *db.ClusterTx) error {
				return tx.UpdateNetworkForward(ctx, n.ID(), curForwardID, curForward.Writable())
			})
		})

		// Notify all other members to refresh their BGP prefixes.
		notifier, err := cluster.NewOperationNotifier(n.state, n.state.Endpoints.NetworkCert(), n.state.ServerCert(), cluster.NotifyAll)
		if err != nil {
			return err
		}

		err = notifier(func(member db.NodeInfo, client lxd.InstanceServer) error {
			op, err := client.UseProject(n.project).UpdateNetworkForward(n.name, curForward.ListenAddress, req, "")
			if err == nil {
				err = op.Wait()
			}

			return err
		})
		if err != nil {
			return err
		}
	}

	// Refresh exported BGP prefixes on local member.
	bgpOwner, err := n.bgpOwner()
	if err != nil {
		return fmt.Errorf("Failed determining the BGP owner for the address forwards: %w", err)
	}

	err = n.forwardBGPSetupPrefixes(bgpOwner)
	if err != nil {
		return fmt.Errorf("Failed applying BGP prefixes for address forwards: %w", err)
	}

	revert.Success()
	return nil
}

// ForwardDelete deletes a network forward.
func (n *ovn) ForwardDelete(listenAddress string, clientType request.ClientType) error {
	if clientType == request.ClientTypeNormal {
		memberSpecific := false // OVN doesn't support per-member forwards.

		var forwardID int64
		var forward *api.NetworkForward

		err := n.state.DB.Cluster.Transaction(context.TODO(), func(ctx context.Context, tx *db.ClusterTx) error {
			var err error

			forwardID, forward, err = tx.GetNetworkForward(ctx, n.ID(), memberSpecific, listenAddress)

			return err
		})
		if err != nil {
			return err
		}

		client, err := openvswitch.NewOVN(n.state.GlobalConfig.NetworkOVNNorthboundConnection(), n.state.GlobalConfig.NetworkOVNSSL)
		if err != nil {
			return fmt.Errorf("Failed getting OVN client: %w", err)
		}

		err = client.LoadBalancerDelete(n.getLoadBalancerName(forward.ListenAddress))
		if err != nil {
			return fmt.Errorf("Failed deleting OVN load balancer: %w", err)
		}

		err = n.state.DB.Cluster.Transaction(context.TODO(), func(ctx context.Context, tx *db.ClusterTx) error {
			return tx.DeleteNetworkForward(ctx, n.ID(), forwardID)
		})
		if err != nil {
			return err
		}

		// Notify all other members to refresh their BGP prefixes.
		notifier, err := cluster.NewOperationNotifier(n.state, n.state.Endpoints.NetworkCert(), n.state.ServerCert(), cluster.NotifyAll)
		if err != nil {
			return err
		}

		err = notifier(func(member db.NodeInfo, client lxd.InstanceServer) error {
			op, err := client.UseProject(n.project).DeleteNetworkForward(n.name, forward.ListenAddress)
			if err == nil {
				err = op.Wait()
			}

			return err
		})
		if err != nil {
			return err
		}
	}

	// Refresh exported BGP prefixes on local member.
	bgpOwner, err := n.bgpOwner()
	if err != nil {
		return fmt.Errorf("Failed determining the BGP owner for the address forwards: %w", err)
	}

	err = n.forwardBGPSetupPrefixes(bgpOwner)
	if err != nil {
		return fmt.Errorf("Failed applying BGP prefixes for address forwards: %w", err)
	}

	return nil
}

// loadBalancerFlattenVIPs flattens port maps into format compatible with OVN load balancers.
func (n *ovn) loadBalancerFlattenVIPs(listenAddress net.IP, portMaps []*loadBalancerPortMap) ([]openvswitch.OVNLoadBalancerVIP, error) {
	totalVIPs := 0
	for _, portMap := range portMaps {
		totalVIPs += len(portMap.listenPorts)
	}

	var vips = make([]openvswitch.OVNLoadBalancerVIP, 0, totalVIPs)
	for _, portMap := range portMaps {
		for i, lp := range portMap.listenPorts {
			vip := openvswitch.OVNLoadBalancerVIP{
				ListenAddress: listenAddress,
				Protocol:      portMap.protocol,
				ListenPort:    lp,
			}

			for _, target := range portMap.targets {
				targetPort := lp // Default to using same port as listen port for target port.
				targetPortsLen := len(target.ports)

				if targetPortsLen == 1 {
					// If a single target port is specified, forward all listen ports to it.
					targetPort = target.ports[0]
				} else if targetPortsLen > 1 {
					// If more than 1 target port specified, use listen port index to get the
					// target port to use.
					targetPort = target.ports[i]
				}

				loadBalancerTarget := openvswitch.OVNLoadBalancerTarget{
					Address: target.address,
					Port:    targetPort,
				}

				// Populate the instance's switch port if present.
				if target.instance != nil {
					loadBalancerTarget.SwitchPort = n.getInstanceDevicePortName(target.instance.uuid, target.instance.deviceName)
				}

				vip.Targets = append(vip.Targets, loadBalancerTarget)
			}

			if portMap.healthCheck != nil {
				healthCheck := openvswitch.OVNLoadBalancerHealthCheck{
					Interval:     portMap.healthCheck.interval,
					Timeout:      portMap.healthCheck.timeout,
					SuccessCount: portMap.healthCheck.successCount,
					FailureCount: portMap.healthCheck.failureCount,
				}

				var err error

				if listenAddress.To4() != nil {
					healthCheck.SourceAddress, _, err = n.parseRouterIntPortIPv4Net()
				} else {
					healthCheck.SourceAddress, _, err = n.parseRouterIntPortIPv6Net()
				}

				if err != nil {
					return nil, err
				}

				vip.HealthCheck = &healthCheck
			}

			vips = append(vips, vip)
		}
	}

	return vips, nil
}

// checkPoolHealthCheck checks the pool's health check settings and returns a health check struct if valid.
func (n *ovn) checkPoolHealthCheck(pool *api.NetworkLoadBalancerPool) (*loadBalancerHealthCheck, error) {
	// If health checks are disabled, return early.
	if shared.IsFalse(pool.Config["healthcheck"]) {
		return nil, nil
	}

	var err error

	// Use defaults if none are provided in the pool's config.
	// These are the values defined by OVN in https://github.com/ovn-org/ovn/blob/main/controller/pinctrl.c.
	healthCheckConfig := map[string]uint64{
		"healthcheck.interval":      5,
		"healthcheck.timeout":       3,
		"healthcheck.success_count": 1,
		"healthcheck.failure_count": 1,
	}

	for k := range healthCheckConfig {
		strVal, ok := pool.Config[k]
		if !ok {
			continue
		}

		bitSize := 64
		if k == "healthcheck.interval" || k == "healthcheck.timeout" {
			bitSize = 63
		}

		// We accept uint64 values for health check settings as OVN allows setting such high values.
		// However it's unlikely those are ever used in practice, so we accept converting using a slightly smaller bitSize
		// so some of the settings fit into an int64 when converted to time.Duration.
		healthCheckConfig[k], err = strconv.ParseUint(strVal, 10, bitSize)
		if err != nil {
			return nil, fmt.Errorf("Failed converting %q: %w", k, err)
		}
	}

	return &loadBalancerHealthCheck{
		interval:     time.Second * time.Duration(healthCheckConfig["healthcheck.interval"]),
		timeout:      time.Second * time.Duration(healthCheckConfig["healthcheck.timeout"]),
		successCount: healthCheckConfig["healthcheck.success_count"],
		failureCount: healthCheckConfig["healthcheck.failure_count"],
	}, nil
}

// poolHealthCheckSupported checks if the current OVN version supports our demands for configuring health checks.
func (n *ovn) poolHealthCheckSupported() error {
	client, err := openvswitch.NewOVN(n.state.GlobalConfig.NetworkOVNNorthboundConnection(), n.state.GlobalConfig.NetworkOVNSSL)
	if err != nil {
		return fmt.Errorf("Failed getting OVN client: %w", err)
	}

	nbVersion, err := client.GetNorthdVersion()
	if err != nil {
		return fmt.Errorf("Failed getting OVN northd version: %w", err)
	}

	// 25.09.90 is the first version that was shipped with support for using the network's router IP as source for health checks.
	// See patch https://mail.openvswitch.org/pipermail/ovs-dev/2026-February/429961.html.
	minVersion, err := version.NewDottedVersion("25.09.90")
	if err != nil {
		return fmt.Errorf("Failed parsing minimum OVN version: %w", err)
	}

	if nbVersion.Compare(minVersion) < 0 {
		return fmt.Errorf("Cannot use OVN version %q (< 25.09.90) to configure health checks", nbVersion)
	}

	return nil
}

// checkLoadBalancerPoolInstances check if any of the load balancer ports reference a pool of instances.
// It checks the instances in the pool and returns port maps for the respective parent load balancer.
// Instances which are stopped are filtered out and not included in the port maps.
// The targetCount is the number of targets in the port maps of the other port specifications, and
// the pool instance targets are added to it to enforce the load balancer target limit.
func (n *ovn) checkLoadBalancerPoolInstances(listenAddress net.IP, forward api.NetworkLoadBalancerPut, targetCount int64) ([]*loadBalancerPortMap, error) {
	healthCheckSupportedErr := n.poolHealthCheckSupported()
	var portMaps []*loadBalancerPortMap

	activeNICs, err := n.getLoadBalancerInstanceNICs()
	if err != nil {
		return nil, err
	}

	// Get a single OVN client to be used for probing port status.
	client, err := openvswitch.NewOVN(n.state.GlobalConfig.NetworkOVNNorthboundConnection(), n.state.GlobalConfig.NetworkOVNSSL)
	if err != nil {
		return nil, fmt.Errorf("Failed getting OVN client: %w", err)
	}

	for portSpecID, portSpec := range forward.Ports {
		if portSpec.TargetPool != "" {
			var pool *api.NetworkLoadBalancerPool

			err := n.state.DB.Cluster.Transaction(context.TODO(), func(ctx context.Context, tx *db.ClusterTx) error {
				var err error

				pool, err = n.getLoadBalancerPool(ctx, tx.Tx(), portSpec.TargetPool)
				return err
			})
			if err != nil {
				return nil, err
			}

			// If the pool protocol is unset, assume a default of "tcp".
			poolProtocol := pool.Config["protocol"]
			if poolProtocol == "" {
				poolProtocol = "tcp"
			}

			if poolProtocol != portSpec.Protocol {
				return nil, fmt.Errorf("Cannot use pool protocol %q with port protocol %q", poolProtocol, portSpec.Protocol)
			}

			listenPort, err := strconv.Atoi(portSpec.ListenPort)
			if err != nil {
				return nil, fmt.Errorf("Failed converting listen port %q to int: %w", portSpec.ListenPort, err)
			}

			portMap := loadBalancerPortMap{
				listenPorts: []uint64{uint64(listenPort)},
				protocol:    portSpec.Protocol,
				targets:     make([]forwardTarget, 0, len(pool.Instances)),
			}

			for _, poolInstance := range pool.Instances {
				// Load the instance from the DB by name.
				dbInst, err := instance.LoadByProjectAndName(n.state, n.project, poolInstance.Name)
				if err != nil {
					return nil, fmt.Errorf("Failed loading instance %q: %w", poolInstance.Name, err)
				}

				instanceUUID := dbInst.LocalConfig()["volatile.uuid"]
				instanceHasNICInNetwork := false

				// Find NICs connected to this network.
				for devName, devConfig := range dbInst.ExpandedDevices() {
					if devConfig["type"] != "nic" || !NICUsesNetwork(devConfig, &api.Network{Name: n.name}) {
						continue
					}

					instanceHasNICInNetwork = true

					// Check if the port is up.
					// We cannot add it as target to the load balancer as it might collide with an enabled health check.
					// When OVN sets up the health check's service monitor, it sets its initial status to "[]".
					// But only targets with a status of "offline" won't be considered as load balancer targets.
					// Therefore we skip down ports of offline instances to not cause the load balancer redirecting traffic to them.
					portUp, err := n.InstanceDevicePortIsUp(client, instanceUUID, devName)
					if err != nil {
						logger.Warn("Skipping load balancer pool instance as failed checking if its port is up", logger.Ctx{"instance": poolInstance.Name, "pool": pool.Name, "network": n.name, "err": err})
						continue
					}

					if !portUp {
						logger.Warn("Skipping load balancer pool instance as its port is not up", logger.Ctx{"instance": poolInstance.Name, "pool": pool.Name, "network": n.name})
						continue
					}

					devIPs, err := n.InstanceDevicePortIPs(instanceUUID, devName)
					if err != nil || len(devIPs) == 0 {
						logger.Warn("Skipping load balancer pool instance as it's missing an IP in network", logger.Ctx{"instance": poolInstance.Name, "pool": pool.Name, "network": n.name})
						continue
					}

					targetPort := pool.Config["target_port"]

					// An instance might use its own port.
					if poolInstance.TargetPort != "" {
						targetPort = poolInstance.TargetPort
					}

					// A specific target port on a pool's instance can only ever be referenced by a single load balancer pool.
					// This is because OVN doesn't support having the same instance port as a target in multiple load balancer pools.
					// The reason for this is because OVN would not create separate health checks for the target port.
					// But this is required as different pools could have different health check configuration (if any).
					// Different address families used for the same target port are allowed.
					for _, activeNIC := range activeNICs {
						vipIP := net.ParseIP(activeNIC.ListenAddress)

						// Same family if both are IPv4 or both are IPv6.
						sameAddressFamily := (vipIP.To4() != nil) == (listenAddress.To4() != nil)

						if activeNIC.InstanceName == poolInstance.Name && activeNIC.EffectiveTargetPort == targetPort && activeNIC.PoolName != pool.Name && activeNIC.Protocol == poolProtocol && sameAddressFamily {
							vipStr := net.JoinHostPort(activeNIC.ListenAddress, activeNIC.ListenPort)
							return nil, api.StatusErrorf(http.StatusBadRequest, "Instance %q with port %q and protocol %q is already in use by load balancer %q and pool %q", poolInstance.Name, activeNIC.EffectiveTargetPort, activeNIC.Protocol, vipStr, activeNIC.PoolName)
						}
					}

					targetPortInt, err := strconv.Atoi(targetPort)
					if err != nil {
						return nil, fmt.Errorf("Failed converting pool target port %q: %w", targetPort, err)
					}

					for _, ip := range devIPs {
						// Skip IPs that don't match the listen address family.
						if listenAddress.To4() != nil && ip.To4() == nil {
							continue
						} else if listenAddress.To4() == nil && ip.To4() != nil {
							continue
						}

						// Each pool port specification has a single listen port, so each address is one target.
						targetCount++
						if targetCount > loadBalancerMaxTargets {
							return nil, fmt.Errorf("Too many targets in port specification %d, a load balancer can have at most %d targets", portSpecID, loadBalancerMaxTargets)
						}

						portMap.targets = append(portMap.targets, forwardTarget{
							address: ip,
							instance: &forwardTargetInstance{
								name:       dbInst.Name(),
								uuid:       instanceUUID,
								deviceName: devName,
							},
							ports: []uint64{uint64(targetPortInt)},
						})
					}
				}

				if !instanceHasNICInNetwork {
					return nil, fmt.Errorf("Instance %q does not have a device in network %q", poolInstance.Name, n.name)
				}
			}

			// If the pool doesn't have any instances, don't bother creating a port map.
			if len(portMap.targets) == 0 {
				continue
			}

			// Check and configure the health check.
			portMap.healthCheck, err = n.checkPoolHealthCheck(pool)
			if err != nil {
				return nil, fmt.Errorf("Failed configuring load balancer health check for pool %q: %w", pool.Name, err)
			}

			if portMap.healthCheck != nil && healthCheckSupportedErr != nil {
				return nil, healthCheckSupportedErr
			}

			portMaps = append(portMaps, &portMap)
		}
	}

	return portMaps, nil
}

// loadBalancerValidate validates the load balancer request.
func (n *ovn) loadBalancerValidate(listenAddress net.IP, forward api.NetworkLoadBalancerPut) ([]*loadBalancerPortMap, error) {
	err := n.checkAddressNotInOVNRange(listenAddress)
	if err != nil {
		return nil, err
	}

	portMaps, err := n.common.loadBalancerValidate(listenAddress, forward)
	if err != nil {
		return nil, err
	}

	var targetCount int64
	for _, portMap := range portMaps {
		targetCount += int64(len(portMap.listenPorts)) * int64(len(portMap.targets))
	}

	portMapsPools, err := n.checkLoadBalancerPoolInstances(listenAddress, forward, targetCount)
	if err != nil {
		return nil, err
	}

	portMaps = append(portMaps, portMapsPools...)
	return portMaps, nil
}

// LoadBalancerCreate creates a network load balancer.
func (n *ovn) LoadBalancerCreate(loadBalancer api.NetworkLoadBalancersPost, clientType request.ClientType) (net.IP, error) {
	revert := revert.New()
	defer revert.Fail()

	var err error

	// Convert listen address to net.IP.
	listenIPAddress := net.ParseIP(loadBalancer.ListenAddress)
	if listenIPAddress == nil {
		return nil, fmt.Errorf("Failed parsing %q: Invalid IP representation", loadBalancer.ListenAddress)
	}

	if clientType == request.ClientTypeNormal {
		memberSpecific := false // OVN doesn't support per-member load balancers.

		listenIPAddress, err = n.allocateUplinkAddress(listenIPAddress)
		if err != nil {
			return nil, err
		}

		// If address was automatically allocated, update the load balancer's listen address.
		loadBalancer.ListenAddress = listenIPAddress.String()

		portMaps, err := n.loadBalancerValidate(listenIPAddress, loadBalancer.NetworkLoadBalancerPut)
		if err != nil {
			return nil, err
		}

		client, err := openvswitch.NewOVN(n.state.GlobalConfig.NetworkOVNNorthboundConnection(), n.state.GlobalConfig.NetworkOVNSSL)
		if err != nil {
			return nil, fmt.Errorf("Failed getting OVN client: %w", err)
		}

		var loadBalancerID int64

		err = n.state.DB.Cluster.Transaction(context.TODO(), func(ctx context.Context, tx *db.ClusterTx) error {
			// Create load balancer DB record.
			loadBalancerID, err = tx.CreateNetworkLoadBalancer(ctx, n.ID(), memberSpecific, &loadBalancer)

			return err
		})
		if err != nil {
			return nil, err
		}

		revert.Add(func() {
			_ = n.state.DB.Cluster.Transaction(context.TODO(), func(ctx context.Context, tx *db.ClusterTx) error {
				return tx.DeleteNetworkLoadBalancer(ctx, n.ID(), loadBalancerID)
			})

			_ = client.LoadBalancerDelete(n.getLoadBalancerName(loadBalancer.ListenAddress))

			bgpOwner, err := n.bgpOwner()
			if err == nil {
				_ = n.loadBalancerBGPSetupPrefixes(bgpOwner)
			}
		})

		vips, err := n.loadBalancerFlattenVIPs(net.ParseIP(loadBalancer.ListenAddress), portMaps)
		if err != nil {
			return nil, fmt.Errorf("Failed flattening load balancer VIPs: %w", err)
		}

		err = client.LoadBalancerApply(n.getLoadBalancerName(loadBalancer.ListenAddress), []openvswitch.OVNRouter{n.getRouterName()}, []openvswitch.OVNSwitch{n.getIntSwitchName()}, vips...)
		if err != nil {
			return nil, fmt.Errorf("Failed applying OVN load balancer: %w", err)
		}

		// Notify all other members to refresh their BGP prefixes.
		notifier, err := cluster.NewOperationNotifier(n.state, n.state.Endpoints.NetworkCert(), n.state.ServerCert(), cluster.NotifyAll)
		if err != nil {
			return nil, err
		}

		err = notifier(func(member db.NodeInfo, client lxd.InstanceServer) error {
			op, err := client.UseProject(n.project).CreateNetworkLoadBalancer(n.name, loadBalancer)
			if err == nil {
				err = op.Wait()
			}

			return err
		})
		if err != nil {
			return nil, err
		}
	}

	// Refresh exported BGP prefixes on local member.
	bgpOwner, err := n.bgpOwner()
	if err != nil {
		return nil, fmt.Errorf("Failed determining the BGP owner for the load balancers: %w", err)
	}

	err = n.loadBalancerBGPSetupPrefixes(bgpOwner)
	if err != nil {
		return nil, fmt.Errorf("Failed applying BGP prefixes for load balancers: %w", err)
	}

	revert.Success()
	return listenIPAddress, nil
}

// loadBalancerUpdateForInstance updates load balancers that reference this instance.
func (n *ovn) loadBalancerUpdateForInstance(instanceName string) error {
	// If any of the device's IP addresses have changed, update any load balancers
	// whose ports reference pools containing this instance.
	var pools []*api.NetworkLoadBalancerPool
	var loadBalancers map[int64]*api.NetworkLoadBalancer

	err := n.state.DB.Cluster.Transaction(context.TODO(), func(ctx context.Context, tx *db.ClusterTx) error {
		poolsDB, err := dbCluster.GetNetworksLoadBalancerPools(ctx, tx.Tx(), n.ID(), nil)
		if err != nil {
			return err
		}

		allConfigs, err := dbCluster.GetNetworksLoadBalancerPoolConfig(ctx, tx.Tx(), n.ID(), nil)
		if err != nil {
			return err
		}

		allInstances, err := dbCluster.GetNetworksLoadBalancerPoolInstances(ctx, tx.Tx(), nil)
		if err != nil {
			return err
		}

		pools = make([]*api.NetworkLoadBalancerPool, 0, len(poolsDB))

		for _, poolDB := range poolsDB {
			pool, err := poolDB.ToAPI(allConfigs, allInstances)
			if err != nil {
				return err
			}

			pools = append(pools, pool)
		}

		loadBalancers, err = tx.GetNetworkLoadBalancers(ctx, n.ID(), false)
		return err
	})
	if err != nil {
		return fmt.Errorf("Failed loading load balancer pools: %w", err)
	}

	// Find pools that reference this instance.
	poolNames := []string{}
	for _, pool := range pools {
		for _, poolInstance := range pool.Instances {
			if poolInstance.Name == instanceName {
				poolNames = append(poolNames, pool.Name)
				break
			}
		}
	}

	// Update load balancers whose ports reference affected pools.
	for _, loadBalancer := range loadBalancers {
		for _, port := range loadBalancer.Ports {
			if slices.Contains(poolNames, port.TargetPool) {
				n.logger.Debug("Updating load balancer using instance", logger.Ctx{"load_balancer": loadBalancer.ListenAddress, "instance": instanceName})

				err = n.loadBalancerUpdate(loadBalancer.ListenAddress, loadBalancer.Writable(), request.ClientTypeNormal, true)
				if err != nil {
					return fmt.Errorf("Failed updating load balancer %q: %w", loadBalancer.ListenAddress, err)
				}

				// Only need to update each load balancer once even if multiple ports match.
				break
			}
		}
	}

	return nil
}

// LoadBalancerUpdate updates a network load balancer.
// The update can be forced in case any of the referenced entities (like pools) got updated
// which require also an update of the parent load balancer.
func (n *ovn) loadBalancerUpdate(listenAddress string, req api.NetworkLoadBalancerPut, clientType request.ClientType, force bool) error {
	revert := revert.New()
	defer revert.Fail()

	if clientType == request.ClientTypeNormal {
		memberSpecific := false // OVN doesn't support per-member load balancers.

		var curLoadBalancerID int64
		var curLoadBalancer *api.NetworkLoadBalancer

		err := n.state.DB.Cluster.Transaction(context.TODO(), func(ctx context.Context, tx *db.ClusterTx) error {
			var err error

			curLoadBalancerID, curLoadBalancer, err = tx.GetNetworkLoadBalancer(ctx, n.ID(), memberSpecific, listenAddress)

			return err
		})
		if err != nil {
			return err
		}

		portMaps, err := n.loadBalancerValidate(net.ParseIP(curLoadBalancer.ListenAddress), req)
		if err != nil {
			return err
		}

		curForwardEtagHash, err := util.EtagHash(curLoadBalancer.Etag())
		if err != nil {
			return err
		}

		newLoadBalancer := api.NetworkLoadBalancer{
			ListenAddress: curLoadBalancer.ListenAddress,
		}

		newLoadBalancer.SetWritable(req)

		newLoadBalancerEtagHash, err := util.EtagHash(newLoadBalancer.Etag())
		if err != nil {
			return err
		}

		// In case a force update was requested, ignore the etag.
		if curForwardEtagHash == newLoadBalancerEtagHash && !force {
			return nil // Nothing has changed.
		}

		client, err := openvswitch.NewOVN(n.state.GlobalConfig.NetworkOVNNorthboundConnection(), n.state.GlobalConfig.NetworkOVNSSL)
		if err != nil {
			return fmt.Errorf("Failed getting OVN client: %w", err)
		}

		vips, err := n.loadBalancerFlattenVIPs(net.ParseIP(newLoadBalancer.ListenAddress), portMaps)
		if err != nil {
			return fmt.Errorf("Failed flattening load balancer VIPs: %w", err)
		}

		err = client.LoadBalancerApply(n.getLoadBalancerName(newLoadBalancer.ListenAddress), []openvswitch.OVNRouter{n.getRouterName()}, []openvswitch.OVNSwitch{n.getIntSwitchName()}, vips...)
		if err != nil {
			return fmt.Errorf("Failed applying OVN load balancer: %w", err)
		}

		revert.Add(func() {
			// Apply old settings to OVN on failure.
			portMaps, err := n.loadBalancerValidate(net.ParseIP(curLoadBalancer.ListenAddress), curLoadBalancer.Writable())
			if err == nil {
				vips, err := n.loadBalancerFlattenVIPs(net.ParseIP(curLoadBalancer.ListenAddress), portMaps)
				if err != nil {
					logger.Error("Failed flattening load balancer VIPs", logger.Ctx{"listen_address": curLoadBalancer.ListenAddress, "err": err})

					// Return early because passing an empty list of vips to LoadBalancerApply deletes the load balancer.
					return
				}

				_ = client.LoadBalancerApply(n.getLoadBalancerName(curLoadBalancer.ListenAddress), []openvswitch.OVNRouter{n.getRouterName()}, []openvswitch.OVNSwitch{n.getIntSwitchName()}, vips...)

				bgpOwner, err := n.bgpOwner()
				if err == nil {
					_ = n.loadBalancerBGPSetupPrefixes(bgpOwner)
				}
			}
		})

		err = n.state.DB.Cluster.Transaction(context.TODO(), func(ctx context.Context, tx *db.ClusterTx) error {
			return tx.UpdateNetworkLoadBalancer(ctx, n.ID(), curLoadBalancerID, newLoadBalancer.Writable())
		})
		if err != nil {
			return err
		}

		revert.Add(func() {
			_ = n.state.DB.Cluster.Transaction(context.TODO(), func(ctx context.Context, tx *db.ClusterTx) error {
				return tx.UpdateNetworkLoadBalancer(ctx, n.ID(), curLoadBalancerID, curLoadBalancer.Writable())
			})
		})

		// Notify all other members to refresh their BGP prefixes.
		notifier, err := cluster.NewOperationNotifier(n.state, n.state.Endpoints.NetworkCert(), n.state.ServerCert(), cluster.NotifyAll)
		if err != nil {
			return err
		}

		err = notifier(func(member db.NodeInfo, client lxd.InstanceServer) error {
			op, err := client.UseProject(n.project).UpdateNetworkLoadBalancer(n.name, curLoadBalancer.ListenAddress, req, "")
			if err == nil {
				err = op.Wait()
			}

			return err
		})
		if err != nil {
			return err
		}
	}

	// Refresh exported BGP prefixes on local member.
	bgpOwner, err := n.bgpOwner()
	if err != nil {
		return fmt.Errorf("Failed determining the BGP owner for the load balancers: %w", err)
	}

	err = n.loadBalancerBGPSetupPrefixes(bgpOwner)
	if err != nil {
		return fmt.Errorf("Failed applying BGP prefixes for load balancers: %w", err)
	}

	revert.Success()
	return nil
}

// LoadBalancerUpdate updates a network load balancer.
func (n *ovn) LoadBalancerUpdate(listenAddress string, req api.NetworkLoadBalancerPut, clientType request.ClientType) error {
	return n.loadBalancerUpdate(listenAddress, req, clientType, false)
}

// LoadBalancerDelete deletes a network load balancer.
func (n *ovn) LoadBalancerDelete(listenAddress string, clientType request.ClientType) error {
	if clientType == request.ClientTypeNormal {
		memberSpecific := false // OVN doesn't support per-member forwards.

		var loadBalancerID int64
		var forward *api.NetworkLoadBalancer

		err := n.state.DB.Cluster.Transaction(context.TODO(), func(ctx context.Context, tx *db.ClusterTx) error {
			var err error

			loadBalancerID, forward, err = tx.GetNetworkLoadBalancer(ctx, n.ID(), memberSpecific, listenAddress)

			return err
		})
		if err != nil {
			return err
		}

		client, err := openvswitch.NewOVN(n.state.GlobalConfig.NetworkOVNNorthboundConnection(), n.state.GlobalConfig.NetworkOVNSSL)
		if err != nil {
			return fmt.Errorf("Failed getting OVN client: %w", err)
		}

		err = client.LoadBalancerDelete(n.getLoadBalancerName(forward.ListenAddress))
		if err != nil {
			return fmt.Errorf("Failed deleting OVN load balancer: %w", err)
		}

		err = n.state.DB.Cluster.Transaction(context.TODO(), func(ctx context.Context, tx *db.ClusterTx) error {
			return tx.DeleteNetworkLoadBalancer(ctx, n.ID(), loadBalancerID)
		})
		if err != nil {
			return err
		}

		// Notify all other members to refresh their BGP prefixes.
		notifier, err := cluster.NewOperationNotifier(n.state, n.state.Endpoints.NetworkCert(), n.state.ServerCert(), cluster.NotifyAll)
		if err != nil {
			return err
		}

		err = notifier(func(member db.NodeInfo, client lxd.InstanceServer) error {
			op, err := client.UseProject(n.project).DeleteNetworkLoadBalancer(n.name, forward.ListenAddress)
			if err == nil {
				err = op.Wait()
			}

			return err
		})
		if err != nil {
			return err
		}
	}

	// Refresh exported BGP prefixes on local member.
	bgpOwner, err := n.bgpOwner()
	if err != nil {
		return fmt.Errorf("Failed determining the BGP owner for the load balancers: %w", err)
	}

	err = n.loadBalancerBGPSetupPrefixes(bgpOwner)
	if err != nil {
		return fmt.Errorf("Failed applying BGP prefixes for load balancers: %w", err)
	}

	return nil
}

// Leases returns a list of leases for the OVN network. Those are directly extracted from the OVN database.
// If projectName is empty, get leases from all projects.
func (n *ovn) Leases(projectName string, clientType request.ClientType) ([]api.NetworkLease, error) {
	var err error
	leases := []api.NetworkLease{}

	// If requested project matches network's project then include gateway IPs.
	if projectName == n.project || projectName == "" {
		// Add our own gateway IPs.
		for _, addr := range []string{n.config["ipv4.address"], n.config["ipv6.address"]} {
			ip, _, _ := net.ParseCIDR(addr)
			if ip != nil {
				leases = append(leases, api.NetworkLease{
					Hostname: n.Name() + ".gw",
					Address:  ip.String(),
					Type:     "gateway",
					Project:  n.project,
				})
			}
		}
	}

	// Get all the instances in the requested project that are connected to this network.
	var filter dbCluster.InstanceFilter
	if projectName != "" {
		filter = dbCluster.InstanceFilter{Project: &projectName}
	}

	err = UsedByInstanceDevices(n.state, n.Project(), n.Name(), n.Type(), func(inst db.InstanceArgs, nicName string, nicConfig map[string]string) error {
		// Get the instance UUID needed for OVN port name generation.
		instanceUUID := inst.Config["volatile.uuid"]
		if instanceUUID == "" {
			return nil
		}

		devIPs, err := n.InstanceDevicePortIPs(instanceUUID, nicName)
		if err != nil {
			return nil // There is likely no active port and so no leases.
		}

		// Fill in the hwaddr from volatile.
		if nicConfig["hwaddr"] == "" {
			nicConfig["hwaddr"] = inst.Config[fmt.Sprintf("volatile.%s.hwaddr", nicName)]
		}

		// Parse the MAC.
		hwAddr, _ := net.ParseMAC(nicConfig["hwaddr"])

		// Add the leases.
		for _, ip := range devIPs {
			leaseType := "dynamic"
			if nicConfig["ipv4.address"] == ip.String() || nicConfig["ipv6.address"] == ip.String() {
				leaseType = "static"
			}

			leases = append(leases, api.NetworkLease{
				Hostname: inst.Name,
				Address:  ip.String(),
				Hwaddr:   hwAddr.String(),
				Type:     leaseType,
				Location: inst.Node,
				Project:  inst.Project,
			})
		}

		return nil
	}, filter)
	if err != nil {
		return nil, err
	}

	return leases, nil
}

// PeerCreate creates a network peering.
func (n *ovn) PeerCreate(peer api.NetworkPeersPost) error {
	revert := revert.New()
	defer revert.Fail()

	// Perform create-time validation.

	// Default to network's project if target project not specified.
	if peer.TargetProject == "" {
		peer.TargetProject = n.Project()
	}

	// Target network name is required.
	if peer.TargetNetwork == "" {
		return api.StatusErrorf(http.StatusBadRequest, "Target network is required")
	}

	var peers map[int64]*api.NetworkPeer

	err := n.state.DB.Cluster.Transaction(context.TODO(), func(ctx context.Context, tx *db.ClusterTx) error {
		var err error

		// Check if there is an existing peer using the same name, or whether there is already a peering (in any
		// state) to the target network.
		peers, err = tx.GetNetworkPeers(ctx, n.ID())

		return err
	})
	if err != nil {
		return err
	}

	for _, existingPeer := range peers {
		if peer.Name == existingPeer.Name {
			return api.StatusErrorf(http.StatusConflict, "A peer for that name already exists")
		}

		if peer.TargetProject == existingPeer.TargetProject && peer.TargetNetwork == existingPeer.TargetNetwork {
			return api.StatusErrorf(http.StatusConflict, "A peer for that target network already exists")
		}
	}

	// Perform general (create and update) validation.
	err = n.peerValidate(peer.Name, &peer.NetworkPeerPut)
	if err != nil {
		return err
	}

	var peerID int64
	var mutualExists bool

	err = n.state.DB.Cluster.Transaction(context.TODO(), func(ctx context.Context, tx *db.ClusterTx) error { // Create peer DB record.
		peerID, mutualExists, err = tx.CreateNetworkPeer(ctx, n.ID(), &peer)

		return err
	})
	if err != nil {
		return err
	}

	revert.Add(func() {
		// Restore the target network's peer that got linked to ours as it was before.
		if mutualExists {
			_ = n.state.DB.Cluster.Transaction(context.TODO(), func(ctx context.Context, tx *db.ClusterTx) error {
				return tx.RestorePendingNetworkPeer(ctx, n.ID(), n.project, n.name, peer.TargetProject, peer.TargetNetwork)
			})
		}

		_ = n.state.DB.Cluster.DeleteNetworkPeer(n.ID(), peerID)
	})

	if mutualExists {
		var peerInfo *api.NetworkPeer

		err := n.state.DB.Cluster.Transaction(context.TODO(), func(ctx context.Context, tx *db.ClusterTx) error {
			// Load peering to get mutual peering info.
			_, peerInfo, err = tx.GetNetworkPeer(ctx, n.ID(), peer.Name)

			return err
		})
		if err != nil {
			return err
		}

		if peerInfo.Status != api.NetworkStatusCreated {
			return fmt.Errorf("Only peerings in %q state can be setup", api.NetworkStatusCreated)
		}

		client, err := openvswitch.NewOVN(n.state.GlobalConfig.NetworkOVNNorthboundConnection(), n.state.GlobalConfig.NetworkOVNSSL)
		if err != nil {
			return fmt.Errorf("Failed getting OVN client: %w", err)
		}

		activeLocalNICPorts, err := client.LogicalSwitchPorts(n.getIntSwitchName())
		if err != nil {
			return fmt.Errorf("Failed getting active NIC ports: %w", err)
		}

		var localNICRoutes []net.IPNet

		// Get routes on instance NICs connected to local network to be added as routes to target network.
		err = UsedByInstanceDevices(n.state, n.Project(), n.Name(), n.Type(), func(inst db.InstanceArgs, nicName string, nicConfig map[string]string) error {
			instancePortName := n.getInstanceDevicePortName(inst.Config["volatile.uuid"], nicName)
			_, found := activeLocalNICPorts[instancePortName]
			if !found {
				return nil // Don't add config for instance NICs that aren't started.
			}

			localNICRoutes = append(localNICRoutes, n.instanceNICGetRoutes(nicConfig)...)

			return nil
		})
		if err != nil {
			return fmt.Errorf("Failed getting instance NIC routes on local network: %w", err)
		}

		targetNet, err := LoadByName(n.state, peer.TargetProject, peer.TargetNetwork)
		if err != nil {
			return fmt.Errorf("Failed loading target network: %w", err)
		}

		targetOVNNet, ok := targetNet.(*ovn)
		if !ok {
			return errors.New("Target network is not ovn interface type")
		}

		opts, err := n.peerGetLocalOpts(localNICRoutes)
		if err != nil {
			return err
		}

		// Ensure local subnets and all active NIC routes are present in internal switch's address set.
		err = client.AddressSetAdd(acl.OVNIntSwitchPortGroupAddressSetPrefix(n.ID()), opts.TargetRouterRoutes...)
		if err != nil {
			return fmt.Errorf("Failed adding active NIC routes to switch address set: %w", err)
		}

		// Remove the peering's router security policies if setting it up fails. These run before the peering
		// is restored to pending in the database, so exclude it explicitly.
		revert.Add(func() {
			_ = targetOVNNet.logicalRouterPolicySetup(client, n.ID())
			_ = n.logicalRouterPolicySetup(client, targetOVNNet.ID())
		})

		err = n.peerSetup(client, targetOVNNet, *opts, true)
		if err != nil {
			return err
		}

		// Apply router security policies, now including the peering.
		err = n.logicalRouterPolicySetup(client)
		if err != nil {
			return fmt.Errorf("Failed applying local router security policy: %w", err)
		}
	}

	revert.Success()
	return nil
}

// peerGetLocalOpts returns peering options prefilled with local router and local NIC routes config.
// It can then be modified with the target peering network options.
func (n *ovn) peerGetLocalOpts(localNICRoutes []net.IPNet) (*openvswitch.OVNRouterPeering, error) {
	localRouterPortMAC, err := n.getRouterMAC()
	if err != nil {
		return nil, fmt.Errorf("Failed getting router MAC address: %w", err)
	}

	opts := openvswitch.OVNRouterPeering{
		LocalRouter:        n.getRouterName(),
		LocalRouterPortMAC: localRouterPortMAC,
		TargetRouterRoutes: localNICRoutes, // Pre-fill with local NIC routes.
	}

	routerIntPortIPv4, routerIntPortIPv4Net, err := n.parseRouterIntPortIPv4Net()
	if err != nil {
		return nil, fmt.Errorf("Failed parsing local router's peering port IPv4 net: %w", err)
	}

	if routerIntPortIPv4 != nil && routerIntPortIPv4Net != nil {
		// Add a copy of the CIDR subnet to the target router's routes.
		opts.TargetRouterRoutes = append(opts.TargetRouterRoutes, *routerIntPortIPv4Net)

		// Convert the IPNet to include the specific router IP with a single host subnet.
		routerIntPortIPv4Net.IP = routerIntPortIPv4
		routerIntPortIPv4Net.Mask = net.CIDRMask(32, 32)
		opts.LocalRouterPortIPs = append(opts.LocalRouterPortIPs, *routerIntPortIPv4Net)
	}

	routerIntPortIPv6, routerIntPortIPv6Net, err := n.parseRouterIntPortIPv6Net()
	if err != nil {
		return nil, fmt.Errorf("Failed parsing local router's peering port IPv6 net: %w", err)
	}

	if routerIntPortIPv6 != nil && routerIntPortIPv6Net != nil {
		// Add a copy of the CIDR subnet to the target router's routers.
		opts.TargetRouterRoutes = append(opts.TargetRouterRoutes, *routerIntPortIPv6Net)

		// Convert the IPNet to include the specific router IP with a single host subnet.
		routerIntPortIPv6Net.IP = routerIntPortIPv6
		routerIntPortIPv6Net.Mask = net.CIDRMask(128, 128)
		opts.LocalRouterPortIPs = append(opts.LocalRouterPortIPs, *routerIntPortIPv6Net)
	}

	return &opts, err
}

// peerSetup applies the network peering configuration to both networks.
// Accepts an OVN client, a target OVN network, and a set of OVNRouterPeering options pre-filled with local config.
// If checkRouteConflicts is true, the peering is refused if one of its routes would replace an existing route
// on either router.
func (n *ovn) peerSetup(client *openvswitch.OVN, targetOVNNet *ovn, opts openvswitch.OVNRouterPeering, checkRouteConflicts bool) error {
	targetRouterMAC, err := targetOVNNet.getRouterMAC()
	if err != nil {
		return fmt.Errorf("Failed getting target router MAC address: %w", err)
	}

	// Populate config based on target network.
	opts.LocalRouterPort = n.getLogicalRouterPeerPortName(targetOVNNet.ID())
	opts.TargetRouter = targetOVNNet.getRouterName()
	opts.TargetRouterPort = targetOVNNet.getLogicalRouterPeerPortName(n.ID())
	opts.TargetRouterPortMAC = targetRouterMAC

	routerIntPortIPv4, routerIntPortIPv4Net, err := targetOVNNet.parseRouterIntPortIPv4Net()
	if err != nil {
		return fmt.Errorf("Failed parsing target router's peering port IPv4 net: %w", err)
	}

	if routerIntPortIPv4 != nil && routerIntPortIPv4Net != nil {
		// Add a copy of the CIDR subnet to the local router's routers.
		opts.LocalRouterRoutes = append(opts.LocalRouterRoutes, *routerIntPortIPv4Net)

		// Convert the IPNet to include the specific router IP with a single host subnet.
		routerIntPortIPv4Net.IP = routerIntPortIPv4
		routerIntPortIPv4Net.Mask = net.CIDRMask(32, 32)
		opts.TargetRouterPortIPs = append(opts.TargetRouterPortIPs, *routerIntPortIPv4Net)
	}

	routerIntPortIPv6, routerIntPortIPv6Net, err := targetOVNNet.parseRouterIntPortIPv6Net()
	if err != nil {
		return fmt.Errorf("Failed parsing target router's peering port IPv6 net: %w", err)
	}

	if routerIntPortIPv6 != nil && routerIntPortIPv6Net != nil {
		// Add a copy of the CIDR subnet to the local router's routers.
		opts.LocalRouterRoutes = append(opts.LocalRouterRoutes, *routerIntPortIPv6Net)

		// Convert the IPNet to include the specific router IP with a single host subnet.
		routerIntPortIPv6Net.IP = routerIntPortIPv6
		routerIntPortIPv6Net.Mask = net.CIDRMask(128, 128)
		opts.TargetRouterPortIPs = append(opts.TargetRouterPortIPs, *routerIntPortIPv6Net)
	}

	// Get list of active switch ports (avoids repeated querying of OVN NB).
	activeTargetNICPorts, err := client.LogicalSwitchPorts(targetOVNNet.getIntSwitchName())
	if err != nil {
		return fmt.Errorf("Failed getting active NIC ports: %w", err)
	}

	// Get routes on instance NICs connected to target network to be added as routes to local network.
	err = UsedByInstanceDevices(n.state, targetOVNNet.Project(), targetOVNNet.Name(), targetOVNNet.Type(), func(inst db.InstanceArgs, nicName string, nicConfig map[string]string) error {
		instancePortName := targetOVNNet.getInstanceDevicePortName(inst.Config["volatile.uuid"], nicName)
		_, found := activeTargetNICPorts[instancePortName]
		if !found {
			return nil // Don't add config for instance NICs that aren't started.
		}

		opts.LocalRouterRoutes = append(opts.LocalRouterRoutes, n.instanceNICGetRoutes(nicConfig)...)

		return nil
	})
	if err != nil {
		return fmt.Errorf("Failed getting instance NIC routes on target network: %w", err)
	}

	// Don't let the routes of the NICs that are already running replace the other network's own routes,
	// such as its default route. The peering's own routes are replaced when applying it.
	if checkRouteConflicts {
		for _, router := range []struct {
			name   openvswitch.OVNRouter
			port   openvswitch.OVNRouterPort
			routes []net.IPNet
		}{
			{name: opts.LocalRouter, port: opts.LocalRouterPort, routes: opts.LocalRouterRoutes},
			{name: opts.TargetRouter, port: opts.TargetRouterPort, routes: opts.TargetRouterRoutes},
		} {
			existingRoutes, err := client.LogicalRouterRoutes(router.name)
			if err != nil {
				return fmt.Errorf("Failed getting static routes: %w", err)
			}

			err = ovnPeerRouteConflict(existingRoutes, router.routes, router.port)
			if err != nil {
				return err
			}
		}
	}

	// Ensure routes are added to target switch address sets.
	err = client.AddressSetAdd(acl.OVNIntSwitchPortGroupAddressSetPrefix(targetOVNNet.ID()), opts.LocalRouterRoutes...)
	if err != nil {
		return fmt.Errorf("Failed adding target swith subnet address set entries: %w", err)
	}

	err = targetOVNNet.logicalRouterPolicySetup(client)
	if err != nil {
		return fmt.Errorf("Failed applying target router security policy: %w", err)
	}

	err = client.LogicalRouterPeeringApply(opts)
	if err != nil {
		return fmt.Errorf("Failed applying OVN network peering: %w", err)
	}

	return nil
}

// PeerUpdate updates a network peering.
func (n *ovn) PeerUpdate(peerName string, req api.NetworkPeerPut) error {
	revert := revert.New()
	defer revert.Fail()

	var curPeerID int64
	var curPeer *api.NetworkPeer

	err := n.state.DB.Cluster.Transaction(context.TODO(), func(ctx context.Context, tx *db.ClusterTx) error {
		var err error

		curPeerID, curPeer, err = tx.GetNetworkPeer(ctx, n.ID(), peerName)

		return err
	})
	if err != nil {
		return err
	}

	err = n.peerValidate(peerName, &req)
	if err != nil {
		return err
	}

	curPeerEtagHash, err := util.EtagHash(curPeer.Etag())
	if err != nil {
		return err
	}

	newPeer := api.NetworkPeer{
		Name: curPeer.Name,
	}

	newPeer.SetWritable(req)

	newPeerEtagHash, err := util.EtagHash(newPeer.Etag())
	if err != nil {
		return err
	}

	if curPeerEtagHash == newPeerEtagHash {
		return nil // Nothing has changed.
	}

	err = n.state.DB.Cluster.Transaction(context.TODO(), func(ctx context.Context, tx *db.ClusterTx) error {
		return tx.UpdateNetworkPeer(ctx, n.ID(), curPeerID, newPeer.Writable())
	})
	if err != nil {
		return err
	}

	revert.Success()
	return nil
}

// PeerDelete deletes a network peering.
func (n *ovn) PeerDelete(peerName string) error {
	var peerID int64
	var peer *api.NetworkPeer

	err := n.state.DB.Cluster.Transaction(context.TODO(), func(ctx context.Context, tx *db.ClusterTx) error {
		var err error

		peerID, peer, err = tx.GetNetworkPeer(ctx, n.ID(), peerName)

		return err
	})
	if err != nil {
		return err
	}

	isUsed, err := n.peerIsUsed(peer.Name)
	if err != nil {
		return err
	}

	if isUsed {
		return errors.New("Cannot delete a Peer that is in use")
	}

	if peer.Status == api.NetworkStatusCreated {
		targetNet, err := LoadByName(n.state, peer.TargetProject, peer.TargetNetwork)
		if err != nil {
			return fmt.Errorf("Failed loading target network: %w", err)
		}

		targetOVNNet, ok := targetNet.(*ovn)
		if !ok {
			return errors.New("Target network is not ovn interface type")
		}

		opts := openvswitch.OVNRouterPeering{
			LocalRouter:      n.getRouterName(),
			LocalRouterPort:  n.getLogicalRouterPeerPortName(targetOVNNet.ID()),
			TargetRouter:     targetOVNNet.getRouterName(),
			TargetRouterPort: targetOVNNet.getLogicalRouterPeerPortName(n.ID()),
		}

		client, err := openvswitch.NewOVN(n.state.GlobalConfig.NetworkOVNNorthboundConnection(), n.state.GlobalConfig.NetworkOVNSSL)
		if err != nil {
			return fmt.Errorf("Failed getting OVN client: %w", err)
		}

		err = client.LogicalRouterPeeringDelete(opts)
		if err != nil {
			return fmt.Errorf("Failed deleting OVN network peering: %w", err)
		}

		err = n.logicalRouterPolicySetup(client, targetOVNNet.ID())
		if err != nil {
			return fmt.Errorf("Failed applying local router security policy: %w", err)
		}

		err = targetOVNNet.logicalRouterPolicySetup(client, n.ID())
		if err != nil {
			return fmt.Errorf("Failed applying target router security policy: %w", err)
		}
	}

	err = n.state.DB.Cluster.DeleteNetworkPeer(n.ID(), peerID)
	if err != nil {
		return err
	}

	return nil
}

// forPeers runs f for each target peer network that this network is connected to.
func (n *ovn) forPeers(f func(targetOVNNet *ovn) error) error {
	var peers map[int64]*api.NetworkPeer

	err := n.state.DB.Cluster.Transaction(context.TODO(), func(ctx context.Context, tx *db.ClusterTx) error {
		var err error

		peers, err = tx.GetNetworkPeers(ctx, n.ID())

		return err
	})
	if err != nil {
		return err
	}

	for _, peer := range peers {
		if peer.Status != api.NetworkStatusCreated {
			continue
		}

		targetNet, err := LoadByName(n.state, peer.TargetProject, peer.TargetNetwork)
		if err != nil {
			return fmt.Errorf("Failed loading target network: %w", err)
		}

		targetOVNNet, ok := targetNet.(*ovn)
		if !ok {
			return errors.New("Target network is not ovn interface type")
		}

		err = f(targetOVNNet)
		if err != nil {
			return err
		}
	}

	return nil
}

// checkAddressNotInUse checks that a given network subnet does not fall within
// any existing OVN network external subnets on the same uplink.
func (n *ovn) checkAddressNotInUse(netip *net.IPNet, externalSubnetsInUse []externalSubnetUsage) (bool, error) {
	for _, externalSubnetUser := range externalSubnetsInUse {
		// Check if usage is from our own network.
		if externalSubnetUser.networkProject == n.project && externalSubnetUser.networkName == n.name {
			// Skip checking conflict with our own network's subnet, SNAT address, or volatile IP.
			// But do not allow other conflict with other usage types within our own network.
			if slices.Contains([]subnetUsageType{subnetUsageNetwork, subnetUsageNetworkSNAT, subnetUsageVolatileIP}, externalSubnetUser.usageType) {
				continue
			}
		}

		if SubnetContains(&externalSubnetUser.subnet, netip) || SubnetContains(netip, &externalSubnetUser.subnet) {
			return false, nil
		}
	}

	return true, nil
}

// checkInternalAddressNotInUse checks that a given internal OVN IP is not already in use by existing load balancers,
// forwards, NICs, or OVN gateway.
// Returns a bool specifying whether the address is an internal OVN IP, and an error if the check could not be performed or the IP address
// is already in use internally.
func (n *ovn) checkInternalAddressNotInUse(listenAddress net.IP) (isInternal bool, err error) {
	if listenAddress == nil {
		return false, errors.New("Invalid listen address")
	}

	addrIsIP4 := listenAddress.To4() != nil

	netIPKey := "ipv4.address"
	if !addrIsIP4 {
		netIPKey = "ipv6.address"
	}

	netIPAddress := n.config[netIPKey]
	if netIPAddress == "" {
		return false, fmt.Errorf("OVN network %q is missing %q config option", n.name, netIPKey)
	}

	netIP, netSubnet, err := net.ParseCIDR(netIPAddress)
	if err != nil {
		return false, err
	}

	if netSubnet == nil || !netSubnet.Contains(listenAddress) {
		// Listen address is not an internal OVN IP, therefore, it is not used internally.
		return false, nil
	}

	// Check that the listen address is not taken by the OVN gateway.
	if netIP.Equal(listenAddress) {
		return true, fmt.Errorf("Listen address %q is already in use by %q of network %q", listenAddress, netIPKey, n.name)
	}

	var forwards, loadBalancers map[int64]string

	err = n.state.DB.Cluster.Transaction(context.TODO(), func(ctx context.Context, tx *db.ClusterTx) error {
		forwards, err = tx.GetNetworkForwardListenAddresses(ctx, n.id, false)
		if err != nil {
			return fmt.Errorf("Failed getting listen addresses of network forwards on network %q: %w", n.name, err)
		}

		loadBalancers, err = tx.GetNetworkLoadBalancerListenAddresses(ctx, n.id, false)
		if err != nil {
			return fmt.Errorf("Failed getting listed addresses of load balancers on network %q: %w", n.name, err)
		}

		return nil
	})
	if err != nil {
		return true, err
	}

	// Check that the listen address is not taken by existing forwards and load balancers.
	for _, listenAddresses := range []map[int64]string{forwards, loadBalancers} {
		for _, ip := range listenAddresses {
			netIP := net.ParseIP(ip)

			if netIP.Equal(listenAddress) {
				return true, fmt.Errorf("Listen address %q is already in use", listenAddress)
			}
		}
	}

	ovnClient, err := openvswitch.NewOVN(n.state.GlobalConfig.NetworkOVNNorthboundConnection(), n.state.GlobalConfig.NetworkOVNSSL)
	if err != nil {
		return true, fmt.Errorf("Failed getting OVN client: %w", err)
	}

	ovnSwitchPortIPs, err := ovnClient.LogicalSwitchIPs(n.getIntSwitchName())
	if err != nil {
		return true, fmt.Errorf("Failed getting OVN logical switch IPs: %w", err)
	}

	// Check that the listen address is not taken by any instance NICs.
	for _, ips := range ovnSwitchPortIPs {
		for _, ip := range ips {
			if ip.Equal(listenAddress) {
				return true, fmt.Errorf("Listen address %q is already in use by instance NIC", listenAddress)
			}
		}
	}

	return true, nil
}

// checkAddressNotInOVNRange checks that a given IP address does not overlap
// with OVN ranges set on the uplink network. However, it allows an IP address
// that is the same as volatile network address of the current network.
// Returns an error if the check could not be performed or the IP address
// overlaps with OVN ranges.
func (n *ovn) checkAddressNotInOVNRange(addr net.IP) error {
	if addr == nil {
		return errors.New("Invalid listen address")
	}

	uplinkName := n.config["network"]
	if uplinkName == "" {
		return fmt.Errorf(`OVN network %q is missing "network" config option`, n.name)
	}

	addrIsIP4 := addr.To4() != nil

	ovnRangesKey := "ipv4.ovn.ranges"
	volatileNetworkAddrKey := "volatile.network.ipv4.address"

	if !addrIsIP4 {
		ovnRangesKey = "ipv6.ovn.ranges"
		volatileNetworkAddrKey = "volatile.network.ipv6.address"
	}

	// It is acceptable to set up a network forward or a load balancer using the same
	// volatile network address as the associated OVN network.
	if n.config[volatileNetworkAddrKey] != "" {
		volatileAddr := net.ParseIP(n.config[volatileNetworkAddrKey])

		if addr.Equal(volatileAddr) {
			return nil
		}
	}

	var uplink *api.Network
	var err error

	// Get uplink network config.
	err = n.state.DB.Cluster.Transaction(context.TODO(), func(ctx context.Context, tx *db.ClusterTx) error {
		// Uplink has to be in the "default" project.
		_, uplink, _, err = tx.GetNetworkInAnyState(ctx, api.ProjectDefaultName, uplinkName)

		return err
	})
	if err != nil {
		return fmt.Errorf("Failed getting config for network %q: %w", uplinkName, err)
	}

	if uplink == nil || uplink.Config == nil {
		return fmt.Errorf("Failed getting config for network %q", uplinkName)
	}

	if uplink.Config[ovnRangesKey] == "" {
		return fmt.Errorf("Uplink network %q property %q is not set", uplinkName, ovnRangesKey)
	}

	// Get OVN ranges from the uplink.
	ovnRanges, err := shared.ParseIPRanges(uplink.Config[ovnRangesKey])
	if err != nil {
		return fmt.Errorf("Failed parsing %q: %w", ovnRangesKey, err)
	}

	for _, ovnRange := range ovnRanges {
		if ovnRange.ContainsIP(addr) {
			return fmt.Errorf("Listen address %q overlaps with %q (%q)", addr, ovnRangesKey, ovnRange)
		}
	}

	return nil
}

// loadBalancerPoolValidate validates the load balancer pool request.
// It also tries to fetch and returns the pool from the database in case it already exists.
func (n *ovn) loadBalancerPoolValidate(ctx context.Context, tx *db.ClusterTx, poolName string, pool api.NetworkLoadBalancerPoolPut) (*dbCluster.NetworksLoadBalancerPool, error) {
	var loadBalancerPoolDB *dbCluster.NetworksLoadBalancerPool

	// Validate the pool names under the same constraints present for network names.
	err := n.ValidateName(poolName)
	if err != nil {
		return nil, api.NewStatusError(http.StatusBadRequest, err.Error())
	}

	var allProjectInstances []string

	// Fetch all instances in the current project.
	// Do this before returning an error if the pool doesn't exist.
	// This ensures the project instances are always loaded for validation.
	allProjectInstances, err = tx.GetInstanceNames(ctx, n.project)
	if err != nil {
		return nil, err
	}

	// Validate if the pool exists.
	loadBalancerPoolDB, err = dbCluster.GetNetworksLoadBalancerPool(ctx, tx.Tx(), n.ID(), poolName)
	if err != nil && !api.StatusErrorCheck(err, http.StatusNotFound) {
		return nil, err
	}

	// Validate if the instances exist in the current project.
	for _, instance := range pool.Instances {
		if !slices.Contains(allProjectInstances, instance.Name) {
			return nil, api.StatusErrorf(http.StatusBadRequest, "Instance %q does not exist in project %q", instance.Name, n.project)
		}

		// Setting the target port on an instance is optional.
		// If unset it inherits the port from the parent pool.
		if instance.TargetPort != "" {
			// Validate target port.
			err = validate.IsNetworkPort(instance.TargetPort)
			if err != nil {
				return nil, err
			}
		}
	}

	checkedFields := map[string]struct{}{}
	rules := map[string]func(value string) error{
		// lxdmeta:generate(entities=network-load-balancer-pool; group=properties; key=protocol)
		// Can be either `tcp` or `udp`.
		// ---
		//  type: string
		//  defaultdesc: `tcp`
		//  required: no
		//  shortdesc: Protocol used for ingress pool traffic.
		"protocol": validate.Optional(validate.IsOneOf("tcp", "udp")),
		// lxdmeta:generate(entities=network-load-balancer-pool; group=properties; key=target_port)
		//
		// ---
		//  type: string
		//  required: yes
		//  shortdesc: Port used on instances for ingress pool traffic
		"target_port": validate.Required(validate.IsNetworkPort),
		// lxdmeta:generate(entities=network-load-balancer-pool; group=properties; key=healthcheck)
		//
		// ---
		//  type: bool
		//  defaultdesc: `true`
		//  required: no
		//  shortdesc: Whether to enable or disable health checks
		"healthcheck": validate.Optional(validate.IsBool),
		// lxdmeta:generate(entities=network-load-balancer-pool; group=properties; key=healthcheck.interval)
		//
		// ---
		//  type: integer
		//  defaultdesc: `5`
		//  required: no
		//  shortdesc: Interval in seconds between probes of the pool's instances.
		"healthcheck.interval": validate.Optional(validate.IsUint64),
		// lxdmeta:generate(entities=network-load-balancer-pool; group=properties; key=healthcheck.timeout)
		//
		// ---
		//  type: integer
		//  defaultdesc: `3`
		//  required: no
		//  shortdesc: Timeout in seconds after a probe appears to be faulty.
		"healthcheck.timeout": validate.Optional(validate.IsUint64),
		// lxdmeta:generate(entities=network-load-balancer-pool; group=properties; key=healthcheck.success_count)
		//
		// ---
		//  type: integer
		//  defaultdesc: `1`
		//  required: no
		//  shortdesc: Number of successful probe attempts after which an instance is considered healthy.
		"healthcheck.success_count": validate.Optional(validate.IsUint64),
		// lxdmeta:generate(entities=network-load-balancer-pool; group=properties; key=healthcheck.failure_count)
		//
		// ---
		//  type: integer
		//  defaultdesc: `1`
		//  required: no
		//  shortdesc: Number of failed probe attempts after which an instance is considered unhealthy.
		"healthcheck.failure_count": validate.Optional(validate.IsUint64),

		// lxdmeta:generate(entities=network-load-balancer-pool; group=properties; key=user.*)
		//
		// ---
		//  type: string
		//  required: no
		//  shortdesc: User-provided free-form key/value pairs
	}

	// Run the validator against each field.
	for k, validator := range rules {
		checkedFields[k] = struct{}{} // Mark field as checked.
		err := validator(pool.Config[k])
		if err != nil {
			return nil, fmt.Errorf("Invalid value for pool %q option %q: %w", poolName, k, err)
		}
	}

	// Validate config fields.
	for k := range pool.Config {
		_, checked := checkedFields[k]
		if checked {
			continue
		}

		// User keys are not validated.
		if config.IsUserConfig(k) {
			continue
		}

		return nil, api.StatusErrorf(http.StatusBadRequest, "Invalid option %q", k)
	}

	return loadBalancerPoolDB, nil
}

// LoadBalancerPoolCreate creates a network load balancer pool.
func (n *ovn) LoadBalancerPoolCreate(loadBalancerPool api.NetworkLoadBalancerPoolsPost) error {
	// If no protocol is specified, default to "tcp".
	if loadBalancerPool.Config["protocol"] == "" {
		loadBalancerPool.Config["protocol"] = "tcp"
	}

	return n.state.DB.Cluster.Transaction(context.TODO(), func(ctx context.Context, tx *db.ClusterTx) error {
		loadBalancerPoolDB, err := n.loadBalancerPoolValidate(ctx, tx, loadBalancerPool.Name, loadBalancerPool.NetworkLoadBalancerPoolPut)
		if err != nil {
			return err
		}

		if loadBalancerPoolDB != nil {
			return api.StatusErrorf(http.StatusBadRequest, "Pool with name %q already exists on network %q", loadBalancerPool.Name, n.Name())
		}

		// Create load balancer pool DB record.
		poolID, err := query.Create(ctx, tx.Tx(), dbCluster.NetworksLoadBalancerPoolRow{
			NetworkID:   n.ID(),
			Name:        loadBalancerPool.Name,
			Description: loadBalancerPool.Description,
		})
		if err != nil {
			return err
		}

		// Create load balancer pool config.
		err = dbCluster.CreateNetworksLoadBalancerPoolConfig(ctx, tx.Tx(), poolID, loadBalancerPool.Config)
		if err != nil {
			return err
		}

		// Create load balancer pool instance records.
		// The CLI does not make use of this but it ensures the API endpoint can be used to already add instances in a single request.
		for _, instance := range loadBalancerPool.Instances {
			err := n.loadBalancerPoolAddInstance(ctx, tx, poolID, instance)
			if err != nil {
				return fmt.Errorf("Failed adding instance %q to pool %q: %w", instance.Name, loadBalancerPool.Name, err)
			}
		}

		return nil
	})
}

func (n *ovn) loadBalancerPoolAddInstance(ctx context.Context, tx *db.ClusterTx, poolID int64, instance api.NetworkLoadBalancerPoolInstance) error {
	// Fetch instance.
	instanceID, err := tx.GetInstanceID(ctx, n.project, instance.Name)
	if err != nil {
		return err
	}

	targetPort := 0
	if instance.TargetPort != "" {
		targetPort, err = strconv.Atoi(instance.TargetPort)
		if err != nil {
			return fmt.Errorf("Failed parsing target port %q: %w", instance.TargetPort, err)
		}
	}

	// Create load balancer pool instance DB record.
	_, err = query.Create(ctx, tx.Tx(), dbCluster.NetworksLoadBalancerPoolInstanceRow{
		PoolID:     poolID,
		InstanceID: int64(instanceID),
		TargetPort: int64(targetPort),
	})
	return err
}

func (n *ovn) loadBalancerPoolUpdateInstance(ctx context.Context, tx *db.ClusterTx, poolID int64, instance api.NetworkLoadBalancerPoolInstance) error {
	// Fetch instance.
	instanceID, err := tx.GetInstanceID(ctx, n.project, instance.Name)
	if err != nil {
		return err
	}

	targetPort := 0
	if instance.TargetPort != "" {
		targetPort, err = strconv.Atoi(instance.TargetPort)
		if err != nil {
			return fmt.Errorf("Failed parsing target port %q: %w", instance.TargetPort, err)
		}
	}

	instanceDB := &dbCluster.NetworksLoadBalancerPoolInstanceRow{
		PoolID:     poolID,
		InstanceID: int64(instanceID),
		TargetPort: int64(targetPort),
	}

	// Update load balancer pool instance DB record.
	return dbCluster.UpdateNetworkLoadBalancerPoolInstanceRow(ctx, tx.Tx(), instanceDB)
}

func (n *ovn) loadBalancerPoolRemoveInstance(ctx context.Context, tx *db.ClusterTx, poolID int64, instanceName string) error {
	// Fetch instance.
	instanceID, err := tx.GetInstanceID(ctx, n.project, instanceName)
	if err != nil {
		return err
	}

	// Remove load balancer pool instance DB record.
	return dbCluster.DeleteNetworksLoadBalancerPoolInstanceRow(ctx, tx.Tx(), poolID, int64(instanceID))
}

// LoadBalancerPoolUpdate updates a network load balancer pool.
func (n *ovn) LoadBalancerPoolUpdate(poolName string, loadBalancerPoolPut api.NetworkLoadBalancerPoolPut) error {
	// Create two reverters.
	// It's essential that the load balancer revert gets executed last.
	// Therefore defer it first.
	// Before updating (reverting) the load balancer in OVN, the database already needs to be cleaned up.
	lbRevert := revert.New()
	defer lbRevert.Fail()

	dbRevert := revert.New()
	defer dbRevert.Fail()

	// Track whether or not the load balancer requires an update.
	// Skip the update on the OVN layer if it's a DB only update.
	loadBalancerRequiresUpdate := false

	var loadBalancerPoolDB *dbCluster.NetworksLoadBalancerPool
	var loadBalancerPool *api.NetworkLoadBalancerPool
	var loadBalancerPoolInstanceRows []dbCluster.NetworksLoadBalancerPoolInstanceRow

	// Populated if pool requires an update of the parent load balancer(s).
	var loadBalancers map[int64]*api.NetworkLoadBalancer

	err := n.state.DB.Cluster.Transaction(context.TODO(), func(ctx context.Context, tx *db.ClusterTx) error {
		var err error

		loadBalancerPoolDB, err = n.loadBalancerPoolValidate(ctx, tx, poolName, loadBalancerPoolPut)
		if err != nil {
			return err
		}

		if loadBalancerPoolDB == nil {
			return api.StatusErrorf(http.StatusNotFound, "Pool with name %q does not exist on network %q", poolName, n.Name())
		}

		allConfigs, err := dbCluster.GetNetworksLoadBalancerPoolConfig(ctx, tx.Tx(), n.ID(), &loadBalancerPoolDB.Row.ID)
		if err != nil {
			return err
		}

		allInstances, err := dbCluster.GetNetworksLoadBalancerPoolInstances(ctx, tx.Tx(), &loadBalancerPoolDB.Row.ID)
		if err != nil {
			return err
		}

		loadBalancerPool, err = loadBalancerPoolDB.ToAPI(allConfigs, allInstances)
		if err != nil {
			return err
		}

		for _, instance := range allInstances[loadBalancerPoolDB.Row.ID] {
			loadBalancerPoolInstanceRows = append(loadBalancerPoolInstanceRows, instance.Row)
		}

		// Create simple list of instances currently set on the pool.
		var poolInstances []string
		for _, instance := range loadBalancerPool.Instances {
			poolInstances = append(poolInstances, instance.Name)
		}

		// Check if list of instances requires an update.
		for _, instance := range loadBalancerPoolPut.Instances {
			// Handle new instances not present in the DB.
			if !slices.Contains(poolInstances, instance.Name) {
				loadBalancerRequiresUpdate = true

				// Add instance to the pool.
				// If the pool is currently referenced by a port, this requires modification of the load balancer in OVN.
				// If the pool is unused, this only adds the instance in the database.
				err := n.loadBalancerPoolAddInstance(ctx, tx, loadBalancerPoolDB.Row.ID, instance)
				if err != nil {
					return fmt.Errorf("Failed adding instance %q to pool %q: %w", instance.Name, poolName, err)
				}
			} else {
				for _, instanceDB := range loadBalancerPool.Instances {
					if instanceDB.Name == instance.Name && instanceDB.TargetPort != instance.TargetPort {
						// Ensure the target port is up to date.
						err := n.loadBalancerPoolUpdateInstance(ctx, tx, loadBalancerPoolDB.Row.ID, instance)
						if err != nil {
							return fmt.Errorf("Failed updating instance %q in pool %q: %w", instance.Name, poolName, err)
						}

						// Indicate the load balancers requires and update too.
						loadBalancerRequiresUpdate = true
					}
				}
			}
		}

		// Create simple list of instances requested to be on the pool.
		var requestedPoolInstances []string
		for _, instance := range loadBalancerPoolPut.Instances {
			requestedPoolInstances = append(requestedPoolInstances, instance.Name)
		}

		// Check if list of DB instances requires an update.
		for _, instance := range loadBalancerPool.Instances {
			// Handle existing instances present in the DB.
			if !slices.Contains(requestedPoolInstances, instance.Name) {
				loadBalancerRequiresUpdate = true

				// Remove instance from the pool.
				err := n.loadBalancerPoolRemoveInstance(ctx, tx, loadBalancerPoolDB.Row.ID, instance.Name)
				if err != nil {
					return fmt.Errorf("Failed removing instance %q from pool %q: %w", instance.Name, poolName, err)
				}
			}
		}

		// If no protocol is specified, default to "tcp".
		// This happens when the protocol gets unset.
		if loadBalancerPoolPut.Config["protocol"] == "" {
			loadBalancerPoolPut.Config["protocol"] = "tcp"
		}

		// Check if load balancer requires an update based on config changes.
		for k, v := range loadBalancerPoolPut.Config {
			if loadBalancerPool.Config[k] != v {
				loadBalancerRequiresUpdate = true

				// Stop checking further config options as the load balancer will require an update anyway.
				break
			}
		}

		// Check if any config options got removed which means the defaults should be applied.
		if len(loadBalancerPool.Config) != len(loadBalancerPoolPut.Config) {
			loadBalancerRequiresUpdate = true
		}

		// Update the pool description and config.
		poolDBNew := &dbCluster.NetworksLoadBalancerPoolRow{
			ID:          loadBalancerPoolDB.Row.ID,
			NetworkID:   loadBalancerPoolDB.Row.NetworkID,
			Name:        loadBalancerPoolDB.Row.Name,
			Description: loadBalancerPoolPut.Description,
		}

		err = dbCluster.UpdateNetworksLoadBalancerPool(ctx, tx.Tx(), poolDBNew, loadBalancerPoolPut.Config)
		if err != nil {
			return err
		}

		// Fetch a list of parent load balancers that might require an update.
		if loadBalancerRequiresUpdate {
			loadBalancers, err = tx.GetNetworkLoadBalancers(ctx, n.ID(), false)
			if err != nil {
				return err
			}
		}

		return nil
	})
	if err != nil {
		return err
	}

	dbRevert.Add(func() {
		_ = n.state.DB.Cluster.Transaction(context.TODO(), func(ctx context.Context, tx *db.ClusterTx) error {
			err := dbCluster.UpdateNetworksLoadBalancerPool(ctx, tx.Tx(), &loadBalancerPoolDB.Row, loadBalancerPool.Config)
			if err != nil {
				return err
			}

			return dbCluster.SetNetworksLoadBalancerPoolInstanceRows(ctx, tx.Tx(), loadBalancerPoolDB.Row.ID, loadBalancerPoolInstanceRows)
		})
	})

	// Update the parent load balancer in case the pool was modified.
	for _, loadBalancer := range loadBalancers {
		for _, port := range loadBalancer.Ports {
			if port.TargetPool == poolName {
				// Force the update of the load balancer.
				// It's etag value is not changed because the load balancer itself wasn't modified.
				// If it returns an error here, loadBalancerUpdate takes care of reverting the changes.
				err = n.loadBalancerUpdate(loadBalancer.ListenAddress, loadBalancer.Writable(), request.ClientTypeNormal, true)
				if err != nil {
					return fmt.Errorf("Failed updating load balancer %q: %w", loadBalancer.ListenAddress, err)
				}

				// If something fails, trigger an update (revert) of this load balancer.
				// This requires that the DB is already reverted.
				lbRevert.Add(func() {
					_ = n.loadBalancerUpdate(loadBalancer.ListenAddress, loadBalancer.Writable(), request.ClientTypeNormal, true)
				})

				// If the pool is used by multiple ports of the same load balancer, continue if it got updated already.
				break
			}
		}
	}

	lbRevert.Success()
	dbRevert.Success()
	return nil
}

// LoadBalancerPoolDelete deletes a network load balancer pool.
func (n *ovn) LoadBalancerPoolDelete(poolName string) error {
	var allLoadBalancers map[string][]string

	// Check if the pool is still referenced by any load balancer port.
	err := n.state.DB.Cluster.Transaction(context.TODO(), func(ctx context.Context, tx *db.ClusterTx) error {
		var err error

		// Get all load balancers referencing the pool with any of their ports.
		allLoadBalancers, err = dbCluster.GetNetworksLoadBalancersByPool(ctx, tx.Tx(), n.ID(), &poolName)
		if err != nil {
			return fmt.Errorf("Failed getting load balancers for network %q: %w", n.Name(), err)
		}

		return nil
	})
	if err != nil {
		return err
	}

	if len(allLoadBalancers) > 0 {
		return api.StatusErrorf(http.StatusBadRequest, "Pool %q is still referenced by at least one load balancer port", poolName)
	}

	err = n.state.DB.Cluster.Transaction(context.TODO(), func(ctx context.Context, tx *db.ClusterTx) error {
		// Try to delete the pool.
		// If it doesn't exist a not found error is returned.
		return dbCluster.DeleteNetworksLoadBalancerPool(ctx, tx.Tx(), n.ID(), poolName)
	})
	if err != nil {
		return err
	}

	return nil
}

// getLoadBalancerPool returns a load balancer pool by its name.
func (n *ovn) getLoadBalancerPool(ctx context.Context, tx *sql.Tx, poolName string) (*api.NetworkLoadBalancerPool, error) {
	poolDB, err := dbCluster.GetNetworksLoadBalancerPool(ctx, tx, n.ID(), poolName)
	if err != nil {
		return nil, err
	}

	allConfigs, err := dbCluster.GetNetworksLoadBalancerPoolConfig(ctx, tx, n.ID(), &poolDB.Row.ID)
	if err != nil {
		return nil, err
	}

	allInstances, err := dbCluster.GetNetworksLoadBalancerPoolInstances(ctx, tx, &poolDB.Row.ID)
	if err != nil {
		return nil, err
	}

	return poolDB.ToAPI(allConfigs, allInstances)
}

// LoadBalancerPoolState returns the state of a network load balancer pool.
func (n *ovn) LoadBalancerPoolState(poolName string) (*api.NetworkLoadBalancerPoolState, error) {
	var pool *api.NetworkLoadBalancerPool
	var loadBalancers map[int64]*api.NetworkLoadBalancer

	instancesByName := make(map[string]db.InstanceArgs)

	err := n.state.DB.Cluster.Transaction(context.TODO(), func(ctx context.Context, tx *db.ClusterTx) error {
		var err error

		pool, err = n.getLoadBalancerPool(ctx, tx.Tx(), poolName)
		if err != nil {
			return err
		}

		loadBalancers, err = tx.GetNetworkLoadBalancers(ctx, n.ID(), false)
		if err != nil {
			return err
		}

		// Create a filter for each instance in the pool.
		instanceFilters := make([]dbCluster.InstanceFilter, 0, len(pool.Instances))
		for _, poolInst := range pool.Instances {
			instanceFilters = append(instanceFilters, dbCluster.InstanceFilter{
				Project: &n.project,
				Name:    &poolInst.Name,
			})
		}

		// Return early if there are no instances in the pool.
		if len(pool.Instances) == 0 {
			return nil
		}

		// Iterate through all instances and cache the right ones using the filter.
		return tx.InstanceList(ctx, func(inst db.InstanceArgs, _ api.Project) error {
			instancesByName[inst.Name] = inst
			return nil
		}, instanceFilters...)
	})
	if err != nil {
		return nil, err
	}

	// Build a map of load balancer listen addresses using the pool together with their listen ports.
	poolListenAddresses := make(map[string][]string)
	for _, lb := range loadBalancers {
		for _, port := range lb.Ports {
			if port.TargetPool == poolName {
				if poolListenAddresses[lb.ListenAddress] == nil {
					poolListenAddresses[lb.ListenAddress] = []string{}
				}

				poolListenAddresses[lb.ListenAddress] = append(poolListenAddresses[lb.ListenAddress], port.ListenPort)
			}
		}
	}

	client, err := openvswitch.NewOVN(n.state.GlobalConfig.NetworkOVNNorthboundConnection(), n.state.GlobalConfig.NetworkOVNSSL)
	if err != nil {
		return nil, fmt.Errorf("Failed getting OVN client: %w", err)
	}

	poolState := &api.NetworkLoadBalancerPoolState{
		// For the initialize size assume each instance has at least one device in the network.
		Targets: make([]api.NetworkLoadBalancerPoolTarget, 0, len(pool.Instances)),
	}

	// Populate the pool's instances service monitor target state.
	for _, poolInstance := range pool.Instances {
		inst, ok := instancesByName[poolInstance.Name]
		if !ok {
			return nil, fmt.Errorf("Failed loading instance %q", poolInstance.Name)
		}

		instanceUUID := inst.Config["volatile.uuid"]

		expandedDevices := instancetype.ExpandInstanceDevices(inst.Devices.Clone(), inst.Profiles)
		for devName, devConfig := range expandedDevices {
			if devConfig["type"] != "nic" || !NICUsesNetwork(devConfig, &api.Network{Name: n.name}) {
				continue
			}

			targetPort := pool.Config["target_port"]
			if poolInstance.TargetPort != "" {
				targetPort = poolInstance.TargetPort
			}

			// Load the service monitor's status for the given instance device.
			monitors, err := client.ServiceMonitorStatusGet(n.getInstanceDevicePortName(instanceUUID, devName), targetPort)
			if err != nil {
				return nil, err
			}

			// Add state of started instances for which a service monitor exists.
			for _, monitor := range monitors {
				for listenAddr, listenPorts := range poolListenAddresses {
					listenIP := net.ParseIP(listenAddr)
					if listenIP == nil {
						continue
					}

					// Match IPv4 target to IPv4 load balancer, IPv6 to IPv6.
					if (monitor.Address.To4() != nil) != (listenIP.To4() != nil) {
						continue
					}

					if monitor.Status == "" {
						monitor.Status = ovnServiceMonitorStatusPending
					}

					for _, port := range listenPorts {
						poolState.Targets = append(poolState.Targets, api.NetworkLoadBalancerPoolTarget{
							ListenAddress: listenAddr,
							ListenPort:    port,
							Name:          poolInstance.Name,
							Address:       monitor.Address.String(),
							Port:          targetPort,
							Device:        devName,
							Status:        monitor.Status,
						})
					}
				}
			}

			// Add state for stopped instance which don't have a service monitor configured.
			if len(monitors) == 0 {
				for listenAddr, listenPorts := range poolListenAddresses {
					for _, port := range listenPorts {
						poolState.Targets = append(poolState.Targets, api.NetworkLoadBalancerPoolTarget{
							ListenAddress: listenAddr,
							ListenPort:    port,
							Name:          poolInstance.Name,
							Device:        devName,
							Status:        ovnServiceMonitorStatusUnknown,
						})
					}
				}
			}
		}
	}

	return poolState, nil
}

// getLoadBalancerInstanceNICs returns a list of active instance NICs which are referenced by load balancers on this network.
// The operation is performed with the records from the database.
// Another approach would be to query all the active service monitors using ovn-sbctl.
func (n *ovn) getLoadBalancerInstanceNICs() ([]OVNLoadBalancerInstanceNIC, error) {
	var activePorts []OVNLoadBalancerInstanceNIC

	err := n.state.DB.Cluster.Transaction(context.TODO(), func(ctx context.Context, tx *db.ClusterTx) error {
		var err error

		loadBalancers, err := tx.GetNetworkLoadBalancers(ctx, n.ID(), false)
		if err != nil {
			return err
		}

		for _, loadBalancer := range loadBalancers {
			for _, port := range loadBalancer.Ports {
				// Skip load balancer ports which don't use a target pool.
				if port.TargetPool == "" {
					continue
				}

				pool, err := n.getLoadBalancerPool(ctx, tx.Tx(), port.TargetPool)
				if err != nil {
					return fmt.Errorf("Failed getting load balancers in network %q: %w", n.name, err)
				}

				// Iterate through all pool's instances.
				for _, instance := range pool.Instances {
					effectiveTargetPort := pool.Config["target_port"]
					if instance.TargetPort != "" {
						effectiveTargetPort = instance.TargetPort
					}

					activePorts = append(activePorts, OVNLoadBalancerInstanceNIC{
						InstanceName:        instance.Name,
						EffectiveTargetPort: effectiveTargetPort,
						Protocol:            port.Protocol,
						PoolName:            pool.Name,
						ListenAddress:       loadBalancer.ListenAddress,
						ListenPort:          port.ListenPort,
					})
				}
			}
		}

		return nil
	})
	if err != nil {
		return nil, err
	}

	return activePorts, nil
}

// InstanceDevicePortValidateUseByLoadBalancer checks whether the given instance is referenced by any load balancer pool on this network.
// Returns an error if it is, indicating the instance must be removed from the pool first.
func (n *ovn) InstanceDevicePortValidateUseByLoadBalancer(deviceInstance instance.Instance) error {
	return n.state.DB.Cluster.Transaction(context.TODO(), func(ctx context.Context, tx *db.ClusterTx) error {
		loadBalancers, err := tx.GetNetworkLoadBalancers(ctx, n.ID(), false)
		if err != nil {
			return err
		}

		loadBalancerPools := make(map[string]*api.NetworkLoadBalancerPool)

		for _, lb := range loadBalancers {
			for _, port := range lb.Ports {
				if port.TargetPool == "" {
					continue
				}

				// Load the pool and check its instances.
				if loadBalancerPools[port.TargetPool] == nil {
					loadBalancerPools[port.TargetPool], err = n.getLoadBalancerPool(ctx, tx.Tx(), port.TargetPool)
					if err != nil {
						return fmt.Errorf("Failed getting load balancer pool %q: %w", port.TargetPool, err)
					}
				}

				for _, poolInst := range loadBalancerPools[port.TargetPool].Instances {
					if poolInst.Name == deviceInstance.Name() {
						return api.StatusErrorf(http.StatusBadRequest, "Instance %q is referenced by load balancer pool %q and listen address %q", deviceInstance.Name(), port.TargetPool, lb.ListenAddress)
					}
				}
			}
		}

		return nil
	})
}
