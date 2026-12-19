package validate_test

import (
	"fmt"
	"net"
	"strings"
	"testing"

	"github.com/canonical/lxd/shared/validate"
)

func ExampleIsNetworkMAC() {
	tests := []string{
		"00:00:5e:00:53:01",
		"02:00:5e:10:00:00:00:01", // too long
		"00-00-5e-00-53-01",       // invalid delimiter
		"0000.5e00.5301",          // invalid delimiter
		"invalid",
		"",
	}

	for _, v := range tests {
		err := validate.IsNetworkMAC(v)
		fmt.Printf("%s, %t\n", v, err == nil)
	}

	// Output: 00:00:5e:00:53:01, true
	// 02:00:5e:10:00:00:00:01, false
	// 00-00-5e-00-53-01, false
	// 0000.5e00.5301, false
	// invalid, false
	// , false
}

func ExampleIsPCIAddress() {
	tests := []string{
		"0000:12:ab.0", // valid
		"0010:12:ab.0", // valid
		"0000:12:CD.0", // valid
		"12:ab.0",      // valid
		"12:CD.0",      // valid
		"0000:12:gh.0", // invalid hex
		"0000:12:GH.0", // invalid hex
		"12:gh.0",      // invalid hex
		"12:GH.0",      // invalid hex
		"000:12:CD.0",  // wrong prefix
		"12.ab.0",      // invalid format
		"",
	}

	for _, v := range tests {
		err := validate.IsPCIAddress(v)
		fmt.Printf("%s, %t\n", v, err == nil)
	}

	// Output: 0000:12:ab.0, true
	// 0010:12:ab.0, true
	// 0000:12:CD.0, true
	// 12:ab.0, true
	// 12:CD.0, true
	// 0000:12:gh.0, false
	// 0000:12:GH.0, false
	// 12:gh.0, false
	// 12:GH.0, false
	// 000:12:CD.0, false
	// 12.ab.0, false
	// , false
}

func ExampleOptional() {
	tests := []string{
		"",
		"foo",
		"true",
	}

	for _, v := range tests {
		f := validate.Optional()
		fmt.Printf("%v ", f(v))

		f = validate.Optional(validate.IsBool)
		fmt.Printf("%v\n", f(v))
	}

	// Output: <nil> <nil>
	// <nil> Invalid value for a boolean "foo"
	// <nil> <nil>
}

func ExampleRequired() {
	tests := []string{
		"",
		"foo",
		"true",
	}

	for _, v := range tests {
		f := validate.Required()
		fmt.Printf("%v ", f(v))

		f = validate.Required(validate.IsBool)
		fmt.Printf("%v\n", f(v))
	}

	// Output: <nil> Invalid value for a boolean ""
	// <nil> Invalid value for a boolean "foo"
	// <nil> <nil>
}

func ExampleIsValidCPUSet() {
	tests := []string{
		"1",             // valid
		"1,2,3",         // valid
		"1-3",           // valid
		"1-3,4-6",       // valid
		"1-3,4",         // valid
		"abc",           // invalid syntax
		"1-",            // invalid syntax
		"1,",            // invalid syntax
		"-1",            // invalid syntax
		",1",            // invalid syntax
		"1,2,3,3",       // invalid: Duplicate CPU
		"1-2,2",         // invalid: Duplicate CPU
		"1-2,2-3",       // invalid: Duplicate CPU
		"3-1",           // invalid: Reversed range
		"8191",          // valid
		"8192",          // invalid: Too large
		"0-8192",        // invalid: Too large
		"0-99999999999", // invalid: Too large
	}

	for _, t := range tests {
		err := validate.IsValidCPUSet(t)
		fmt.Printf("%v\n", err)
	}

	// Output: <nil>
	// <nil>
	// <nil>
	// <nil>
	// <nil>
	// Invalid CPU limit syntax
	// Invalid CPU limit syntax
	// Invalid CPU limit syntax
	// Invalid CPU limit syntax
	// Invalid CPU limit syntax
	// Cannot define CPU multiple times
	// Cannot define CPU multiple times
	// Cannot define CPU multiple times
	// Invalid cpuset range: 3-1
	// <nil>
	// CPU value too large in "8192" (must be lower than 8192)
	// CPU value too large in "0-8192" (must be lower than 8192)
	// CPU value too large in "0-99999999999" (must be lower than 8192)
}

func Test_IsInt64(t *testing.T) {
	tests := []struct {
		value    string
		expected bool
	}{
		{"123", true},
		{"-123", true},
		{"0", true},
		{"123abc", false},
		{"abc123", false},
		{"", false},
	}

	for _, test := range tests {
		err := validate.IsInt64(test.value)
		if (err == nil) != test.expected {
			t.Errorf("IsInt64(%q) = %v, want %v", test.value, err == nil, test.expected)
		}
	}
}

func Test_IsUint8(t *testing.T) {
	tests := []struct {
		value    string
		expected bool
	}{
		{"0", true},
		{"255", true},
		{"256", false},
		{"-1", false},
		{"100.5", false},
		{"abc", false},
	}

	for _, test := range tests {
		err := validate.IsUint8(test.value)
		if (err == nil) != test.expected {
			t.Errorf("IsUint8(%q) = %v, want %v", test.value, err == nil, test.expected)
		}
	}
}

func Test_IsUint16(t *testing.T) {
	tests := []struct {
		value    string
		expected bool
	}{
		{"0", true},
		{"65535", true},
		{"65536", false},
		{"-1", false},
		{"100.5", false},
		{"abc", false},
	}

	for _, test := range tests {
		err := validate.IsUint16(test.value)
		if (err == nil) != test.expected {
			t.Errorf("IsUint16(%q) = %v, want %v", test.value, err == nil, test.expected)
		}
	}
}

func Test_IsUint32(t *testing.T) {
	tests := []struct {
		value    string
		expected bool
	}{
		{"0", true},
		{"4294967295", true},
		{"4294967296", false},
		{"-1", false},
		{"100.5", false},
		{"abc", false},
	}

	for _, test := range tests {
		err := validate.IsUint32(test.value)
		if (err == nil) != test.expected {
			t.Errorf("IsUint32(%q) = %v, want %v", test.value, err == nil, test.expected)
		}
	}
}

func Test_ParseUint32Range(t *testing.T) {
	tests := []struct {
		value         string
		expectedStart uint32
		expectedSize  uint32
		err           bool
	}{
		{"1-5", 1, 5, false},
		{"2", 2, 1, false},
		{"0-4294967294", 0, 4294967295, false},
		{"1-4294967295", 1, 4294967295, false},
		{"0-4294967295", 0, 0, true},
		{"", 0, 0, true},
		{" ", 0, 0, true},
		{"1-2-3", 0, 0, true},
		{"2-1", 0, 0, true},
		{"2-a", 0, 0, true},
		{"a-2", 0, 0, true},
		{"-1", 0, 0, true},
		{"-1-1", 0, 0, true},
		{"1 -1", 0, 0, true},
		{"abc", 0, 0, true},
	}

	for _, test := range tests {
		start, size, err := validate.ParseUint32Range(test.value)
		if (err != nil) != test.err {
			t.Errorf("ParseUint32Range(%q) error = %v, want error = %v", test.value, err, test.err)
		}

		if start != test.expectedStart {
			t.Errorf("ParseUint32Range(%q) start = %v, want %v", test.value, start, test.expectedStart)
		}

		if size != test.expectedSize {
			t.Errorf("ParseUint32Range(%q) size = %v, want %v", test.value, size, test.expectedSize)
		}
	}
}

func Benchmark_ParseUint32Range(b *testing.B) {
	for b.Loop() {
		_, _, _ = validate.ParseUint32Range("1-5")
		_, _, _ = validate.ParseUint32Range("1")
	}
}

func Test_IsUint32Range(t *testing.T) {
	tests := []struct {
		value    string
		expected bool
	}{
		{"1-5", true},
		{"2", true},
		{"0-10", true},
		{"10-0", false},  // invalid range
		{"a-b", false},   // non-numeric
		{"1-2-3", false}, // invalid format
		{"1-", false},    // incomplete range
		{"-1", false},    // negative number
		{"", false},      // empty string
	}

	for _, test := range tests {
		err := validate.IsUint32Range(test.value)
		if (err == nil) != test.expected {
			t.Errorf("IsUint32Range(%q) = %v, want %v", test.value, err == nil, test.expected)
		}
	}
}

func Test_IsInRange(t *testing.T) {
	// TODO
}

func Test_IsPriority(t *testing.T) {
	tests := []struct {
		value    string
		expected bool
	}{
		{"0", true},
		{"10", true},
		{"-1", false},
		{"1000", false},
		{"abc", false},
	}

	for _, test := range tests {
		err := validate.IsPriority(test.value)
		if (err == nil) != test.expected {
			t.Errorf("IsPriority(%q) = %v, want %v", test.value, err == nil, test.expected)
		}
	}
}

func Benchmark_IsPriority(b *testing.B) {
	for b.Loop() {
		_ = validate.IsPriority("10")
	}
}

func Test_IsBool(t *testing.T) {
	tests := []struct {
		value    string
		expected bool
	}{
		{"true", true},
		{"false", true},
		{"1", true},
		{"0", true},
		{"yes", true},
		{"no", true},
		{"maybe", false},
		{"2", false},
	}

	for _, test := range tests {
		err := validate.IsBool(test.value)
		if (err == nil) != test.expected {
			t.Errorf("IsBool(%q) = %v, want %v", test.value, err == nil, test.expected)
		}
	}
}

func Test_IsOneOf(t *testing.T) {
	// TODO
}

func Test_IsAny(t *testing.T) {
	tests := []string{
		"",
		"foo",
		"bar",
		"baz",
		"qux",
	}

	for _, test := range tests {
		err := validate.IsAny(test)
		if err != nil {
			t.Errorf("IsAny(%q) = %v, want %v", test, err, nil)
		}
	}
}

func Test_IsListOf(t *testing.T) {
	// TODO
}

func Test_IsNotEmpty(t *testing.T) {
	tests := []string{
		"foo",
		"bar",
		"",
		"   ",
	}

	for _, test := range tests {
		err := validate.IsNotEmpty(test)
		if (err == nil) != (test != "") {
			t.Errorf("IsNotEmpty(%q) = %v, want %v", test, err == nil, test != "")
		}
	}
}

func Test_IsSize(t *testing.T) {
	tests := []struct {
		value    string
		expected bool
	}{
		{"1KiB", true},
		{"1024", true},
		{"1MB", true},
		{"1GB", true},
		{"1PiB", true},
		{"-1KiB", false},
		{"abc", false},
		{"1.5KiB", false},
		{"1,5KiB", false},
	}

	for _, test := range tests {
		err := validate.IsSize(test.value)
		if (err == nil) != test.expected {
			t.Errorf("IsSize(%q) = %v, want %v", test.value, err == nil, test.expected)
		}
	}
}

func Test_IsDeviceID(t *testing.T) {
	tests := []struct {
		value    string
		expected bool
	}{
		{"1234", true},
		{"abcd", true},
		{"12ab", true},
		{"cdef", true},
		{"defg", false},
		{"0", false},
		{"1", false},
		{"12", false},
		{"123", false},
		{"-123", false},
		{"abc", false},
		{"123abc", false},
	}

	for _, test := range tests {
		err := validate.IsDeviceID(test.value)
		if (err == nil) != test.expected {
			t.Errorf("IsDeviceID(%q) = %v, want %v", test.value, err == nil, test.expected)
		}
	}
}

func Test_IsInterfaceName(t *testing.T) {
	tests := []struct {
		value    string
		expected bool
	}{
		{"eth0", true},
		{"wlan0", true},
		{"lo", true},
		{"eth0.10", true},
		{"eth-0", true},
		{"..eth0", false},
		{"1234", true},
		{"abcdefghijklmno", true},
		{"abcdefghijklmnop", false},
		{"eth,0", false},
		{"", false},
		{"a", false},
	}

	for _, test := range tests {
		err := validate.IsInterfaceName(test.value)
		if (err == nil) != test.expected {
			t.Errorf("IsInterfaceName(%q) = %v, want %v", test.value, err == nil, test.expected)
		}
	}
}

func Test_IsListenAddress(t *testing.T) {
	tests := []struct {
		name        string
		value       string
		requirePort bool
		expected    bool
	}{
		// An address with no port uses the default port for the listener.
		{"bare IPv4", "127.0.0.1", false, true},
		{"bare IPv6", "::1", false, true},
		{"trailing colon", "127.0.0.1:", false, true},
		{"wildcard", "0.0.0.0", false, true},
		{"wildcard with port", ":179", false, true},
		{"wildcard IPv6", "[::]", false, true},
		{"hostname", "localhost", false, true},

		// A port that is given has to be usable.
		{"IPv4 and port", "127.0.0.1:179", false, true},
		{"port zero", "127.0.0.1:0", false, true},
		{"highest port", "127.0.0.1:65535", false, true},
		{"service name", "127.0.0.1:https", false, true},
		{"bracketed IPv6 and port", "[::1]:179", false, true},
		{"hostname and port", "localhost:179", false, true},

		// A port that cannot be used is rejected rather than failing later when
		// the listener is bound.
		{"port not numeric", "127.0.0.1:notaport", false, false},
		{"port too high", "127.0.0.1:65536", false, false},
		{"port negative", "127.0.0.1:-1", false, false},
		{"wildcard with unusable port", ":notaport", false, false},

		// A port is required when asked for.
		{"port required but absent", "127.0.0.1", true, false},
		{"port required and present", "127.0.0.1:179", true, true},
	}

	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			err := validate.IsListenAddress(true, true, test.requirePort)(test.value)
			if (err == nil) != test.expected {
				t.Errorf("IsListenAddress(%q) = %v, want %v", test.value, err, test.expected)
			}
		})
	}
}

func Test_IsListenAddressPortErrorReason(t *testing.T) {
	tests := []struct {
		address   string
		tcpReason string
		udpReason string
	}{
		{
			address:   "127.0.0.1:65536",
			tcpReason: "address 65536: invalid port",
			udpReason: "address 65536: invalid port",
		},
		{
			address:   "127.0.0.1:notaport",
			tcpReason: "lookup tcp/notaport: unknown port",
			udpReason: "lookup udp/notaport: unknown port",
		},
	}

	for _, test := range tests {
		t.Run(test.address, func(t *testing.T) {
			err := validate.IsListenAddress(true, true, false)(test.address)
			if err == nil {
				t.Fatal("Expected an error")
			}

			message := err.Error()
			if !strings.Contains(message, test.address) {
				t.Errorf("Error %q does not identify the address", err)
			}

			if !strings.Contains(message, test.tcpReason) {
				t.Errorf("Error %q does not include the TCP lookup reason %q", err, test.tcpReason)
			}

			if !strings.Contains(message, test.udpReason) {
				t.Errorf("Error %q does not include the UDP lookup reason %q", err, test.udpReason)
			}
		})
	}
}

// Test_IsListenAddressUDPOnlyServiceName verifies that a service name known only
// to UDP is accepted. The listeners LXD starts are a mix of TCP and TCP with
// UDP, so accepting only names known to TCP would reject an address that would
// still bind.
//
// Which names a host knows only to UDP comes from its service database, and
// differs between systems, so the test looks for one among common names and
// skips on a host that knows all of them for TCP too.
func Test_IsListenAddressUDPOnlyServiceName(t *testing.T) {
	name := ""
	for _, candidate := range []string{"tftp", "ntp", "bootps", "who"} {
		_, tcpErr := net.LookupPort("tcp", candidate)
		_, udpErr := net.LookupPort("udp", candidate)
		if tcpErr != nil && udpErr == nil {
			name = candidate
			break
		}
	}

	if name == "" {
		t.Skip("no UDP-only service name found in this system's service database")
	}

	address := "127.0.0.1:" + name

	err := validate.IsListenAddress(true, true, false)(address)
	if err != nil {
		t.Errorf("IsListenAddress(%q) = %v, want nil", address, err)
	}
}

func Test_IsNetworkAddressCIDR(t *testing.T) {
	tests := []struct {
		value    string
		expected bool
	}{
		{
			value:    "192.0.2.1/24",
			expected: true,
		},
		{
			value:    "2001:db8::1/64",
			expected: true,
		},
		{
			value:    "192.0.2.1",
			expected: false,
		},
		{
			value:    "2001:db8::1",
			expected: false,
		},
	}

	for _, test := range tests {
		err := validate.IsNetworkAddressCIDR(test.value)
		if (err == nil) != test.expected {
			t.Errorf("IsNetworkAddressCIDR(%q) = %v, want %v", test.value, err == nil, test.expected)
		}
	}
}

func Test_IsNetworkRange(t *testing.T) {
	tests := []struct {
		value    string
		expected bool
	}{
		{
			value:    "192.0.2.1",
			expected: false,
		},
		{
			value:    "::1-::ffff",
			expected: true,
		},
		{
			value:    "192.0.2.1-192.0.2.2",
			expected: true,
		},
		{
			value:    "192.0.2.2-192.0.2.1",
			expected: false,
		},
		{
			value:    "192.0.2.1-2001:db8::1",
			expected: false,
		},
		{
			value:    "192.0.2.1/24",
			expected: false,
		},
		{
			value:    "start-192.0.2.2",
			expected: false,
		},
		{
			value:    "192.0.2.1-end",
			expected: false,
		},
	}

	for _, test := range tests {
		err := validate.IsNetworkRange(test.value)
		if (err == nil) != test.expected {
			t.Errorf("IsNetworkRange(%q) = %v, want %v", test.value, err == nil, test.expected)
		}
	}
}

func Test_IsNetworkV4(t *testing.T) {
	tests := []struct {
		value    string
		expected bool
	}{
		{
			value:    "192.0.2.1",
			expected: false,
		},
		{
			value:    "192.0.2.1/24",
			expected: false,
		},
		{
			value:    "192.0.2.0/24",
			expected: true,
		},
		{
			value:    "2001:db8::1",
			expected: false,
		},
		{
			value:    "2001:db8::/64",
			expected: false,
		},
	}

	for _, test := range tests {
		err := validate.IsNetworkV4(test.value)
		if (err == nil) != test.expected {
			t.Errorf("IsNetworkV4(%q) = %v, want %v", test.value, err == nil, test.expected)
		}
	}
}

func Test_IsNetworkV6(t *testing.T) {
	tests := []struct {
		value    string
		expected bool
	}{
		{
			value:    "192.0.2.1",
			expected: false,
		},
		{
			value:    "192.0.2.1/24",
			expected: false,
		},
		{
			value:    "192.0.2.0/24",
			expected: false,
		},
		{
			value:    "2001:db8::1",
			expected: false,
		},
		{
			value:    "2001:db8::1/64",
			expected: false,
		},
		{
			value:    "2001:db8::/64",
			expected: true,
		},
	}

	for _, test := range tests {
		err := validate.IsNetworkV6(test.value)
		if (err == nil) != test.expected {
			t.Errorf("IsNetworkV6(%q) = %v, want %v", test.value, err == nil, test.expected)
		}
	}
}

func Test_IsNetworkRangeV4(t *testing.T) {
	tests := []struct {
		value    string
		expected bool
	}{
		{
			value:    "192.0.2.1-192.0.2.2",
			expected: true,
		},
		{
			value:    "192.0.2.2-192.0.2.1",
			expected: false,
		},
		{
			value:    "2001:db8::1-2001:db8::2",
			expected: false,
		},
		{
			value:    "192.0.2.1",
			expected: false,
		},
	}

	for _, test := range tests {
		err := validate.IsNetworkRangeV4(test.value)
		if (err == nil) != test.expected {
			t.Errorf("IsNetworkRangeV4(%q) = %v, want %v", test.value, err == nil, test.expected)
		}
	}
}

func Test_IsNetworkRangeV6(t *testing.T) {
	tests := []struct {
		value    string
		expected bool
	}{
		{
			value:    "2001:db8::1-2001:db8::2",
			expected: true,
		},
		{
			value:    "2001:db8::2-2001:db8::1",
			expected: false,
		},
		{
			value:    "192.0.2.1-192.0.2.2",
			expected: false,
		},
		{
			value:    "2001:db8::1",
			expected: false,
		},
	}

	for _, test := range tests {
		err := validate.IsNetworkRangeV6(test.value)
		if (err == nil) != test.expected {
			t.Errorf("IsNetworkRangeV6(%q) = %v, want %v", test.value, err == nil, test.expected)
		}
	}
}

func Test_IsNetworkMAC(t *testing.T) {
	tests := []struct {
		value    string
		expected bool
	}{
		{"00:00:5e:00:53:01", true},
		{"02:00:5e:10:00:00:00:01", false}, // too long
		{"00-00-5e-00-53-01", false},       // invalid delimiter
		{"0000.5e00.5301", false},          // invalid delimiter
		{"invalid", false},
		{"", false},
	}

	for _, test := range tests {
		err := validate.IsNetworkMAC(test.value)
		if (err == nil) != test.expected {
			t.Errorf("IsNetworkMAC(%q) = %v, want %v", test.value, err == nil, test.expected)
		}
	}
}

func Test_IsNetworkAddress(t *testing.T) {
	tests := []struct {
		value    string
		expected bool
	}{
		{"192.0.2.1", true},
		{"2001:db8::1", true},
		{"192.0.2.0/32", false},
		{"192.0.2.256", false},
		{"2001:db8::1/128", false},
		{"2001:db8::g", false},
	}

	for _, test := range tests {
		err := validate.IsNetworkAddress(test.value)
		if (err == nil) != test.expected {
			t.Errorf("IsNetworkAddress(%q) = %v, want %v", test.value, err == nil, test.expected)
		}
	}
}

func Test_IsNetwork(t *testing.T) {
	tests := []struct {
		value    string
		expected bool
	}{
		{"192.0.2.0/24", true},
		{"192.0.2.0/32", true},
		{"192.0.2.1/32", true},
		{"192.0.2.1/24", false},
		{"192.0.2.0", false},
		{"192.0.2.1", false},
		{"2001:db8::/128", true},
		{"2001:db8::0/128", true},
		{"2001:db8::", false},
		{"2001:db8::0", false},
		{"2001:db8::0/64", true},
		{"2001:db8::1/64", false},
		{"2001:db8::1", false},
	}

	for _, test := range tests {
		err := validate.IsNetwork(test.value)
		if (err == nil) != test.expected {
			t.Errorf("IsNetwork(%q) = %v, want %v", test.value, err == nil, test.expected)
		}
	}
}

func Test_IsNetworkPort(t *testing.T) {
	tests := []struct {
		value    string
		expected bool
	}{
		{"80", true},
		{"0", true},
		{"65535", true},
		{"-1", false},
		{"65536", false},
		{"abc", false},
	}

	for _, test := range tests {
		err := validate.IsNetworkPort(test.value)
		if (err == nil) != test.expected {
			t.Errorf("IsNetworkPort(%q) = %v, want %v", test.value, err == nil, test.expected)
		}
	}
}

func Test_IsNetworkPortRange(t *testing.T) {
	tests := []struct {
		value    string
		expected bool
	}{
		{"80", true},
		{"0", true},
		{"65535", true},
		{"80-90", true},
		{"0-65535", true},
		{"90-80", false},
		{"-1", false},
		{"65536", false},
		{"80-65536", false},
		{"abc", false},
	}

	for _, test := range tests {
		err := validate.IsNetworkPortRange(test.value)
		if (err == nil) != test.expected {
			t.Errorf("IsNetworkPortRange(%q) = %v, want %v", test.value, err == nil, test.expected)
		}
	}
}

func TestIsCloudInitUserData(t *testing.T) {
	tests := []struct {
		name string // description of this test case
		// Named input parameters for target function.
		value   string
		wantErr bool
	}{
		{
			name:    "Valid cloud-init user data with valid content",
			value:   "#cloud-config\nfoo: bar",
			wantErr: false,
		},
		{
			name:    "Valid cloud-init user data without content",
			value:   "#cloud-config\n",
			wantErr: false,
		},
		{
			name:    "Valid cloud-init user data without newline after header",
			value:   "#cloud-config",
			wantErr: false,
		},
		{
			name:    "Non-cloud-init user data",
			value:   "some other user data format",
			wantErr: false,
		},
		{
			name:    "Empty user data",
			value:   "",
			wantErr: false,
		},
		{
			name:    "Invalid YAML after cloud-config header",
			value:   "#cloud-config\nfoo: [bar",
			wantErr: true,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			gotErr := validate.IsCloudInitUserData(tt.value)
			if gotErr != nil {
				if !tt.wantErr {
					t.Errorf("IsCloudInitUserData() failed: %v", gotErr)
				}

				return
			}

			if tt.wantErr {
				t.Fatal("IsCloudInitUserData() succeeded unexpectedly")
			}
		})
	}
}

func Benchmark_IsCloudInitUserData(b *testing.B) {
	tests := []string{
		"#cloud-config\nfoo: bar",
		"#cloud-config",
		"some other user data format",
		"#cloud-config\nfoo: [bar",
	}

	for _, v := range tests {
		b.Run(v, func(b *testing.B) {
			for b.Loop() {
				_ = validate.IsCloudInitUserData(v)
			}
		})
	}
}

func TestIsUserSSHKey(t *testing.T) {
	tests := []struct {
		name string // description of this test case
		// Named input parameters for target function.
		value   string
		wantErr bool
	}{
		{
			name:    "Bare key",
			value:   "ssh-ed25519 AAAAC3NzaC1lZDI1NTE5AAAAIFkaKP6A7cY9vJzCNNeasbzzbG0Caqijse+UOkta9bSX foo",
			wantErr: true,
		},
		{
			name:    "Missing user",
			value:   ":ssh-ed25519 AAAAC3NzaC1lZDI1NTE5AAAAIFkaKP6A7cY9vJzCNNeasbzzbG0Caqijse+UOkta9bSX foo",
			wantErr: true,
		},
		{
			name:    "Valid user and key",
			value:   "foo:ssh-ed25519 AAAAC3NzaC1lZDI1NTE5AAAAIFkaKP6A7cY9vJzCNNeasbzzbG0Caqijse+UOkta9bSX foo",
			wantErr: false,
		},
		{
			name:    "Valid user and key with no comment",
			value:   "foo:ssh-ed25519 AAAAC3NzaC1lZDI1NTE5AAAAIFkaKP6A7cY9vJzCNNeasbzzbG0Caqijse+UOkta9bSX",
			wantErr: false,
		},
		{
			name:    "Missing key",
			value:   "foo:",
			wantErr: true,
		},
		{
			name:    "Key from Launchpad",
			value:   "foo:lp:someuser",
			wantErr: false,
		},
		{
			name:    "Key from GitHub",
			value:   "foo:gh:someuser",
			wantErr: false,
		},
		{
			name:    "Override profile with none",
			value:   "none",
			wantErr: false,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			gotErr := validate.IsUserSSHKey(tt.value)
			if gotErr != nil {
				if !tt.wantErr {
					t.Errorf("IsUserSSHKey() failed: %v", gotErr)
				}

				return
			}

			if tt.wantErr {
				t.Fatal("IsUserSSHKey() succeeded unexpectedly")
			}
		})
	}
}

func TestIsEntityName(t *testing.T) {
	tests := []struct {
		name    string
		value   string
		wantErr bool
	}{
		{
			name:    "Valid ASCII name",
			value:   "test-project",
			wantErr: false,
		},
		{
			name:    "Valid ASCII with numbers",
			value:   "test123",
			wantErr: false,
		},
		{
			name:    "Empty string",
			value:   "",
			wantErr: false,
		},
		{
			name:    "Emoji",
			value:   "🦎-Gecko-Garage",
			wantErr: true,
		},
		{
			name:    "Unicode accent",
			value:   "café",
			wantErr: true,
		},
		{
			name:    "Japanese characters",
			value:   "テスト",
			wantErr: true,
		},
		{
			name:    "Mixed ASCII and Unicode",
			value:   "test-café",
			wantErr: true,
		},
		{
			name:    "Chinese characters",
			value:   "测试",
			wantErr: true,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			gotErr := validate.IsEntityName(tt.value)
			if gotErr != nil {
				if !tt.wantErr {
					t.Errorf("IsEntityName() failed: %v", gotErr)
				}

				return
			}

			if tt.wantErr {
				t.Fatal("IsEntityName() succeeded unexpectedly")
			}
		})
	}
}

func TestIsHTTPSURL(t *testing.T) {
	tests := []struct {
		name    string
		value   string
		wantErr bool
	}{
		{"valid HTTPS URL", "https://example.com/directory", false},
		{"valid HTTPS with port", "https://127.0.0.1:8443/dir", false},
		{"HTTP URL rejected", "http://example.com/directory", true},
		{"empty URL rejected", "", true},
		{"no scheme rejected", "example.com/directory", true},
		{"FTP scheme rejected", "ftp://example.com/file", true},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			err := validate.IsHTTPSURL(tt.value)
			if (err != nil) != tt.wantErr {
				t.Errorf("IsHTTPSURL(%q) error = %v, wantErr %v", tt.value, err, tt.wantErr)
			}
		})
	}
}

func TestIsNetworkMTU(t *testing.T) {
	tests := []struct {
		name    string
		value   string
		wantErr bool
	}{
		{"minimum valid MTU", "68", false},
		{"maximum valid MTU", "16384", false},
		{"typical Ethernet MTU", "1500", false},
		{"jumbo frame MTU", "9000", false},
		{"minimum IPv6 MTU", "1280", false},
		{"below minimum", "67", true},
		{"zero", "0", true},
		{"above maximum", "16385", true},
		{"negative number", "-1", true},
		{"non-numeric", "abc", true},
		{"empty string", "", true},
		{"float value", "1500.5", true},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			err := validate.IsNetworkMTU(tt.value)
			if (err != nil) != tt.wantErr {
				t.Errorf("IsNetworkMTU(%q) error = %v, wantErr %v", tt.value, err, tt.wantErr)
			}
		})
	}
}

func Test_IsDeviceMountPath(t *testing.T) {
	tests := []struct {
		name    string
		value   string
		wantErr bool
	}{
		{"empty path", "", false},
		{"root path", "/", false},
		{"normal absolute path", "/mnt/data", false},
		{"path with spaces", "/mnt/my data", false},
		{"trailing slash accepted", "/mnt/data/", false},
		{"relative path", "data/share", true},
		{"parent component", "/mnt/../etc", true},
		{"trailing parent component", "/mnt/..", true},
		{"dots in name", "/mnt/..data/a..b", false},
		{"newline", "/mnt/x\n[mon]", true},
		{"carriage return", "/mnt/x\rfoo", true},
		{"tab", "/mnt/x\tfoo", true},
		{"null byte", "/mnt/x\x00foo", true},
		{"double quote", `/mnt/x"foo`, true},
		{"delete control character", "/mnt/x\x7ffoo", true},
		{"proc process root", "/proc/1/root/etc", true},
		{"proc self cwd", "/proc/self/cwd/x", true},
		{"proc sys path", "/proc/sys/kernel", false},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			err := validate.IsDeviceMountPath(tt.value)
			if (err != nil) != tt.wantErr {
				t.Errorf("IsDeviceMountPath(%q) error = %v, wantErr %v", tt.value, err, tt.wantErr)
			}
		})
	}
}

func Test_IsNoParentPathComponent(t *testing.T) {
	tests := []struct {
		value   string
		wantErr bool
	}{
		{"", false},
		{"/dev/tpm0", false},
		{"dev/tpm0", false},
		{"/dev/..tpm", false},
		{"..", true},
		{"../etc", true},
		{"/dev/../../etc/x", true},
		{"/dev/..", true},
	}

	for _, tt := range tests {
		t.Run(tt.value, func(t *testing.T) {
			err := validate.IsNoParentPathComponent(tt.value)
			if (err != nil) != tt.wantErr {
				t.Errorf("IsNoParentPathComponent(%q) error = %v, wantErr %v", tt.value, err, tt.wantErr)
			}
		})
	}
}

func Test_IsInstanceDevicePath(t *testing.T) {
	tests := []struct {
		value   string
		wantErr bool
	}{
		{"", false},
		{"/dev/tpm0", false},
		{"dev/tpm0", false},
		{"/proc", false},
		{"/proc/sys/kernel", false},
		{"/proc/1a/x", false},
		{"/procx/1/root", false},
		{"/dev/../etc", true},
		{"/proc/1", true},
		{"/proc/1/root/etc/shadow", true},
		{"proc/1/root/etc", true},
		{"//proc/./1/root", true},
		{"/proc/4294967295/root", true},
		{"/proc/self/root/x", true},
		{"/proc/thread-self/cwd", true},
	}

	for _, tt := range tests {
		t.Run(tt.value, func(t *testing.T) {
			err := validate.IsInstanceDevicePath(tt.value)
			if (err != nil) != tt.wantErr {
				t.Errorf("IsInstanceDevicePath(%q) error = %v, wantErr %v", tt.value, err, tt.wantErr)
			}
		})
	}
}

func Test_IsCompressionAlgorithm(t *testing.T) {
	tests := []struct {
		value    string
		expected string // Expected error. Empty when the value is valid.
	}{
		// Valid values. These need gzip on the host.
		{"none", ""},
		{"gzip", ""},
		{"gzip -1", ""},
		{"gzip -9 --rsyncable", ""},
		{"gzip -1 -9", ""},
		{`gzip "-9"`, ""},

		// Invalid command.
		{"", "No compression algorithm specified"},
		{"   ", "No compression algorithm specified"},
		{"ls", `Invalid compression algorithm "ls"`},
		{"none -1", `Invalid compression algorithm "none"`},
		{"/usr/bin/gzip", `Invalid compression algorithm "/usr/bin/gzip"`},

		// Invalid argument.
		{"gzip --keep", `Invalid compression argument "--keep"`},
		{"gzip -1 --keep", `Invalid compression argument "--keep"`},
		{`gzip "-1 --keep"`, `Invalid compression argument "-1 --keep"`},
		{"gzip -0", `Invalid compression argument "-0"`},
		{"gzip -10", `Invalid compression argument "-10"`},
		{"gzip -1x", `Invalid compression argument "-1x"`},
		{"bzip2 --rsyncable", `Invalid compression argument "--rsyncable"`},
		{"lzma -10", `Invalid compression argument "-10"`},
		{"pigz -11", `Invalid compression argument "-11"`},
		{"pzstd -20", `Invalid compression argument "-20"`},
		{"pzstd --rsyncable", `Invalid compression argument "--rsyncable"`},
		{"xz -19", `Invalid compression argument "-19"`},
		{"xz --rsyncable", `Invalid compression argument "--rsyncable"`},
		{"zstd -0", `Invalid compression argument "-0"`},
		{"zstd -20", `Invalid compression argument "-20"`},
		{"zstd -T0", `Invalid compression argument "-T0"`},
		{"squashfs -9", `Invalid compression argument "-9"`},
	}

	for _, test := range tests {
		got := ""
		err := validate.IsCompressionAlgorithm(test.value)
		if err != nil {
			got = err.Error()
		}

		if got != test.expected {
			t.Errorf("IsCompressionAlgorithm(%q) error = %q, want %q", test.value, got, test.expected)
		}
	}
}

func TestValidateSHA256Hex(t *testing.T) {
	tests := []struct {
		name    string
		value   string
		wantErr bool
	}{
		{"valid", strings.Repeat("a", 64), false},
		{"empty", "", true},
		{"short", strings.Repeat("a", 63), true},
		{"long", strings.Repeat("a", 65), true},
		{"uppercase", strings.Repeat("A", 64), true},
		{"non-hex", strings.Repeat("g", 64), true},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			err := validate.ValidateSHA256Hex(tt.value)
			if (err != nil) != tt.wantErr {
				t.Errorf("ValidateSHA256Hex(%q) error = %v, wantErr %v", tt.value, err, tt.wantErr)
			}
		})
	}
}
