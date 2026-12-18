package dnsmasq

import (
	"bufio"
	"bytes"
	"errors"
	"fmt"
	"io"
	"iter"
	"net"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"github.com/canonical/lxd/lxd/project"
	"github.com/canonical/lxd/lxd/storage/filesystem"
	"github.com/canonical/lxd/lxd/subprocess"
	"github.com/canonical/lxd/shared"
	"github.com/canonical/lxd/shared/validate"
)

const staticAllocationRemovingSuffix = ".removing"

// DHCPAllocation represents an IP allocation from dnsmasq.
type DHCPAllocation struct {
	IP             net.IP
	StaticFileName string
	MAC            net.HardwareAddr
}

// ConfigMutex used to coordinate access to the dnsmasq config files.
var ConfigMutex sync.Mutex

// UpdateStaticEntry writes a single dhcp-host line for a network/instance combination.
// With --dhcp-hostsdir, dnsmasq uses inotify to automatically detect new and changed files,
// so no SIGHUP is required after calling this function.
func UpdateStaticEntry(network string, projectName string, instanceName string, deviceName string, netConfig map[string]string, hwaddr string, ipv4Address string, ipv6Address string) error {
	// Ensure the value cannot inject additional entries or options in the hosts file.
	var err error
	if hwaddr != "" {
		err = validate.IsNetworkMAC(hwaddr)
		if err != nil {
			return fmt.Errorf("Invalid MAC address %q for DHCP static entry: %w", hwaddr, err)
		}
	}

	hwaddr = strings.ToLower(hwaddr)
	line := hwaddr

	// Generate the dhcp-host line
	if ipv4Address != "" {
		line += "," + ipv4Address
	}

	if ipv6Address != "" {
		line += ",[" + ipv6Address + "]"
	}

	if netConfig["dns.mode"] == "" || netConfig["dns.mode"] == "managed" {
		line += "," + project.DNS(projectName, instanceName)
	}

	if line == hwaddr {
		return nil
	}

	deviceStaticFileName := StaticAllocationFileName(projectName, instanceName, deviceName)
	filePath := shared.VarPath("networks", network, "dnsmasq.hosts", deviceStaticFileName)

	// Check if file already has the same content, skip write to avoid unnecessary inotify events.
	existingContent, readErr := os.ReadFile(filePath)
	content := []byte(line + "\n")
	if readErr == nil && bytes.Equal(existingContent, content) {
		return nil
	}

	err = os.WriteFile(filePath, content, 0644)
	if err != nil {
		return err
	}

	return nil
}

// RemoveStaticEntry removes a single dhcp-host line for a network/instance combination.
// The file is moved out of the dnsmasq.hosts directory before deletion to avoid triggering
// inotify events. The caller should send SIGHUP via Kill(network, true) to reload dnsmasq.
func RemoveStaticEntry(network, projectName, instanceName, deviceName string) error {
	deviceStaticFileName := StaticAllocationFileName(projectName, instanceName, deviceName)
	netPath := shared.VarPath("networks", network, "dnsmasq.hosts")
	filePath := filepath.Join(netPath, deviceStaticFileName)

	// Sibling path avoids IN_MOVED_TO in dnsmasq's inotify watch on dnsmasq.hosts/.
	tmpPath := netPath + "." + deviceStaticFileName + staticAllocationRemovingSuffix

	err := os.Rename(filePath, tmpPath)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return nil
		}

		return err
	}

	err = os.Remove(tmpPath)
	if err != nil {
		return err
	}

	return nil
}

// Kill kills dnsmasq for a particular network (or optionally reloads it).
func Kill(name string, reload bool) error {
	pidPath := shared.VarPath("networks", name, "dnsmasq.pid")

	// Import saved subprocess details
	p, err := subprocess.ImportProcess(pidPath)
	if err != nil {
		// If the pid file doesn't exist, there is no process to kill.
		if errors.Is(err, os.ErrNotExist) {
			return nil
		}

		return fmt.Errorf("Could not read pid file: %s", err)
	}

	if reload {
		err = p.Reload()
		if err != nil && err != subprocess.ErrNotRunning {
			return fmt.Errorf("Could not reload dnsmasq: %s", err)
		}

		return nil
	}

	err = p.Stop()
	if err != nil && err != subprocess.ErrNotRunning {
		return fmt.Errorf("Cannot kill dnsmasq: %s", err)
	}

	time.Sleep(100 * time.Millisecond) // Give OS time to release sockets.

	return nil
}

// DHCPStaticAllocationPath returns the path to the DHCP static allocation file.
func DHCPStaticAllocationPath(network string, deviceStaticFileName string) string {
	return shared.VarPath("networks", network, "dnsmasq.hosts", deviceStaticFileName)
}

// DHCPStaticAllocation retrieves the dnsmasq statically allocated MAC and IPs for an instance device static file.
// Returns MAC, IPv4 and IPv6 DHCPAllocation structs respectively.
func DHCPStaticAllocation(network string, deviceStaticFileName string) (mac net.HardwareAddr, IPv4 DHCPAllocation, IPv6 DHCPAllocation, err error) {
	file, err := os.Open(DHCPStaticAllocationPath(network, deviceStaticFileName))
	if err != nil {
		return nil, IPv4, IPv6, err
	}

	defer func() { _ = file.Close() }()

	scanner := bufio.NewScanner(file)
	for scanner.Scan() {
		fields := strings.SplitSeq(scanner.Text(), ",")
		for field := range fields {
			// Check if field is IPv4 or IPv6 address.
			if strings.Count(field, ".") == 3 {
				IP := net.ParseIP(field)
				ip4 := IP.To4()
				if ip4 == nil {
					return nil, IPv4, IPv6, fmt.Errorf("Error parsing IP address %q", field)
				}

				IPv4 = DHCPAllocation{StaticFileName: deviceStaticFileName, IP: ip4, MAC: mac}
			} else if strings.HasPrefix(field, "[") && strings.HasSuffix(field, "]") {
				IP := net.ParseIP(field[1 : len(field)-1])
				if IP == nil {
					return nil, IPv4, IPv6, fmt.Errorf("Error parsing IP address %q", field)
				}

				IPv6 = DHCPAllocation{StaticFileName: deviceStaticFileName, IP: IP, MAC: mac}
			} else if strings.Count(field, ":") == 5 {
				// This field is expected to come first, so that mac variable can be used with
				// populating the DHCPAllocation structs too.
				mac, err = net.ParseMAC(field)
				if err != nil {
					return nil, IPv4, IPv6, fmt.Errorf("Error parsing MAC address %q", field)
				}
			}
		}
	}

	err = scanner.Err()
	if err != nil {
		return nil, IPv4, IPv6, err
	}

	return mac, IPv4, IPv6, nil
}

// leaseLineMax is the maximum size of a line of a dnsmasq leases file.
// It is above the size of a lease line whose client ID has 65535 bytes, the largest a DHCPv6 option holds, written as colon separated hex.
const leaseLineMax = 1024 * 1024

// LeaseLines returns an iterator over the lines of a dnsmasq leases file read from r.
// Lease lines hold the client supplied DUID, so they can exceed the default bufio.Scanner line limit.
// The iteration stops after yielding the first read error, including bufio.ErrTooLong for a line longer than leaseLineMax.
func LeaseLines(r io.Reader) iter.Seq2[string, error] {
	return func(yield func(string, error) bool) {
		scanner := bufio.NewScanner(r)
		scanner.Buffer(nil, leaseLineMax)
		for scanner.Scan() {
			if !yield(scanner.Text(), nil) {
				return
			}
		}

		err := scanner.Err()
		if err != nil {
			yield("", err)
		}
	}
}

// DHCPAllAllocations returns a map of IPs currently allocated (statically and dynamically)
// in dnsmasq for a specific network. The returned map is keyed by a 16 byte array representing
// the net.IP format. The value of each map item is a DHCPAllocation struct containing at least
// whether the allocation was static or dynamic and optionally instance name or MAC address.
// MAC addresses are only included for dynamic IPv4 allocations (where name is not reliable).
// Static allocations are not overridden by dynamic allocations, allowing for instance name to be
// included for static IPv6 allocations. IPv6 addresses that are dynamically assigned cannot be
// reliably linked to instances using either name or MAC because dnsmasq does not record the MAC
// address for these records, and the recorded host name can be set by the instance if the dns.mode
// for the network is set to "dynamic" and so cannot be trusted, so in this case we do not return
// any identifying info.
func DHCPAllAllocations(network string) (map[[4]byte]DHCPAllocation, map[[16]byte]DHCPAllocation, error) {
	networkPath := shared.VarPath("networks", network)

	// First read all statically allocated IPs.
	files, err := os.ReadDir(filepath.Join(networkPath, "dnsmasq.hosts"))
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		return nil, nil, err
	}

	IPv4s := make(map[[4]byte]DHCPAllocation)
	IPv6s := make(map[[16]byte]DHCPAllocation)

	for _, entry := range files {
		_, IPv4, IPv6, err := DHCPStaticAllocation(network, entry.Name())
		if err != nil {
			return nil, nil, err
		}

		if IPv4.IP != nil {
			var IPKey [4]byte
			copy(IPKey[:], IPv4.IP)
			IPv4s[IPKey] = IPv4
		}

		if IPv6.IP != nil {
			var IPKey [16]byte
			copy(IPKey[:], IPv6.IP)
			IPv6s[IPKey] = IPv6
		}
	}

	// Next read all dynamic allocated IPs.
	file, err := os.Open(filepath.Join(networkPath, "dnsmasq.leases"))
	if err != nil {
		return nil, nil, err
	}

	defer func() { _ = file.Close() }()

	for line, err := range LeaseLines(file) {
		if err != nil {
			return nil, nil, err
		}

		fields := strings.Fields(line)
		if len(fields) == 5 {
			IP := net.ParseIP(fields[2])
			if IP == nil {
				return nil, nil, fmt.Errorf("Error parsing IP address: %v", fields[2])
			}

			ip4 := IP.To4()

			// Handle IPv6 addresses.
			if ip4 == nil {
				ip16 := IP.To16()

				var IPKey [16]byte
				copy(IPKey[:], ip16)

				// Don't replace IPs from static config as more reliable.
				if IPv6s[IPKey].StaticFileName != "" {
					continue
				}

				IPv6s[IPKey] = DHCPAllocation{
					IP: ip16,
				}
			} else {
				// MAC only available in IPv4 leases. The guest chooses the hardware address it sends, so a value
				// that is not a MAC leaves it unset rather than failing on every other lease of the network.
				MAC, _ := net.ParseMAC(fields[1])

				var IPKey [4]byte
				copy(IPKey[:], ip4)

				// Don't replace IPs from static config as more reliable.
				if IPv4s[IPKey].StaticFileName != "" {
					continue
				}

				IPv4s[IPKey] = DHCPAllocation{
					MAC: MAC,
					IP:  ip4,
				}
			}
		}
	}

	return IPv4s, IPv6s, nil
}

// StaticAllocationFileName returns the file name to use for a dnsmasq instance device static allocation.
func StaticAllocationFileName(projectName string, instanceName string, deviceName string) string {
	escapedDeviceName := filesystem.PathNameEncode(deviceName)

	return project.InstanceDevice(projectName, instanceName, escapedDeviceName)
}

// CleanupLeftoverRemovingFiles removes any leftover .removing files in the network directory.
// These files can be left behind if LXD is stopped after renaming a file in RemoveStaticEntry
// but before the file is actually deleted.
func CleanupLeftoverRemovingFiles(network string) error {
	netPath := shared.VarPath("networks", network, "dnsmasq.hosts")
	dirPath := filepath.Dir(netPath)
	basePrefix := filepath.Base(netPath) + "."

	entries, err := os.ReadDir(dirPath)
	if err != nil {
		return fmt.Errorf("Failed reading network directory: %w", err)
	}

	for _, entry := range entries {
		if entry.IsDir() {
			continue
		}

		name := entry.Name()
		if strings.HasPrefix(name, basePrefix) && strings.HasSuffix(name, staticAllocationRemovingSuffix) {
			err = os.Remove(filepath.Join(dirPath, name))
			if err != nil && !errors.Is(err, os.ErrNotExist) {
				return fmt.Errorf("Failed removing leftover file %q: %w", name, err)
			}
		}
	}

	return nil
}
