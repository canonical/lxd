package validate

import (
	"bytes"
	"errors"
	"fmt"
	"math"
	"net"
	"net/url"
	"os/exec"
	"path"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"

	"github.com/google/uuid"
	"github.com/kballard/go-shellquote"
	"github.com/robfig/cron/v3"
	"go.yaml.in/yaml/v2"

	"github.com/canonical/lxd/shared"
	"github.com/canonical/lxd/shared/osarch"
	"github.com/canonical/lxd/shared/units"
	"github.com/canonical/lxd/shared/version"
)

// Required returns function that runs one or more validators, all must pass without error.
func Required(validators ...func(value string) error) func(value string) error {
	return func(value string) error {
		for _, validator := range validators {
			err := validator(value)
			if err != nil {
				return err
			}
		}

		return nil
	}
}

// Optional wraps Required() function to make it return nil if value is empty string.
func Optional(validators ...func(value string) error) func(value string) error {
	return func(value string) error {
		if value == "" {
			return nil
		}

		return Required(validators...)(value)
	}
}

// IsInt64 validates whether the string can be converted to an int64.
func IsInt64(value string) error {
	_, err := strconv.ParseInt(value, 10, 64)
	if err != nil {
		return fmt.Errorf("Invalid value for an integer %q", value)
	}

	return nil
}

// IsUint8 validates whether the string can be converted to an uint8.
func IsUint8(value string) error {
	_, err := strconv.ParseUint(value, 10, 8)
	if err != nil {
		return fmt.Errorf("Invalid value for an integer %q. Must be between 0 and 255", value)
	}

	return nil
}

// IsUint16 validates whether the string can be converted to an uint16.
func IsUint16(value string) error {
	_, err := strconv.ParseUint(value, 10, 16)
	if err != nil {
		return fmt.Errorf("Invalid value for uint16 %q: %w", value, err)
	}

	return nil
}

// IsUint32 validates whether the string can be converted to an uint32.
func IsUint32(value string) error {
	_, err := strconv.ParseUint(value, 10, 32)
	if err != nil {
		return fmt.Errorf("Invalid value for uint32 %q: %w", value, err)
	}

	return nil
}

// IsUint64 validates whether the string can be converted to an uint64.
func IsUint64(value string) error {
	_, err := strconv.ParseUint(value, 10, 64)
	if err != nil {
		return fmt.Errorf("Invalid value for uint64 %q: %w", value, err)
	}

	return nil
}

// ParseUint32Range parses a uint32 range in the form "number" or "start-end".
// Returns the start number and the size of the range.
func ParseUint32Range(value string) (start uint32, rangeSize uint32, err error) {
	startStr, endStr, found := strings.Cut(value, "-")

	startNum, err := strconv.ParseUint(startStr, 10, 32)
	if err != nil {
		return 0, 0, fmt.Errorf("Invalid number %q", value)
	}

	rangeSize = 1

	if found {
		endNum, err := strconv.ParseUint(endStr, 10, 32)
		if err != nil {
			return 0, 0, fmt.Errorf("Invalid end number %q", value)
		}

		if startNum >= endNum {
			return 0, 0, fmt.Errorf("Start number %d must be lower than end number %d", startNum, endNum)
		}

		// The inclusive range size (endNum - startNum + 1) overflows uint32 when the difference equals math.MaxUint32.
		if endNum-startNum == math.MaxUint32 {
			return 0, 0, fmt.Errorf("Range %q overflows uint32", value)
		}

		rangeSize += uint32(endNum) - uint32(startNum)
	}

	start = uint32(startNum)

	return start, rangeSize, nil
}

// IsUint32Range validates whether the string is a uint32 range in the form "number" or "start-end".
func IsUint32Range(value string) error {
	_, _, err := ParseUint32Range(value)
	return err
}

// IsInRange checks whether an integer is within a specific range.
func IsInRange(minVal int64, maxVal int64) func(value string) error {
	return func(value string) error {
		valueInt, err := strconv.ParseInt(value, 10, 64)
		if err != nil {
			return fmt.Errorf("Invalid value for an integer %q", value)
		}

		if valueInt < minVal || valueInt > maxVal {
			return fmt.Errorf("Value is not within valid range. Must be between %d and %d", minVal, maxVal)
		}

		return nil
	}
}

// IsPriority validates priority number.
func IsPriority(value string) error {
	valueInt, err := strconv.Atoi(value)
	if err != nil {
		return fmt.Errorf("Invalid value for an integer %q", value)
	}

	if valueInt < 0 || valueInt > 10 {
		return fmt.Errorf("Invalid value for a limit %q. Must be between 0 and 10", value)
	}

	return nil
}

// IsBool validates if string can be understood as a bool.
func IsBool(value string) error {
	if !slices.Contains([]string{"true", "false", "yes", "no", "1", "0", "on", "off"}, strings.ToLower(value)) {
		return fmt.Errorf("Invalid value for a boolean %q", value)
	}

	return nil
}

// IsOneOf checks whether the string is present in the supplied slice of strings.
func IsOneOf(valid ...string) func(value string) error {
	return func(value string) error {
		if !slices.Contains(valid, value) {
			return fmt.Errorf("Invalid value %q (not one of %s)", value, valid)
		}

		return nil
	}
}

// IsAny accepts all strings as valid.
func IsAny(value string) error {
	return nil
}

// IsListOf returns a validator for a comma separated list of values.
func IsListOf(validator func(value string) error) func(value string) error {
	return func(value string) error {
		for v := range strings.SplitSeq(value, ",") {
			v = strings.TrimSpace(v)

			err := validator(v)
			if err != nil {
				return fmt.Errorf("Item %q: %w", v, err)
			}
		}

		return nil
	}
}

// IsNotEmpty requires a non-empty string.
func IsNotEmpty(value string) error {
	if value == "" {
		return errors.New("Required value")
	}

	return nil
}

// IsSize checks if string is valid size according to units.ParseByteSizeString.
func IsSize(value string) error {
	_, err := units.ParseByteSizeString(value)
	if err != nil {
		return err
	}

	return nil
}

// IsDeviceID validates string is four lowercase hex characters suitable as Vendor or Device ID.
func IsDeviceID(value string) error {
	match, _ := regexp.MatchString(`^[0-9a-f]{4}$`, value)
	if !match {
		return errors.New("Invalid value, must be four lower case hex characters")
	}

	return nil
}

// IsInterfaceName validates a real network interface name.
func IsInterfaceName(value string) error {
	// Validate the length.
	if len(value) < 2 {
		return errors.New("Network interface is too short (minimum 2 characters)")
	}

	if len(value) > 15 {
		return errors.New("Network interface is too long (maximum 15 characters)")
	}

	// Reject known bad names that might cause problem when dealing with paths.
	if strings.Contains(value, "..") {
		return errors.New("Network interface name must not contain '..'")
	}

	// Validate the character set.
	match, _ := regexp.MatchString(`^[-_a-zA-Z0-9.]+$`, value)
	if !match {
		return errors.New("Network interface contains invalid characters")
	}

	return nil
}

// IsNetworkMAC validates an Ethernet MAC address. e.g. "00:00:5e:00:53:01".
func IsNetworkMAC(value string) error {
	_, err := net.ParseMAC(value)

	// Check is valid Ethernet MAC length and delimiter.
	if err != nil || len(value) != 17 || strings.ContainsAny(value, "-.") {
		return errors.New("Invalid MAC address, must be 6 bytes of hex separated by colons")
	}

	return nil
}

// IsNetworkHardwareAddress validates a hardware address (Ethernet, EUI-64 or InfiniBand) as accepted by net.ParseMAC.
func IsNetworkHardwareAddress(value string) error {
	_, err := net.ParseMAC(value)
	if err != nil {
		return fmt.Errorf("Invalid hardware address %q", value)
	}

	return nil
}

// IsNetworkAddress validates an IP (v4 or v6) address string.
func IsNetworkAddress(value string) error {
	ip := net.ParseIP(value)
	if ip == nil {
		return fmt.Errorf("Not an IP address %q", value)
	}

	return nil
}

// IsNetwork validates an IP network CIDR string.
func IsNetwork(value string) error {
	ip, subnet, err := net.ParseCIDR(value)
	if err != nil {
		return err
	}

	if ip.String() != subnet.IP.String() {
		return fmt.Errorf("Not an IP network address %q", value)
	}

	return nil
}

// IsNetworkAddressCIDR validates an IP address string in CIDR format.
func IsNetworkAddressCIDR(value string) error {
	_, _, err := net.ParseCIDR(value)
	if err != nil {
		return err
	}

	return nil
}

// IsNetworkRange validates an IP range in the format "start-end".
func IsNetworkRange(value string) error {
	start, end, found := strings.Cut(value, "-")
	if !found {
		return errors.New("IP range must contain start and end IP addresses")
	}

	startIP := net.ParseIP(start)
	if startIP == nil {
		return fmt.Errorf("Start not an IP address %q", start)
	}

	endIP := net.ParseIP(end)
	if endIP == nil {
		return fmt.Errorf("End not an IP address %q", end)
	}

	if (startIP.To4() != nil) != (endIP.To4() != nil) {
		return errors.New("Start and end IP addresses are not in same family")
	}

	if bytes.Compare(startIP, endIP) > 0 {
		return errors.New("Start IP address must be before or equal to end IP address")
	}

	return nil
}

// IsNetworkV4 validates an IPv4 CIDR string.
func IsNetworkV4(value string) error {
	ip, subnet, err := net.ParseCIDR(value)
	if err != nil {
		return err
	}

	if ip.To4() == nil {
		return fmt.Errorf("Not an IPv4 network %q", value)
	}

	if ip.String() != subnet.IP.String() {
		return fmt.Errorf("Not an IPv4 network address %q", value)
	}

	return nil
}

// IsNetworkAddressV4 validates an IPv4 address string.
func IsNetworkAddressV4(value string) error {
	ip := net.ParseIP(value)
	if ip == nil || ip.To4() == nil {
		return fmt.Errorf("Not an IPv4 address %q", value)
	}

	return nil
}

// IsNetworkAddressCIDRV4 validates an IPv4 address string in CIDR format.
func IsNetworkAddressCIDRV4(value string) error {
	ip, subnet, err := net.ParseCIDR(value)
	if err != nil {
		return err
	}

	if ip.To4() == nil {
		return fmt.Errorf("Not an IPv4 address %q", value)
	}

	if ip.String() == subnet.IP.String() {
		return fmt.Errorf("Not a usable IPv4 address %q", value)
	}

	return nil
}

// IsNetworkRangeV4 validates an IPv4 range in the format "start-end".
func IsNetworkRangeV4(value string) error {
	start, end, found := strings.Cut(value, "-")
	if !found {
		return errors.New("IP range must contain start and end IP addresses")
	}

	err := IsNetworkAddressV4(start)
	if err != nil {
		return err
	}

	err = IsNetworkAddressV4(end)
	if err != nil {
		return err
	}

	return IsNetworkRange(value)
}

// IsNetworkV6 validates an IPv6 CIDR string.
func IsNetworkV6(value string) error {
	ip, subnet, err := net.ParseCIDR(value)
	if err != nil {
		return err
	}

	if ip == nil || ip.To4() != nil {
		return fmt.Errorf("Not an IPv6 network %q", value)
	}

	if ip.String() != subnet.IP.String() {
		return fmt.Errorf("Not an IPv6 network address %q", value)
	}

	return nil
}

// IsNetworkAddressV6 validates an IPv6 address string.
func IsNetworkAddressV6(value string) error {
	ip := net.ParseIP(value)
	if ip == nil || ip.To4() != nil {
		return fmt.Errorf("Not an IPv6 address %q", value)
	}

	return nil
}

// IsNetworkAddressCIDRV6 validates an IPv6 address string in CIDR format.
func IsNetworkAddressCIDRV6(value string) error {
	ip, subnet, err := net.ParseCIDR(value)
	if err != nil {
		return err
	}

	if ip.To4() != nil {
		return fmt.Errorf("Not an IPv6 address %q", value)
	}

	if ip.String() == subnet.IP.String() {
		return fmt.Errorf("Not a usable IPv6 address %q", value)
	}

	return nil
}

// IsNetworkRangeV6 validates an IPv6 range in the format "start-end".
func IsNetworkRangeV6(value string) error {
	start, end, found := strings.Cut(value, "-")
	if !found {
		return errors.New("IP range must contain start and end IP addresses")
	}

	err := IsNetworkAddressV6(start)
	if err != nil {
		return err
	}

	err = IsNetworkAddressV6(end)
	if err != nil {
		return err
	}

	return IsNetworkRange(value)
}

// IsNetworkVLAN validates a VLAN ID.
func IsNetworkVLAN(value string) error {
	vlanID, err := strconv.Atoi(value)
	if err != nil {
		return fmt.Errorf("Invalid VLAN ID %q", value)
	}

	if vlanID < 0 || vlanID > 4094 {
		return fmt.Errorf("Out of VLAN ID range (0-4094) %q", value)
	}

	return nil
}

// IsNetworkMTU validates MTU number >= 68 and <= 16384.
// Anything below 68 and the kernel doesn't allow IPv4, anything below 1280 and the kernel doesn't allow IPv6.
// So require an IPv4-compatible MTU as the low value and cap at the max ethernet jumbo frame size.
func IsNetworkMTU(value string) error {
	mtu, err := strconv.ParseUint(value, 10, 32)
	if err != nil {
		return fmt.Errorf("Invalid MTU %q", value)
	}

	if mtu < 68 || mtu > 16384 {
		return fmt.Errorf("Out of MTU range (68-16384) %q", value)
	}

	return nil
}

// IsNetworkPort validates an IP port number >= 0 and <= 65535.
func IsNetworkPort(value string) error {
	_, err := strconv.ParseUint(value, 10, 16)
	if err != nil {
		return fmt.Errorf("Invalid port number %q", value)
	}

	return nil
}

// IsNetworkPortRange validates an IP port range in the format "port" or "start-end".
func IsNetworkPortRange(value string) error {
	startPortStr, endPortStr, found := strings.Cut(value, "-")

	startPort, err := strconv.ParseUint(startPortStr, 10, 16)
	if err != nil {
		return fmt.Errorf("Invalid start port number %q", value)
	}

	if found {
		endPort, err := strconv.ParseUint(endPortStr, 10, 16)
		if err != nil {
			return fmt.Errorf("Invalid end port number %q", value)
		}

		if startPort >= endPort {
			return fmt.Errorf("Start port %d must be lower than end port %d", startPort, endPort)
		}
	}

	return nil
}

// IsURLSegmentSafe validates whether value can be used in a URL segment.
func IsURLSegmentSafe(value string) error {
	for _, char := range []string{"/", "?", "&", "+"} {
		if strings.Contains(value, char) {
			return fmt.Errorf("Cannot contain %q", char)
		}
	}

	return nil
}

// IsUUID validates whether a value is a UUID.
func IsUUID(value string) error {
	_, err := uuid.Parse(value)
	if err != nil {
		return errors.New("Invalid UUID")
	}

	return nil
}

// IsPCIAddress validates whether a value is a PCI address.
func IsPCIAddress(value string) error {
	match, _ := regexp.MatchString(`^(?:[0-9a-fA-F]{4}:)?[0-9a-fA-F]{2}:[0-9a-fA-F]{2}\.[0-9a-fA-F]$`, value)
	if !match {
		return errors.New("Invalid PCI address")
	}

	return nil
}

// validCompressionCommands is a list of compression command names supported by LXD.
var validCompressionCommands = []string{
	"bzip2",
	"gzip",
	"lzma",
	"pigz",
	"pzstd",
	"squashfs",
	"xz",
	"zstd",
}

// validCompressionArguments lists the arguments accepted after each compression command name.
// Only a compression level and `--rsyncable` are accepted because neither can name a file.
// A command without an entry takes no arguments.
var validCompressionArguments = map[string]*regexp.Regexp{
	"bzip2": regexp.MustCompile(`^-[1-9]$`),
	"gzip":  regexp.MustCompile(`^(-[1-9]|--rsyncable)$`),
	"lzma":  regexp.MustCompile(`^-[0-9]$`),
	"pigz":  regexp.MustCompile(`^(-[1-9]|--rsyncable)$`),
	"pzstd": regexp.MustCompile(`^-(1[0-9]|[1-9])$`),
	"xz":    regexp.MustCompile(`^-[0-9]$`),
	"zstd":  regexp.MustCompile(`^(-(1[0-9]|[1-9])|--rsyncable)$`),
}

// IsCompressionAlgorithm validates whether a value is a valid compression algorithm and is available on the system.
func IsCompressionAlgorithm(value string) error {
	if value == "none" {
		return nil
	}

	// Parse the command.
	fields, err := shellquote.Split(value)
	if err != nil {
		return err
	}

	if len(fields) == 0 {
		return errors.New("No compression algorithm specified")
	}

	// Trim arguments and just look at the command name.
	cmd := fields[0]

	if !slices.Contains(validCompressionCommands, cmd) {
		return fmt.Errorf("Invalid compression algorithm %q", cmd)
	}

	// Any other argument could change where the command reads or writes.
	validArgument := validCompressionArguments[cmd]
	for _, arg := range fields[1:] {
		if validArgument == nil || !validArgument.MatchString(arg) {
			return fmt.Errorf("Invalid compression argument %q", arg)
		}
	}

	// Going to look up tar2sqfs executable binary
	if cmd == "squashfs" {
		cmd = "tar2sqfs"
	}

	_, err = exec.LookPath(cmd)
	return err
}

// IsArchitecture validates whether the value is a valid LXD architecture name.
func IsArchitecture(value string) error {
	return IsOneOf(osarch.SupportedArchitectures()...)(value)
}

// IsCron checks that it's a valid cron pattern or alias.
func IsCron(aliases []string) func(value string) error {
	return func(value string) error {
		isValid := func(value string) error {
			// Accept valid aliases.
			if slices.Contains(aliases, value) {
				return nil
			}

			if len(strings.Split(value, " ")) != 5 {
				return errors.New("Schedule must be of the form: <minute> <hour> <day-of-month> <month> <day-of-week>")
			}

			_, err := cron.ParseStandard(value)
			if err != nil {
				return fmt.Errorf("Error parsing schedule: %w", err)
			}

			return nil
		}

		// Can be comma+space separated (just commas are valid cron pattern).
		value = strings.ToLower(value)
		triggers := strings.SplitSeq(value, ", ")
		for trigger := range triggers {
			err := isValid(trigger)
			if err != nil {
				return err
			}
		}

		return nil
	}
}

// IsListenAddress returns a validator for a listen address.
func IsListenAddress(allowDNS bool, allowWildcard bool, requirePort bool) func(value string) error {
	return func(value string) error {
		// Validate address format and port.
		host, port, err := net.SplitHostPort(value)
		if err != nil {
			if requirePort {
				return errors.New("A port is required as part of the address")
			}

			host = value
		} else if port != "" {
			// An address with no port, or with a trailing colon, uses the default
			// port for the listener, so only a port that is given has to be
			// usable. This accepts a number, or a service name known for either
			// protocol since the listeners LXD starts are a mix of TCP and TCP
			// with UDP, and rejects a port outside the valid range or an unknown
			// service name, which would otherwise only fail later, when the
			// listener is bound.
			err := isListenPort(port)
			if err != nil {
				return fmt.Errorf("Invalid port %q in address %q: %w", port, value, err)
			}
		}

		// Validate wildcard.
		if slices.Contains([]string{"", "::", "[::]", "0.0.0.0"}, host) {
			if !allowWildcard {
				return errors.New("Wildcard addresses are not allowed")
			}

			return nil
		}

		// Validate DNS.
		ip := net.ParseIP(strings.Trim(host, "[]"))
		if ip != nil {
			return nil
		}

		if !allowDNS {
			return errors.New("DNS names not allowed in address")
		}

		_, err = net.LookupHost(host)
		if err != nil {
			return fmt.Errorf("Could not resolve %q", host)
		}

		return nil
	}
}

// isListenPort returns an error if port cannot be used to bind a listener. A
// port is accepted if it is a number within range, or a service name known for
// either TCP or UDP, as the listeners LXD starts are a mix of the two and a name
// that only one protocol knows would still bind on the listener that uses it.
func isListenPort(port string) error {
	_, tcpErr := net.LookupPort("tcp", port)
	if tcpErr == nil {
		return nil
	}

	_, udpErr := net.LookupPort("udp", port)
	if udpErr == nil {
		return nil
	}

	return fmt.Errorf("TCP lookup: %w; UDP lookup: %w", tcpErr, udpErr)
}

// IsX509Certificate checks if the value is a valid x509 PEM Certificate.
func IsX509Certificate(value string) error {
	_, err := shared.ParseCert([]byte(value))

	return err
}

// IsAbsFilePath checks if value is an absolute file path.
func IsAbsFilePath(value string) error {
	if !filepath.IsAbs(value) {
		return errors.New("Must be absolute file path")
	}

	return nil
}

// IsNoParentPathComponent checks that value has no ".." path component.
func IsNoParentPathComponent(value string) error {
	if slices.Contains(strings.Split(value, "/"), "..") {
		return errors.New(`Must not contain ".." path components`)
	}

	return nil
}

// IsInstanceDevicePath checks that value is valid for use as a device path inside an instance.
// It must not contain ".." path components and must not go through a /proc process directory
// (such as "/proc/1/root" or "/proc/self/cwd"), as the path is resolved against the host while the
// instance is being set up.
func IsInstanceDevicePath(value string) error {
	err := IsNoParentPathComponent(value)
	if err != nil {
		return err
	}

	parts := strings.Split(strings.TrimPrefix(path.Clean("/"+value), "/"), "/")
	if len(parts) < 2 || parts[0] != "proc" {
		return nil
	}

	_, err = strconv.ParseUint(parts[1], 10, 32)
	if err == nil || parts[1] == "self" || parts[1] == "thread-self" {
		return errors.New("Must not go through a /proc process directory")
	}

	return nil
}

// IsDeviceMountPath checks that value is valid for use as a disk device mount path.
// An empty value is allowed, as block and ISO volumes have no path. A non-empty value must be
// absolute and must not contain quotes or control characters, which otherwise break out of quoted
// values in server-generated host pathnames and the generated QEMU configuration file.
// It must not contain ".." path components or go through a /proc process directory, as the path is
// resolved on the host.
func IsDeviceMountPath(value string) error {
	if value == "" {
		return nil
	}

	for _, r := range value {
		if r == '"' || r == 0x7f || r < 0x20 {
			return errors.New("Must not contain quotes or control characters")
		}
	}

	if !path.IsAbs(value) {
		return errors.New("Must be an absolute path")
	}

	return IsInstanceDevicePath(value)
}

// ParseNetworkVLANRange parses a VLAN range in the form "number" or "start-end".
// Returns the start number and the number of items in the range.
func ParseNetworkVLANRange(vlan string) (vlanRangeStart int, rangeSize int, err error) {
	err = IsNetworkVLAN(vlan)
	if err == nil {
		vlanRangeStart, err := strconv.Atoi(vlan)
		if err != nil {
			return -1, -1, err
		}

		return vlanRangeStart, 1, nil
	}

	startStr, endStr, found := strings.Cut(vlan, "-")
	if !found {
		return -1, -1, fmt.Errorf("Invalid VLAN range input: %s", vlan)
	}

	if IsNetworkVLAN(startStr) != nil || IsNetworkVLAN(endStr) != nil {
		return -1, -1, fmt.Errorf("Invalid VLAN range boundary. start:%s, end:%s", startStr, endStr)
	}

	vlanRangeStart, err = strconv.Atoi(startStr)
	if err != nil {
		return -1, -1, err
	}

	vlanRangeEnd, err := strconv.Atoi(endStr)
	if err != nil {
		return -1, -1, err
	}

	if vlanRangeStart > vlanRangeEnd {
		return -1, -1, fmt.Errorf("Invalid VLAN range boundary. start:%d is higher than end:%d", vlanRangeStart, vlanRangeEnd)
	}

	rangeSize = vlanRangeEnd - vlanRangeStart + 1

	return vlanRangeStart, rangeSize, nil
}

// IsHostname checks the string is valid DNS hostname.
func IsHostname(name string) error {
	// Validate length
	if len(name) < 1 || len(name) > 63 {
		return errors.New("Name must be 1-63 characters long")
	}

	// Validate first character
	if strings.HasPrefix(name, "-") {
		return errors.New(`Name must not start with "-" character`)
	}

	// Validate last character
	if strings.HasSuffix(name, "-") {
		return errors.New(`Name must not end with "-" character`)
	}

	_, err := strconv.ParseUint(name, 10, 64)
	if err == nil {
		return errors.New("Name cannot be a number")
	}

	match, err := regexp.MatchString(`^[\-a-zA-Z0-9]+$`, name)
	if err != nil {
		return err
	}

	if !match {
		return errors.New("Name can only contain alphanumeric and hyphen characters")
	}

	return nil
}

// IsDomainName checks that value is a valid domain name by validating each label with [IsHostname].
func IsDomainName(value string) error {
	for label := range strings.SplitSeq(value, ".") {
		err := IsHostname(label)
		if err != nil {
			return fmt.Errorf("Invalid domain name %q: %w", value, err)
		}
	}

	return nil
}

// IsDeviceName checks name is 1-63 characters long, doesn't start with a full stop and contains only alphanumeric,
// forward slash, hyphen, colon, underscore and full stop characters.
func IsDeviceName(name string) error {
	if len(name) < 1 || len(name) > 63 {
		return errors.New("Name must be 1-63 characters long")
	}

	if name[0] == '.' {
		return errors.New(`Name must not start with "." character`)
	}

	match, err := regexp.MatchString(`^[\/\.\-:_a-zA-Z0-9]+$`, name)
	if err != nil {
		return err
	}

	if !match {
		return errors.New("Name can only contain alphanumeric, forward slash, hyphen, colon, underscore and full stop characters")
	}

	return nil
}

// parseRequestURL parses value as an HTTP/HTTPS request URL and returns the parsed URL.
func parseRequestURL(value string) (*url.URL, error) {
	if value == "" {
		return nil, errors.New("Empty URL")
	}

	u, err := url.ParseRequestURI(value)
	if err != nil {
		return nil, fmt.Errorf("Invalid URL: %w", err)
	}

	return u, nil
}

// IsRequestURL checks value is a valid HTTP/HTTPS request URL.
func IsRequestURL(value string) error {
	_, err := parseRequestURL(value)
	return err
}

// IsHTTPSURL checks value is a valid HTTPS URL.
func IsHTTPSURL(value string) error {
	u, err := parseRequestURL(value)
	if err != nil {
		return err
	}

	if u.Scheme != "https" {
		return errors.New("URL scheme must be HTTPS")
	}

	return nil
}

// IsCloudInitUserData checks value is valid cloud-init user data.
func IsCloudInitUserData(value string) error {
	content, found := strings.CutPrefix(value, "#cloud-config\n")
	if found {
		return IsYAML(content)
	}

	// Since there are various other user-data formats besides cloud-config, consider those valid.
	return nil
}

// IsUserSSHKey checks value is a valid SSH public key for cloud-init.ssh-keys.
// This should take the format {user}:{key}, and neither part can be empty.
func IsUserSSHKey(value string) error {
	// A "none" value can be used to avoid inheriting an SSH key from a profile.
	if value == "none" {
		return nil
	}

	user, key, _ := strings.Cut(value, ":")

	if key == "" {
		return errors.New("Key part must not be empty")
	}

	if user == "" {
		return errors.New("User part must not be empty")
	}

	return nil
}

// IsYAML checks value is valid YAML.
func IsYAML(value string) error {
	out := struct{}{}

	err := yaml.Unmarshal([]byte(value), &out)
	if err != nil {
		return err
	}

	return nil
}

// MaxCPUSetValue is the upper bound (exclusive) for CPU IDs and CPU counts in a CPU set.
// It matches the largest NR_CPUS supported by the Linux kernel.
const MaxCPUSetValue = 8192

// IsValidCPUSet checks value is a valid CPU set.
func IsValidCPUSet(value string) error {
	// Validate the CPU set syntax.
	match, _ := regexp.MatchString(`^(?:[0-9]+(?:[,-][0-9]+)?)(?:,[0-9]+(?:[,-][0-9]+)*)?$`, value)
	if !match {
		return errors.New("Invalid CPU limit syntax")
	}

	cpus := make(map[int]int)
	chunks := strings.SplitSeq(value, ",")

	for chunk := range chunks {
		lowStr, highStr, found := strings.Cut(chunk, "-")
		if found {
			// Range
			low, err := strconv.Atoi(lowStr)
			if err != nil {
				return fmt.Errorf("Invalid cpuset value: %s", value)
			}

			high, err := strconv.Atoi(highStr)
			if err != nil {
				return fmt.Errorf("Invalid cpuset value: %s", value)
			}

			// Reject reversed ranges as they would result in an empty CPU set.
			if low > high {
				return fmt.Errorf("Invalid cpuset range: %s", chunk)
			}

			// Bound the range to avoid unbounded loops and allocations.
			if high >= MaxCPUSetValue {
				return fmt.Errorf("CPU value too large in %q (must be lower than %d)", chunk, MaxCPUSetValue)
			}

			for i := low; i <= high; i++ {
				cpus[i]++
			}
		} else {
			// Simple entry
			nr, err := strconv.Atoi(chunk)
			if err != nil {
				return fmt.Errorf("Invalid cpuset value: %s", value)
			}

			if nr >= MaxCPUSetValue {
				return fmt.Errorf("CPU value too large in %q (must be lower than %d)", chunk, MaxCPUSetValue)
			}

			cpus[nr]++
		}
	}

	for i := range cpus {
		// The CPU was specified more than once, e.g. 1-3,3.
		if cpus[i] > 1 {
			return errors.New("Cannot define CPU multiple times")
		}
	}

	return nil
}

// IsMultipleOfUnit checks if value is in multiples of unit.
func IsMultipleOfUnit(unit string) func(value string) error {
	return func(value string) error {
		bytes, err := units.ParseByteSizeString(value)
		if err != nil {
			return fmt.Errorf("Invalid value: %s", value)
		}

		unitBytes, err := units.ParseByteSizeString(unit)
		if err != nil {
			return fmt.Errorf("Invalid unit value: %s", unit)
		}

		if bytes%unitBytes != 0 {
			return fmt.Errorf("Value not in multiples of %s: %s", unit, value)
		}

		return nil
	}
}

// IsStaticCPUPinning validates a static CPU pinning strategy.
func IsStaticCPUPinning(value string) error {
	if strings.ContainsAny(value, ",-") {
		return nil
	}

	return fmt.Errorf("Invalid static CPU pinning strategy: %s", value)
}

// IsClusterGroupName validates a cluster group name.
func IsClusterGroupName(name string) error {
	if name == "" {
		return errors.New("No name provided")
	}

	if name == "*" {
		return errors.New("Reserved cluster group name")
	}

	if name == "." || name == ".." {
		return fmt.Errorf("Invalid cluster group name %q", name)
	}

	if strings.Contains(name, "\\") {
		return errors.New("Cluster group names may not contain back slashes")
	}

	if strings.Contains(name, "/") {
		return errors.New("Cluster group names may not contain slashes")
	}

	if strings.Contains(name, " ") {
		return errors.New("Cluster group names may not contain spaces")
	}

	if strings.Contains(name, "_") {
		return errors.New("Cluster group names may not contain underscores")
	}

	if strings.ContainsAny(name, `'"`) {
		return errors.New("Cluster group names may not contain quotes")
	}

	// Validate ASCII-only.
	err := IsEntityName(name)
	if err != nil {
		return err
	}

	return nil
}

// IsEntityName validates that a name contains only ASCII characters.
// This is important for entity names that are used in system-level operations like cgroups,
// which don't support Unicode characters.
func IsEntityName(name string) error {
	for _, r := range name {
		if r > 127 {
			return fmt.Errorf("Name contains non-ASCII character %q", r)
		}
	}

	return nil
}

// IsDottedVersion validates that a string is a valid dotted version.
func IsDottedVersion(dottedVersion string) error {
	_, err := version.NewDottedVersion(dottedVersion)
	return err
}

// IsLowercaseHex returns an error if the given hash contains any characters that are not lowercase hexadecimal.
func IsLowercaseHex(hash string) error {
	isNotHex := func(r rune) bool {
		return (r < '0' || r > '9') && (r < 'a' || r > 'f')
	}

	if strings.ContainsFunc(hash, isNotHex) {
		return errors.New("Hash must contain only lowercase hexadecimal characters")
	}

	return nil
}

// ValidateSHA256Hex validates that value is a 64-character lowercase hexadecimal SHA-256 digest.
func ValidateSHA256Hex(value string) error {
	if len(value) != 64 {
		return errors.New("SHA-256 digest must contain 64 characters")
	}

	return IsLowercaseHex(value)
}
