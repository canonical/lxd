package device

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"net"
	"net/http"
	"os"
	"slices"
	"strconv"
	"strings"

	"github.com/mdlayher/netx/eui64"

	"github.com/canonical/lxd/lxd/bgp"
	"github.com/canonical/lxd/lxd/db"
	deviceConfig "github.com/canonical/lxd/lxd/device/config"
	pcidev "github.com/canonical/lxd/lxd/device/pci"
	"github.com/canonical/lxd/lxd/dnsmasq/dhcpalloc"
	"github.com/canonical/lxd/lxd/instance"
	"github.com/canonical/lxd/lxd/instance/instancetype"
	"github.com/canonical/lxd/lxd/ip"
	"github.com/canonical/lxd/lxd/network"
	"github.com/canonical/lxd/lxd/network/acl"
	"github.com/canonical/lxd/lxd/network/openvswitch"
	"github.com/canonical/lxd/lxd/project"
	"github.com/canonical/lxd/lxd/resources"
	"github.com/canonical/lxd/lxd/util"
	"github.com/canonical/lxd/shared"
	"github.com/canonical/lxd/shared/api"
	"github.com/canonical/lxd/shared/logger"
	"github.com/canonical/lxd/shared/revert"
)

// ovnNet defines an interface for accessing instance specific functions on OVN network.
type ovnNet interface {
	network.Network

	InstanceDevicePortValidateACLDefaults(instanceProject api.Project, deviceInstance instance.Instance, deviceName string, devConfig deviceConfig.Device) error
	InstanceDevicePortValidateExternalRoutes(instanceProject api.Project, deviceInstance instance.Instance, deviceName string, externalRoutes []*net.IPNet) error
	InstanceDevicePortValidateUseByLoadBalancer(deviceInstance instance.Instance) error
	InstanceDevicePortAdd(opts *network.OVNInstanceNICSetupOpts, securityACLsRemove []string) (openvswitch.OVNSwitchPort, error)
	InstanceDevicePortStart(deviceInstance instance.Instance) error
	InstanceDevicePortRemove(opts *network.OVNInstanceNICSetupOpts) error
	InstanceDevicePortIPs(instanceUUID string, deviceName string) ([]net.IP, error)
	InstanceDevicePortValidateAddresses(instanceUUID string, deviceName string, ipv4Address string, ipv6Address string, hwaddr string) error
}

type nicOVN struct {
	deviceCommon

	network ovnNet // Populated in validateConfig().
}

// CanHotPlug returns whether the device can be managed whilst the instance is running.
func (d *nicOVN) CanHotPlug() bool {
	return true
}

// CanMigrate returns whether the device can be migrated to any other cluster member.
func (d *nicOVN) CanMigrate() bool {
	return true
}

// UpdatableFields returns a list of fields that can be updated without triggering a device remove & add.
func (d *nicOVN) UpdatableFields(oldDevice Type) []string {
	// Check old and new device types match.
	_, match := oldDevice.(*nicOVN)
	if !match {
		return []string{}
	}

	return []string{"security.acls", "ipv4.address", "ipv6.address"}
}

// validateConfig checks the supplied config for correctness.
func (d *nicOVN) validateConfig(instConf instance.ConfigReader) error {
	if !instanceSupported(instConf.Type(), instancetype.Container, instancetype.VM) {
		return ErrUnsupportedDevType
	}

	requiredFields := []string{
		"network",
	}

	optionalFields := []string{
		"name",
		"hwaddr",
		"host_name",
		"mtu",
		"ipv4.address",
		"ipv6.address",
		"ipv4.routes",
		"ipv6.routes",
		"ipv4.routes.external",
		"ipv6.routes.external",
		"boot.priority",
		"security.acls",
		"security.acls.default.ingress.action",
		"security.acls.default.egress.action",
		"security.acls.default.ingress.logged",
		"security.acls.default.egress.logged",
		"acceleration",
		"acceleration.parent",
		"nested",
		"vlan",
	}

	// The NIC's network may be a non-default project, so lookup project and get network's project name.
	networkProjectName, instProject, err := project.NetworkProject(d.state.DB.Cluster, instConf.Project().Name)
	if err != nil {
		return fmt.Errorf("Failed loading network project name: %w", err)
	}

	// Lookup network settings and apply them to the device's config.
	n, err := network.LoadByName(d.state, networkProjectName, d.config["network"])
	if err != nil {
		return fmt.Errorf("Error loading network config for %q: %w", d.config["network"], err)
	}

	if n.Status() != api.NetworkStatusCreated {
		return errors.New("Specified network is not fully created")
	}

	if n.Type() != "ovn" {
		return errors.New("Specified network must be of type ovn")
	}

	bannedKeys := []string{"mtu"}
	for _, bannedKey := range bannedKeys {
		if d.config[bannedKey] != "" {
			return fmt.Errorf("Cannot use %q property in conjunction with %q property", bannedKey, "network")
		}
	}

	ovnNet, ok := n.(ovnNet)
	if !ok {
		return errors.New("Network is not ovnNet interface type")
	}

	d.network = ovnNet // Stored loaded network for use by other functions.
	netConfig := d.network.Config()

	// Copy certain keys verbatim from the network's settings.
	inheritKeys := []string{"acceleration.parent"}
	for _, inheritKey := range inheritKeys {
		// Unlike other NIC types, OVN NICs always require a `network` setting, so the inherited keys are
		// only applied from the network definition if not explicitly set on the NIC device itself.
		if d.config[inheritKey] != "" {
			continue
		}

		_, found := netConfig[inheritKey]
		if found {
			d.config[inheritKey] = netConfig[inheritKey]
		}
	}

	if d.config["ipv4.address"] != "" {
		// Check that DHCPv4 is enabled on parent network (needed to use static assigned IPs).
		if n.DHCPv4Subnet() == nil {
			return fmt.Errorf("Cannot specify %q when DHCP is disabled on network %q", "ipv4.address", d.config["network"])
		}

		ip, subnet, err := net.ParseCIDR(netConfig["ipv4.address"])
		if err != nil {
			return fmt.Errorf("Invalid network ipv4.address: %w", err)
		}

		// Check the static IP supplied is valid for the linked network. It should be part of the
		// network's subnet, but not necessarily part of the dynamic allocation ranges.
		if !dhcpalloc.DHCPValidIP(subnet, nil, net.ParseIP(d.config["ipv4.address"])) {
			return fmt.Errorf("Device IP address %q not within network %q subnet", d.config["ipv4.address"], d.config["network"])
		}

		// IP should not be the same as the parent managed network address.
		if ip.Equal(net.ParseIP(d.config["ipv4.address"])) {
			return fmt.Errorf("IP address %q is assigned to parent managed network device %q", d.config["ipv4.address"], d.config["parent"])
		}
	}

	if d.config["ipv6.address"] != "" {
		// Check that DHCPv6 is enabled on parent network (needed to use static assigned IPs).
		if n.DHCPv6Subnet() == nil || shared.IsFalseOrEmpty(netConfig["ipv6.dhcp.stateful"]) {
			return fmt.Errorf("Cannot specify %q when DHCP or %q are disabled on network %q", "ipv6.address", "ipv6.dhcp.stateful", d.config["network"])
		}

		// Static IPv6 is allowed only if static IPv4 is set as well.
		if d.config["ipv4.address"] == "" {
			return fmt.Errorf("Cannot specify %q when %q is not set", "ipv6.address", "ipv4.address")
		}

		ip, subnet, err := net.ParseCIDR(netConfig["ipv6.address"])
		if err != nil {
			return fmt.Errorf("Invalid network ipv6.address: %w", err)
		}

		// Check the static IP supplied is valid for the linked network. It should be part of the
		// network's subnet, but not necessarily part of the dynamic allocation ranges.
		if !dhcpalloc.DHCPValidIP(subnet, nil, net.ParseIP(d.config["ipv6.address"])) {
			return fmt.Errorf("Device IP address %q not within network %q subnet", d.config["ipv6.address"], d.config["network"])
		}

		// IP should not be the same as the parent managed network address.
		if ip.Equal(net.ParseIP(d.config["ipv6.address"])) {
			return fmt.Errorf("IP address %q is assigned to parent managed network device %q", d.config["ipv6.address"], d.config["parent"])
		}
	}

	// Apply network level config options to device config before validation.
	d.config["mtu"] = netConfig["bridge.mtu"]

	// Check VLAN ID is valid.
	if d.config["vlan"] != "" {
		nestedVLAN, err := strconv.ParseUint(d.config["vlan"], 10, 16)
		if err != nil {
			return fmt.Errorf("Invalid VLAN ID %q: %w", d.config["vlan"], err)
		}

		if nestedVLAN < 1 || nestedVLAN > 4095 {
			return fmt.Errorf("Invalid VLAN ID %q: Must be between 1 and 4095 inclusive", d.config["vlan"])
		}
	}

	// Perform checks that require instance (those not appropriate to do during profile validation).
	if d.inst != nil {
		// Check nested VLAN combination settings are valid. Requires instance for validation as settings
		// may come from a combination of profile and instance configs.
		if d.config["nested"] != "" {
			if d.config["vlan"] == "" {
				return errors.New("VLAN must be specified with a nested NIC")
			}

			// Check the NIC that this NIC is nested under exists on this instance and shares same
			// parent network.
			var nestedParentNIC string
			for devName, devConfig := range instConf.ExpandedDevices() {
				if devName != d.config["nested"] || devConfig["type"] != "nic" {
					continue
				}

				if devConfig["network"] != d.config["network"] {
					return errors.New("The nested parent NIC must be connected to same network as this NIC")
				}

				nestedParentNIC = devName
				break
			}

			if nestedParentNIC == "" {
				return fmt.Errorf("Instance does not have a NIC called %q for nesting under", d.config["nested"])
			}
		} else if d.config["vlan"] != "" {
			return errors.New("Specifying a VLAN requires that this NIC be nested")
		}

		// Check there isn't another NIC with any of the same addresses specified on the same network.
		// Can only validate this when the instance is supplied (and not doing profile validation).
		err := d.checkAddressConflict()
		if err != nil {
			return err
		}
	}

	// Internal routes are installed on the network's router, so they are reserved to the network's own project
	// (or unrestricted projects).
	if shared.IsTrue(instProject.Config["restricted"]) && instProject.Name != networkProjectName {
		for _, k := range []string{"ipv4.routes", "ipv6.routes"} {
			if d.config[k] != "" {
				return fmt.Errorf("Cannot use %q in a restricted project on a network from another project", k)
			}
		}
	}

	rules := nicValidationRules(requiredFields, optionalFields, instConf)

	// Now run normal validation.
	err = d.config.Validate(rules)
	if err != nil {
		return err
	}

	// Check IP external routes are within the network's external routes.
	var externalRoutes []*net.IPNet
	for _, k := range []string{"ipv4.routes.external", "ipv6.routes.external"} {
		if d.config[k] == "" {
			continue
		}

		externalRoutes, err = network.SubnetParseAppend(externalRoutes, shared.SplitNTrimSpace(d.config[k], ",", -1, false)...)
		if err != nil {
			return err
		}
	}

	if len(externalRoutes) > 0 {
		err = d.network.InstanceDevicePortValidateExternalRoutes(instConf.Project(), d.inst, d.name, externalRoutes)
		if err != nil {
			return err
		}
	}

	// Check the default ACL actions don't change those of a network with ACLs.
	err = d.network.InstanceDevicePortValidateACLDefaults(instConf.Project(), d.inst, d.name, d.config)
	if err != nil {
		return err
	}

	// Check Security ACLs exist and can be applied to the network.
	if d.config["security.acls"] != "" {
		aclNames := shared.SplitNTrimSpace(d.config["security.acls"], ",", -1, true)

		err = acl.Exists(context.TODO(), d.state, networkProjectName, aclNames...)
		if err != nil {
			return err
		}

		err = acl.OVNValidateACLPeers(context.TODO(), d.state, networkProjectName, d.config["network"], aclNames...)
		if err != nil {
			return err
		}
	}

	// Validate that NIC passthrough does not allow IPs from OVN range.
	err = d.validateExternalRoutes()
	if err != nil {
		return err
	}

	return nil
}

// validateExternalRoutes checks that external routes do not allow to passthrough IPs from OVN range.
func (d *nicOVN) validateExternalRoutes() error {
	var (
		routesListIPv4 []*net.IPNet
		routesListIPv6 []*net.IPNet

		ovnRangesListIPv4 []*shared.IPRange
		ovnRangesListIPv6 []*shared.IPRange

		err error
	)

	uplinkNet, err := d.uplinkNetwork(d.network)
	if err != nil {
		return err
	}

	uplinkConfig := uplinkNet.Config()

	if d.config["ipv4.routes.external"] != "" {
		routesListIPv4, err = shared.ParseNetworks(d.config["ipv4.routes.external"])
		if err != nil {
			return fmt.Errorf("Failed parsing ipv4.routes.external: %w", err)
		}

		if uplinkConfig["ipv4.ovn.ranges"] != "" {
			ovnRangesListIPv4, err = shared.ParseIPRanges(uplinkConfig["ipv4.ovn.ranges"])
			if err != nil {
				return fmt.Errorf("Failed parsing ipv4.ovn.ranges: %w", err)
			}
		}
	}

	if d.config["ipv6.routes.external"] != "" {
		routesListIPv6, err = shared.ParseNetworks(d.config["ipv6.routes.external"])
		if err != nil {
			return fmt.Errorf("Failed parsing ipv6.routes.external: %w", err)
		}

		if uplinkConfig["ipv6.ovn.ranges"] != "" {
			ovnRangesListIPv6, err = shared.ParseIPRanges(uplinkConfig["ipv6.ovn.ranges"])
			if err != nil {
				return fmt.Errorf("Failed parsing ipv6.ovn.ranges: %w", err)
			}
		}
	}

	// Validate "ipv4.routes.external".
	for _, routes := range routesListIPv4 {
		for _, ovnRange := range ovnRangesListIPv4 {
			if ovnRange.ContainsIP(routes.IP.To16()) {
				return fmt.Errorf(`Route %q overlaps with "ipv4.ovn.ranges" (%q)`, routes, ovnRange)
			}
		}
	}

	// Validate "ipv6.routes.external".
	for _, routes := range routesListIPv6 {
		for _, ovnRange := range ovnRangesListIPv6 {
			if ovnRange.ContainsIP(routes.IP.To16()) {
				return fmt.Errorf(`Route %q overlaps with "ipv6.ovn.ranges" (%q)`, routes, ovnRange)
			}
		}
	}

	return nil
}

// checkAddressConflict checks for conflicting IP/MAC addresses on another NIC connected to same network.
// Can only validate this when the instance is supplied (and not doing profile validation).
// Returns api.StatusError with status code set to http.StatusConflict if conflicting address found.
func (d *nicOVN) checkAddressConflict() error {
	ourNICIPs := make(map[string]net.IP, 2)
	ourNICIPs["ipv4.address"] = net.ParseIP(d.config["ipv4.address"])
	ourNICIPs["ipv6.address"] = net.ParseIP(d.config["ipv6.address"])

	ourNICMAC, _ := net.ParseMAC(d.config["hwaddr"])
	if ourNICMAC == nil {
		ourNICMAC, _ = net.ParseMAC(d.volatileGet()["hwaddr"])
	}

	// Check if any instance devices use this network.
	err := network.UsedByInstanceDevices(d.state, d.network.Project(), d.network.Name(), d.network.Type(), func(inst db.InstanceArgs, nicName string, nicConfig map[string]string) error {
		// Skip our own device. This avoids triggering duplicate device errors during
		// updates or when making temporary copies of our instance during migrations.
		sameLogicalInstance := instance.IsSameLogicalInstance(d.inst, &inst)
		if sameLogicalInstance && d.Name() == nicName {
			return nil
		}

		// Check there isn't another instance with the same DNS name connected to managed network.
		sameLogicalInstanceNestedNIC := sameLogicalInstance && (d.config["nested"] != "" || nicConfig["nested"] != "")
		if d.network != nil && !sameLogicalInstanceNestedNIC && nicCheckDNSNameConflict(d.inst.Name(), inst.Name) {
			if sameLogicalInstance {
				return api.StatusErrorf(http.StatusConflict, "Instance DNS name %q conflict between %q and %q because both are connected to same network", strings.ToLower(inst.Name), d.name, nicName)
			}

			return api.StatusErrorf(http.StatusConflict, "Instance DNS name %q already used on network", strings.ToLower(inst.Name))
		}

		// Check NIC's MAC address doesn't match this NIC's MAC address.
		devNICMAC, _ := net.ParseMAC(nicConfig["hwaddr"])
		if devNICMAC == nil {
			devNICMAC, _ = net.ParseMAC(inst.Config[fmt.Sprintf("volatile.%s.hwaddr", nicName)])
		}

		if ourNICMAC != nil && devNICMAC != nil && bytes.Equal(ourNICMAC, devNICMAC) {
			return api.StatusErrorf(http.StatusConflict, "MAC address %q already defined on another NIC", devNICMAC.String())
		}

		// Check NIC's static IPs don't match this NIC's static IPs.
		for _, key := range []string{"ipv4.address", "ipv6.address"} {
			if d.config[key] == "" {
				continue // No static IP specified on this NIC.
			}

			// Parse IPs to avoid being tripped up by presentation differences.
			devNICIP := net.ParseIP(nicConfig[key])

			if ourNICIPs[key] != nil && devNICIP != nil && ourNICIPs[key].Equal(devNICIP) {
				return api.StatusErrorf(http.StatusConflict, "IP address %q already defined on another NIC", devNICIP.String())
			}
		}

		return nil
	})
	if err != nil {
		return err
	}

	return nil
}

// checkPortAddressConflict checks that the NIC's addresses aren't held by another port on the network's
// internal switch (their dynamic addresses aren't in the NIC configs).
// This needs the OVN northbound database, so it is only run right before the NIC's port is set up on start
// or update rather than during validation. Instances with conflicting NICs can still be created, copied or
// restored, as with the other address conflicts, but the NIC can't be started.
// Returns api.StatusError with status code set to http.StatusConflict if conflicting address found.
func (d *nicOVN) checkPortAddressConflict() error {
	hwaddr := d.config["hwaddr"]
	if hwaddr == "" {
		hwaddr = d.volatileGet()["hwaddr"]
	}

	return d.network.InstanceDevicePortValidateAddresses(d.inst.LocalConfig()["volatile.uuid"], d.name, d.config["ipv4.address"], d.config["ipv6.address"], hwaddr)
}

// Add is run when a device is added to a non-snapshot instance whether or not the instance is running.
func (d *nicOVN) Add() error {
	networkVethFillFromVolatile(d.config, d.volatileGet())

	uplinkNet, err := d.uplinkNetwork(d.network)
	if err != nil {
		return err
	}

	nicSetupOpts := &network.OVNInstanceNICSetupOpts{
		InstanceUUID: d.inst.LocalConfig()["volatile.uuid"],
		DNSName:      d.inst.Name(),
		DeviceName:   d.name,
		DeviceConfig: d.config,
		UplinkConfig: uplinkNet.Config(),
	}

	// Don't create the port if its addresses are held by another NIC's port. As with the other address
	// conflicts, this still allows the instance to be created, copied or restored, and the conflict is
	// reported when starting the NIC.
	err = d.checkPortAddressConflict()
	if err != nil {
		if api.StatusErrorCheck(err, http.StatusConflict) {
			d.logger.Warn("Skipping OVN port creation due to address conflict", logger.Ctx{"err": err})
			return nil
		}

		return err
	}

	// Add new OVN logical switch port for instance.
	_, err = d.network.InstanceDevicePortAdd(nicSetupOpts, nil)
	if err != nil {
		return fmt.Errorf("Failed adding OVN port: %w", err)
	}

	return nil
}

// PreStartCheck checks the managed parent network is available (if relevant).
func (d *nicOVN) PreStartCheck() error {
	// Non-managed network NICs are not relevant for checking managed network availability.
	if d.network == nil {
		return nil
	}

	// If managed network is not available, don't try and start instance.
	if d.network.LocalStatus() == api.NetworkStatusUnavailable {
		return api.StatusErrorf(http.StatusServiceUnavailable, "Network %q unavailable on this server", d.network.Name())
	}

	return nil
}

// validateEnvironment checks the runtime environment for correctness.
func (d *nicOVN) validateEnvironment() error {
	if d.inst.Type() == instancetype.Container && d.config["name"] == "" {
		return errors.New("Requires name property to start")
	}

	integrationBridge := d.state.GlobalConfig.NetworkOVNIntegrationBridge()

	if !network.InterfaceExists(integrationBridge) {
		return fmt.Errorf("OVS integration bridge device %q does not exist", integrationBridge)
	}

	return nil
}

// Start is run when the device is added to a running instance or instance is starting up.
func (d *nicOVN) Start() (*deviceConfig.RunConfig, error) {
	err := d.validateEnvironment()
	if err != nil {
		return nil, err
	}

	reverter := revert.New()
	defer reverter.Fail()

	saveData := make(map[string]string)
	saveData["host_name"] = d.config["host_name"]

	uplinkNet, err := d.uplinkNetwork(d.network)
	if err != nil {
		return nil, err
	}

	// Setup the host network interface (if not nested).
	var peerName, integrationBridgeNICName string
	var mtu uint32
	var vfPCIDev *pcidev.Device
	var vDPADevice *ip.VDPADev
	var pciIOMMUGroup uint64

	if d.config["nested"] != "" {
		delete(saveData, "host_name") // Nested NICs don't have a host side interface.
	} else {
		switch d.config["acceleration"] {
		case "sriov", "vdpa":
			var cleanup revert.Hook
			cleanup, integrationBridgeNICName, peerName, vfPCIDev, pciIOMMUGroup, vDPADevice, err = d.setupAcceleration(saveData)
			if err != nil {
				return nil, fmt.Errorf("Failed setting up acceleration: %w", err)
			}

			reverter.Add(cleanup)
		default:
			// Specify the OVN integration bridge as parent so that the veth/tap pair setup can take
			// its MTU into account to avoid lowering it.
			d.config["parent"] = d.state.GlobalConfig.NetworkOVNIntegrationBridge()

			// Create veth pair and configure the peer end with custom hwaddr and mtu if supplied.
			if d.inst.Type() == instancetype.Container {
				if saveData["host_name"] == "" {
					saveData["host_name"], err = d.generateHostName("veth", d.config["hwaddr"])
					if err != nil {
						return nil, err
					}
				}

				integrationBridgeNICName = saveData["host_name"]
				peerName, mtu, err = networkCreateVethPair(saveData["host_name"], d.config)
				if err != nil {
					return nil, err
				}
			} else if d.inst.Type() == instancetype.VM {
				if saveData["host_name"] == "" {
					saveData["host_name"], err = d.generateHostName("tap", d.config["hwaddr"])
					if err != nil {
						return nil, err
					}
				}

				integrationBridgeNICName = saveData["host_name"]
				peerName = saveData["host_name"] // VMs use the host_name to link to the TAP FD.
				mtu, err = networkCreateTap(saveData["host_name"], d.config, networkTapMultiQueueSupported(d.inst))
				if err != nil {
					return nil, err
				}
			}

			reverter.Add(func() { _ = network.InterfaceRemove(saveData["host_name"]) })
		}
	}

	// Populate device config with volatile fields if needed.
	networkVethFillFromVolatile(d.config, saveData)

	nicSetupOpts := &network.OVNInstanceNICSetupOpts{
		InstanceUUID: d.inst.LocalConfig()["volatile.uuid"],
		DNSName:      d.inst.Name(),
		DeviceName:   d.name,
		DeviceConfig: d.config,
		UplinkConfig: uplinkNet.Config(),
	}

	// Ensure the underlying OVN logical switch port exists.
	// The operation is idempotent and safe to call even if the port already exists.
	// It is required for the case when the switch port couldn't be created during Add().
	// This might happen if there is an IP conflict with an existing port (e.g. caused by copying an instance).
	err = d.checkPortAddressConflict()
	if err != nil {
		return nil, err
	}

	logicalPortName, err := d.network.InstanceDevicePortAdd(nicSetupOpts, nil)
	if err != nil {
		return nil, fmt.Errorf("Failed adding OVN port: %w", err)
	}

	// Associated host side interface to OVN logical switch port (if not nested).
	if integrationBridgeNICName != "" {
		cleanup, err := d.setupHostNIC(integrationBridgeNICName, logicalPortName)
		if err != nil {
			return nil, err
		}

		reverter.Add(cleanup)
	}

	// Ensure to call this after setting up the host side interface.
	// This allows triggering actions that require the logical port to be up.
	err = d.network.InstanceDevicePortStart(d.inst)
	if err != nil {
		return nil, fmt.Errorf("Failed starting up OVN port: %w", err)
	}

	runConf := deviceConfig.RunConfig{}

	// Get local chassis ID for chassis group.
	ovs := openvswitch.NewOVS()
	chassisID, err := ovs.ChassisID()
	if err != nil {
		return nil, fmt.Errorf("Failed getting OVS Chassis ID: %w", err)
	}

	ovnClient, err := openvswitch.NewOVN(d.state.GlobalConfig.NetworkOVNNorthboundConnection(), d.state.GlobalConfig.NetworkOVNSSL)
	if err != nil {
		return nil, fmt.Errorf("Failed getting OVN client: %w", err)
	}

	// Add post start hook for setting logical switch port chassis once instance has been started.
	runConf.PostHooks = append(runConf.PostHooks, func() error {
		err := ovnClient.LogicalSwitchPortOptionsSet(logicalPortName, map[string]string{"requested-chassis": chassisID})
		if err != nil {
			return fmt.Errorf("Failed setting logical switch port chassis ID: %w", err)
		}

		return nil
	})

	runConf.PostHooks = append(runConf.PostHooks, d.postStart)

	err = d.volatileSet(saveData)
	if err != nil {
		return nil, err
	}

	// Return instance network interface configuration (if not nested).
	if saveData["host_name"] != "" {
		runConf.NetworkInterface = []deviceConfig.RunConfigItem{
			{Key: "type", Value: "phys"},
			{Key: "name", Value: d.config["name"]},
			{Key: "flags", Value: "up"},
			{Key: "link", Value: peerName},
		}

		instType := d.inst.Type()

		switch instType {
		case instancetype.VM:
			switch d.config["acceleration"] {
			case "sriov":
				runConf.NetworkInterface = append(runConf.NetworkInterface,
					[]deviceConfig.RunConfigItem{
						{Key: "devName", Value: d.name},
						{Key: "pciSlotName", Value: vfPCIDev.SlotName},
						{Key: "pciIOMMUGroup", Value: strconv.FormatUint(pciIOMMUGroup, 10)},
						{Key: "mtu", Value: strconv.FormatUint(uint64(mtu), 10)},
					}...)
			case "vdpa":
				if vDPADevice == nil {
					return nil, errors.New("vDPA device is nil")
				}

				runConf.NetworkInterface = append(runConf.NetworkInterface,
					[]deviceConfig.RunConfigItem{
						{Key: "devName", Value: d.name},
						{Key: "pciSlotName", Value: vfPCIDev.SlotName},
						{Key: "pciIOMMUGroup", Value: strconv.FormatUint(pciIOMMUGroup, 10)},
						{Key: "maxVQP", Value: strconv.FormatUint(uint64(vDPADevice.MaxVQs/2), 10)},
						{Key: "vDPADevName", Value: vDPADevice.Name},
						{Key: "vhostVDPAPath", Value: vDPADevice.VhostVDPA.Path},
						{Key: "mtu", Value: strconv.FormatUint(uint64(mtu), 10)},
					}...)
			default:
				runConf.NetworkInterface = append(runConf.NetworkInterface,
					[]deviceConfig.RunConfigItem{
						{Key: "devName", Value: d.name},
						{Key: "hwaddr", Value: d.config["hwaddr"]},
						{Key: "mtu", Value: strconv.FormatUint(uint64(mtu), 10)},
					}...)
			}

		case instancetype.Container:
			runConf.NetworkInterface = append(runConf.NetworkInterface,
				deviceConfig.RunConfigItem{Key: "hwaddr", Value: d.config["hwaddr"]},
			)
		}
	}

	reverter.Success()
	return &runConf, nil
}

// setupAcceleration configures SRIOV and VDPA acceleration. It allocates host-side virtual functions from a
// physical function (interface) and returns information about the representor port, VF interface and VF device.
// Accepts saveData which is used to store volatile config keys about the VF allocated.
func (d *nicOVN) setupAcceleration(saveData map[string]string) (cleanup revert.Hook, vfRepresentor string, vfDev string, vfPCIDev *pcidev.Device, pciIOMMUGroup uint64, vDPADevice *ip.VDPADev, err error) {
	instType := d.inst.Type()
	if d.config["acceleration"] == "vdpa" && instType == instancetype.Container {
		return nil, "", "", nil, 0, nil, errors.New("VDPA acceleration is not supported for containers")
	}

	ovs := openvswitch.NewOVS()
	if !ovs.HardwareOffloadingEnabled() {
		return nil, "", "", nil, 0, nil, errors.New("OVN NIC acceleration requires hardware offloading to be enabled in OVS")
	}

	if instType == instancetype.VM {
		// Load required modules for acceleration.
		switch d.config["acceleration"] {
		case "sriov":
			err = util.LoadModule("vfio-pci")
			if err != nil {
				return nil, "", "", nil, 0, nil, fmt.Errorf("Error loading %q module: %w", "vfio-pci", err)
			}

		case "vdpa":
			err = util.LoadModule("vdpa")
			if err != nil {
				return nil, "", "", nil, 0, nil, fmt.Errorf("Error loading %q module: %w", "vdpa", err)
			}

			err = util.LoadModule("vhost_vdpa")
			if err != nil {
				return nil, "", "", nil, 0, nil, fmt.Errorf("Error loading %q module: %w", "vhost_vdpa", err)
			}
		}
	}

	reverter := revert.New()
	defer reverter.Fail()

	var pfCandidates []network.PFSwitchDevPort

	// Find and setup free VF exclusively.
	network.SRIOVVirtualFunctionMutex.Lock()
	defer network.SRIOVVirtualFunctionMutex.Unlock()

	if d.config["acceleration.parent"] != "" {
		for _, port := range shared.SplitNTrimSpace(d.config["acceleration.parent"], ",", -1, true) {
			pf, err := network.SRIOVGetSwitchAndPFID(port)
			if err != nil {
				return nil, "", "", nil, 0, nil, fmt.Errorf("Failed getting switch and PF ID for port %q: %w", port, err)
			}

			pfCandidates = append(pfCandidates, *pf)
		}

		if len(pfCandidates) < 1 {
			return nil, "", "", nil, 0, nil, errors.New(`No PF candidates specified in "acceleration.parent"`)
		}
	} else {
		// Get all ports on the integration bridge.
		ports, err := ovs.BridgePortList(d.state.GlobalConfig.NetworkOVNIntegrationBridge())
		if err != nil {
			return nil, "", "", nil, 0, nil, fmt.Errorf("Failed getting OVS integration bridge port list: %w", err)
		}

		for _, port := range ports {
			pf, err := network.SRIOVGetSwitchAndPFID(port)
			if err != nil {
				continue // Skip non-PF ports.
			}

			pfCandidates = append(pfCandidates, *pf)
		}

		if len(pfCandidates) < 1 {
			return nil, "", "", nil, 0, nil, errors.New(`No PF candidates connected to OVS integration bridge. Add PFs to integration bridge or specify via "acceleration.parent"`)
		}
	}

	vfParent, vfRepresentor, vfDev, vfID, err := network.SRIOVFindFreeVFAndRepresentor(d.state, pfCandidates)
	if err != nil {
		pfCandidateNames := make([]string, 0, len(pfCandidates))
		for _, pf := range pfCandidates {
			pfCandidateNames = append(pfCandidateNames, pf.Name)
		}

		return nil, "", "", nil, 0, nil, fmt.Errorf("Failed allocating acceleration VF from PFs %v: %w", pfCandidateNames, err)
	}

	// Claim the SR-IOV virtual function (VF) on the parent (PF) and get the PCI information.
	vfPCIDev, pciIOMMUGroup, err = networkSRIOVSetupVF(d.deviceCommon, vfParent, vfDev, vfID, false, saveData)
	if err != nil {
		return nil, "", "", nil, 0, nil, fmt.Errorf("Failed setting up acceleration VF: %w", err)
	}

	reverter.Add(func() {
		_ = networkSRIOVRestoreVF(d.deviceCommon, false, saveData)
	})

	switch d.config["acceleration"] {
	case "sriov":
		// Setup the guest network interface.
		if instType == instancetype.Container {
			err := networkSRIOVSetupContainerVFNIC(saveData["host_name"], d.config)
			if err != nil {
				return nil, "", "", nil, 0, nil, fmt.Errorf("Failed setting up container VF NIC: %w", err)
			}
		}
	case "vdpa":
		// Create the vDPA management device
		vDPADevice, err = ip.AddVDPADevice(vfPCIDev.SlotName, saveData)
		if err != nil {
			return nil, "", "", nil, 0, nil, err
		}
	}

	cleanup = reverter.Clone().Fail
	reverter.Success()
	return cleanup, vfRepresentor, vfDev, vfPCIDev, pciIOMMUGroup, vDPADevice, nil
}

// uplinkNetwork loads the uplink network for the specified OVN network.
func (d *nicOVN) uplinkNetwork(parentNet network.Network) (network.Network, error) {
	if parentNet == nil {
		return nil, fmt.Errorf("Parent network is missing for NIC device %q", d.name)
	}

	if parentNet.Config() == nil {
		return nil, fmt.Errorf("Network config is missing for NIC device %q", d.name)
	}

	uplinkName := parentNet.Config()["network"]
	if uplinkName == "" {
		return nil, fmt.Errorf(`OVN network %q is missing "network" config option`, parentNet.Name())
	}

	uplinkNet, err := network.LoadByName(d.state, api.ProjectDefaultName, uplinkName)
	if err != nil {
		return nil, fmt.Errorf("Failed loading uplink network %q: %w", uplinkName, err)
	}

	return uplinkNet, nil
}

// postStart is run after the device is added to the instance.
func (d *nicOVN) postStart() error {
	uplinkNet, err := d.uplinkNetwork(d.network)
	if err != nil {
		return err
	}

	err = bgpAddPrefix(&d.deviceCommon, d.network, bgp.OwnerNetworkOVN(uplinkNet.ID(), d.network.ID()), d.config)
	if err != nil {
		return err
	}

	return nil
}

// Update applies configuration changes to a device.
// The underlying switch port gets removed and re-added.
func (d *nicOVN) Update(oldDevices deviceConfig.Devices, isRunning bool) error {
	oldConfig := oldDevices[d.name]

	// Populate device config with volatile fields if needed.
	networkVethFillFromVolatile(d.config, d.volatileGet())

	ipv4Changed := d.config["ipv4.address"] != oldConfig["ipv4.address"]
	ipv6Changed := d.config["ipv6.address"] != oldConfig["ipv6.address"]
	aclsChanged := d.config["security.acls"] != oldConfig["security.acls"]

	// If an IP address has changed, re-check for address conflicts.
	if ipv4Changed || ipv6Changed {
		err := d.checkAddressConflict()
		if err != nil {
			return err
		}
	}

	// If IP addresses or ACLs changed, update the OVN logical switch port.
	if ipv4Changed || ipv6Changed || aclsChanged {
		// Check the addresses against the other ports before creating or updating the port, which an ACL
		// change also does, as Add() skips creating the port of a NIC with a conflicting address.
		err := d.checkPortAddressConflict()
		if err != nil {
			return err
		}

		newACLs := shared.SplitNTrimSpace(d.config["security.acls"], ",", -1, true)

		// Work out which ACLs have been removed.
		var removedACLs []string
		if aclsChanged {
			oldACLs := shared.SplitNTrimSpace(oldConfig["security.acls"], ",", -1, true)
			for _, oldACL := range oldACLs {
				if !slices.Contains(newACLs, oldACL) {
					removedACLs = append(removedACLs, oldACL)
				}
			}
		}

		// Load uplink network config.
		uplinkNet, err := d.uplinkNetwork(d.network)
		if err != nil {
			return err
		}

		nicSetupOpts := &network.OVNInstanceNICSetupOpts{
			InstanceUUID: d.inst.LocalConfig()["volatile.uuid"],
			DNSName:      d.inst.Name(),
			DeviceName:   d.name,
			DeviceConfig: d.config,
			UplinkConfig: uplinkNet.Config(),
		}

		// Remove the port only when IP addresses have changed.
		if ipv4Changed || ipv6Changed {
			err = d.network.InstanceDevicePortRemove(nicSetupOpts)
			if err != nil {
				return fmt.Errorf("Failed removing old instance device port config: %w", err)
			}
		}

		// Always try to add the port to apply any ACL changes.
		_, err = d.network.InstanceDevicePortAdd(nicSetupOpts, removedACLs)
		if err != nil {
			return fmt.Errorf("Failed adding updated instance device port config: %w", err)
		}

		// Signal a restart of the device.
		err = d.network.InstanceDevicePortStart(d.inst)
		if err != nil {
			return fmt.Errorf("Failed starting up OVN port: %w", err)
		}

		if isRunning {
			// If an address has changed and if the instance is running, we should bounce the host-side
			// veth interface to give the instance a chance to detect the change and re-apply for an
			// updated lease with new IP address.
			if (ipv4Changed || ipv6Changed) && d.config["host_name"] != "" && network.InterfaceExists(d.config["host_name"]) {
				link := &ip.Link{Name: d.config["host_name"]}
				err := link.SetDown()
				if err != nil {
					return err
				}

				err = link.SetUp()
				if err != nil {
					return err
				}
			}
		}

		// Clean up unused ACL port groups.
		if len(removedACLs) > 0 {
			client, err := openvswitch.NewOVN(d.state.GlobalConfig.NetworkOVNNorthboundConnection(), d.state.GlobalConfig.NetworkOVNSSL)
			if err != nil {
				return fmt.Errorf("Failed getting OVN client: %w", err)
			}

			err = acl.OVNPortGroupDeleteIfUnused(context.TODO(), d.state, d.logger, client, d.network.Project(), d.inst, d.name, newACLs...)
			if err != nil {
				return fmt.Errorf("Failed removing unused OVN port groups: %w", err)
			}
		}
	}

	// If an external address changed, update the BGP advertisements.
	var oldNetwork network.Network = d.network
	if oldConfig["network"] != "" && oldConfig["network"] != d.config["network"] {
		networkProjectName, _, err := project.NetworkProject(d.state.DB.Cluster, d.inst.Project().Name)
		if err != nil {
			return fmt.Errorf("Failed loading network project name: %w", err)
		}

		oldNetwork, err = network.LoadByName(d.state, networkProjectName, oldConfig["network"])
		if err != nil {
			return fmt.Errorf("Failed loading old network %q: %w", oldConfig["network"], err)
		}
	}

	oldUplinkNet, err := d.uplinkNetwork(oldNetwork)
	if err != nil {
		return err
	}

	err = bgpRemovePrefix(&d.deviceCommon, bgp.OwnerNetworkOVN(oldUplinkNet.ID(), oldNetwork.ID()))
	if err != nil {
		return err
	}

	uplinkNet, err := d.uplinkNetwork(d.network)
	if err != nil {
		return err
	}

	err = bgpAddPrefix(&d.deviceCommon, d.network, bgp.OwnerNetworkOVN(uplinkNet.ID(), d.network.ID()), d.config)
	if err != nil {
		return err
	}

	return nil
}

func (d *nicOVN) findRepresentorPort(volatile map[string]string) (string, error) {
	pf, err := network.SRIOVGetSwitchAndPFID(volatile["last_state.vf.parent"])
	if err != nil {
		return "", fmt.Errorf("Failed finding physical parent switch and PF ID to release representor port: %w", err)
	}

	sysClassNet := "/sys/class/net"
	nics, err := os.ReadDir(sysClassNet)
	if err != nil {
		return "", fmt.Errorf("Failed reading NICs directory %q: %w", sysClassNet, err)
	}

	vfID, err := strconv.Atoi(volatile["last_state.vf.id"])
	if err != nil {
		return "", fmt.Errorf("Failed parsing last VF ID %q: %w", volatile["last_state.vf.id"], err)
	}

	// Track down the representor port to remove it from the integration bridge.
	representorPort := network.SRIOVFindRepresentorPort(nics, pf.SwitchID, pf.PFID, vfID)
	if representorPort == "" {
		return "", errors.New("Failed finding representor")
	}

	return representorPort, nil
}

// Stop is run when the device is removed from the instance.
func (d *nicOVN) Stop() (*deviceConfig.RunConfig, error) {
	runConf := deviceConfig.RunConfig{
		PostHooks: []func() error{d.postStop},
	}

	v := d.volatileGet()

	var err error

	networkVethFillFromVolatile(d.config, v)
	ovs := openvswitch.NewOVS()

	integrationBridgeNICName := d.config["host_name"]
	if d.config["acceleration"] == "sriov" || d.config["acceleration"] == "vdpa" {
		integrationBridgeNICName, err = d.findRepresentorPort(v)
		if err != nil {
			d.logger.Error("Failed finding representor port to detach from OVS integration bridge", logger.Ctx{"err": err})
		}
	}

	// If there is integrationBridgeNICName specified, then try and remove it from the OVS integration bridge.
	// Do this early on during the stop process to prevent any future error from leaving the OVS port present
	// as if the instance is being migrated, this can cause port conflicts in OVN if the instance comes up on
	// another LXD host later.
	if integrationBridgeNICName != "" {
		integrationBridge := d.state.GlobalConfig.NetworkOVNIntegrationBridge()

		// Detach host-side end of veth pair from OVS integration bridge.
		err = ovs.BridgePortDelete(integrationBridge, integrationBridgeNICName)
		if err != nil {
			// Don't fail here as we want the postStop hook to run to clean up the local veth pair.
			d.logger.Error("Failed detaching interface from OVS integration bridge", logger.Ctx{"interface": integrationBridgeNICName, "bridge": integrationBridge, "err": err})
		}
	}

	// Remove BGP announcements.
	uplinkNet, err := d.uplinkNetwork(d.network)
	if err != nil {
		return nil, err
	}

	err = bgpRemovePrefix(&d.deviceCommon, bgp.OwnerNetworkOVN(uplinkNet.ID(), d.network.ID()))
	if err != nil {
		return nil, err
	}

	return &runConf, nil
}

// postStop is run after the device is removed from the instance.
func (d *nicOVN) postStop() error {
	defer func() {
		_ = d.volatileSet(map[string]string{
			"host_name":                "",
			"last_state.hwaddr":        "",
			"last_state.device":        "",
			"last_state.mtu":           "",
			"last_state.created":       "",
			"last_state.vdpa.name":     "",
			"last_state.vf.parent":     "",
			"last_state.vf.id":         "",
			"last_state.vf.hwaddr":     "",
			"last_state.vf.vlan":       "",
			"last_state.vf.spoofcheck": "",
			"last_state.pci.driver":    "",
		})
	}()

	v := d.volatileGet()

	networkVethFillFromVolatile(d.config, v)

	if d.config["acceleration"] == "sriov" {
		network.SRIOVVirtualFunctionMutex.Lock()
		defer network.SRIOVVirtualFunctionMutex.Unlock()

		// Restoring host-side interface.
		err := networkSRIOVRestoreVF(d.deviceCommon, false, v)
		if err != nil {
			return err
		}

		link := &ip.Link{Name: d.config["host_name"]}
		err = link.SetDown()
		if err != nil {
			return fmt.Errorf("Failed bringing down the host interface %s: %w", d.config["host_name"], err)
		}
	} else if d.config["acceleration"] == "vdpa" {
		network.SRIOVVirtualFunctionMutex.Lock()
		defer network.SRIOVVirtualFunctionMutex.Unlock()

		// Retrieve the last state vDPA device name.
		vDPADevName, ok := v["last_state.vdpa.name"]
		if !ok {
			return errors.New("Failed finding PCI slot name for vDPA device")
		}

		// Delete the vDPA management device.
		err := ip.DeleteVDPADevice(vDPADevName)
		if err != nil {
			return err
		}

		// Restoring host-side interface.
		err = networkSRIOVRestoreVF(d.deviceCommon, false, v)
		if err != nil {
			return err
		}

		link := &ip.Link{Name: d.config["host_name"]}
		err = link.SetDown()
		if err != nil {
			return fmt.Errorf("Failed bringing down the host interface %q: %w", d.config["host_name"], err)
		}
	} else if d.config["host_name"] != "" && shared.PathExists("/sys/class/net/"+d.config["host_name"]) {
		// Removing host-side end of veth pair will delete the peer end too.
		err := network.InterfaceRemove(d.config["host_name"])
		if err != nil {
			return fmt.Errorf("Failed removing interface %q: %w", d.config["host_name"], err)
		}
	}

	return nil
}

// PreRemoveCheck indicates if the device is available for removal.
func (d *nicOVN) PreRemoveCheck() error {
	// Check if this device is referenced by any load balancer pool on this network.
	// Reject removal if so, as the instance must be removed from the pool first.
	return d.network.InstanceDevicePortValidateUseByLoadBalancer(d.inst)
}

// Remove is run when the device is removed from the instance or the instance is deleted.
func (d *nicOVN) Remove() error {
	// Check for port groups that will become unused (and need deleting) as this NIC is deleted.
	securityACLs := shared.SplitNTrimSpace(d.config["security.acls"], ",", -1, true)
	if len(securityACLs) > 0 {
		client, err := openvswitch.NewOVN(d.state.GlobalConfig.NetworkOVNNorthboundConnection(), d.state.GlobalConfig.NetworkOVNSSL)
		if err != nil {
			return fmt.Errorf("Failed getting OVN client: %w", err)
		}

		err = acl.OVNPortGroupDeleteIfUnused(context.TODO(), d.state, d.logger, client, d.network.Project(), d.inst, d.name)
		if err != nil {
			return fmt.Errorf("Failed removing unused OVN port groups: %w", err)
		}
	}

	// Last remove the actual port.
	nicSetupOpts := &network.OVNInstanceNICSetupOpts{
		InstanceUUID: d.inst.LocalConfig()["volatile.uuid"],
		DeviceName:   d.name,
		DeviceConfig: d.config,
		DNSName:      d.inst.Name(),
	}

	err := d.network.InstanceDevicePortRemove(nicSetupOpts)
	if err != nil {
		return fmt.Errorf("Failed removing instance device port: %w", err)
	}

	return nil
}

// State gets the state of an OVN NIC by querying the OVN Northbound logical switch port record.
func (d *nicOVN) State() (*api.InstanceStateNetwork, error) {
	// Populate device config with volatile fields (hwaddr and host_name) if needed.
	networkVethFillFromVolatile(d.config, d.volatileGet())

	addresses := []api.InstanceStateNetworkAddress{}
	netConfig := d.network.Config()

	// Extract subnet sizes from bridge addresses.
	_, v4subnet, _ := net.ParseCIDR(netConfig["ipv4.address"])
	_, v6subnet, _ := net.ParseCIDR(netConfig["ipv6.address"])

	var v4mask string
	if v4subnet != nil {
		mask, _ := v4subnet.Mask.Size()
		v4mask = strconv.Itoa(mask)
	}

	var v6mask string
	if v6subnet != nil {
		mask, _ := v6subnet.Mask.Size()
		v6mask = strconv.Itoa(mask)
	}

	// OVN only supports dynamic IP allocation if neither IPv4 or IPv6 are statically set.
	if d.config["ipv4.address"] == "" && d.config["ipv6.address"] == "" {
		instanceUUID := d.inst.LocalConfig()["volatile.uuid"]
		devIPs, err := d.network.InstanceDevicePortIPs(instanceUUID, d.name)
		if err == nil {
			for _, devIP := range devIPs {
				family := "inet"
				netmask := v4mask

				if devIP.To4() == nil {
					family = "inet6"
					netmask = v6mask
				}

				addresses = append(addresses, api.InstanceStateNetworkAddress{
					Family:  family,
					Address: devIP.String(),
					Netmask: netmask,
					Scope:   shared.IPScopeGlobal,
				})
			}
		} else {
			d.logger.Warn("Failed getting OVN port device IPs", logger.Ctx{"err": err})
		}
	} else {
		if d.config["ipv4.address"] != "" {
			// Static DHCPv4 allocation present, that is likely to be the NIC's IPv4. So assume that.
			addresses = append(addresses, api.InstanceStateNetworkAddress{
				Family:  "inet",
				Address: d.config["ipv4.address"],
				Netmask: v4mask,
				Scope:   shared.IPScopeGlobal,
			})
		}

		if d.config["ipv6.address"] != "" {
			// Static DHCPv6 allocation present, that is likely to be the NIC's IPv6. So assume that.
			addresses = append(addresses, api.InstanceStateNetworkAddress{
				Family:  "inet6",
				Address: d.config["ipv6.address"],
				Netmask: v6mask,
				Scope:   shared.IPScopeGlobal,
			})
		} else if shared.IsFalseOrEmpty(netConfig["ipv6.dhcp.stateful"]) && d.config["hwaddr"] != "" && v6subnet != nil {
			// If no static DHCPv6 allocation and stateful DHCPv6 is disabled, and IPv6 is enabled on
			// the bridge, the NIC is likely to use its MAC and SLAAC to configure its address.
			hwAddr, err := net.ParseMAC(d.config["hwaddr"])
			if err == nil {
				ip, err := eui64.ParseMAC(v6subnet.IP, hwAddr)
				if err == nil {
					addresses = append(addresses, api.InstanceStateNetworkAddress{
						Family:  "inet6",
						Address: ip.String(),
						Netmask: v6mask,
						Scope:   shared.IPScopeGlobal,
					})
				}
			}
		}
	}

	// Get MTU of host interface that connects to OVN integration bridge if exists.
	iface, err := net.InterfaceByName(d.config["host_name"])
	if err != nil {
		d.logger.Warn("Failed getting host interface state for MTU", logger.Ctx{"host_name": d.config["host_name"], "err": err})
	}

	mtu := -1
	if iface != nil {
		mtu = iface.MTU
	}

	// Retrieve the host counters, as we report the values from the instance's point of view,
	// those counters need to be reversed below.
	hostCounters, err := resources.GetNetworkCounters(d.config["host_name"])
	if err != nil {
		return nil, fmt.Errorf("Failed getting network interface counters: %w", err)
	}

	network := api.InstanceStateNetwork{
		Addresses: addresses,
		Counters: api.InstanceStateNetworkCounters{
			BytesReceived:   hostCounters.BytesSent,
			BytesSent:       hostCounters.BytesReceived,
			PacketsReceived: hostCounters.PacketsSent,
			PacketsSent:     hostCounters.PacketsReceived,
		},
		Hwaddr:   d.config["hwaddr"],
		HostName: d.config["host_name"],
		Mtu:      mtu,
		State:    "up",
		Type:     "broadcast",
	}

	return &network, nil
}

// Register sets up anything needed on LXD startup.
func (d *nicOVN) Register() error {
	uplinkNet, err := d.uplinkNetwork(d.network)
	if err != nil {
		return err
	}

	err = bgpAddPrefix(&d.deviceCommon, d.network, bgp.OwnerNetworkOVN(uplinkNet.ID(), d.network.ID()), d.config)
	if err != nil {
		return err
	}

	return nil
}

func (d *nicOVN) setupHostNIC(hostName string, ovnPortName openvswitch.OVNSwitchPort) (revert.Hook, error) {
	revert := revert.New()
	defer revert.Fail()

	// Disable IPv6 on host-side veth interface (prevents host-side interface getting link-local address and
	// accepting router advertisements) as not needed because the host-side interface is connected to a bridge.
	err := util.SysctlSet(fmt.Sprintf("net/ipv6/conf/%s/disable_ipv6", hostName), "1")
	if err != nil && !os.IsNotExist(err) {
		return nil, err
	}

	// Attempt to disable IPv4 forwarding.
	err = util.SysctlSet(fmt.Sprintf("net/ipv4/conf/%s/forwarding", hostName), "0")
	if err != nil {
		return nil, err
	}

	// Attach host side veth interface to bridge.
	integrationBridge := d.state.GlobalConfig.NetworkOVNIntegrationBridge()

	ovs := openvswitch.NewOVS()
	err = ovs.BridgePortAdd(integrationBridge, hostName, true)
	if err != nil {
		return nil, err
	}

	revert.Add(func() { _ = ovs.BridgePortDelete(integrationBridge, hostName) })

	// Link OVS port to OVN logical port.
	err = ovs.InterfaceAssociateOVNSwitchPort(hostName, ovnPortName)
	if err != nil {
		return nil, err
	}

	// Make sure the port is up.
	link := &ip.Link{Name: hostName}
	err = link.SetUp()
	if err != nil {
		return nil, fmt.Errorf("Failed bringing up the host interface %s: %w", hostName, err)
	}

	cleanup := revert.Clone().Fail
	revert.Success()
	return cleanup, err
}
