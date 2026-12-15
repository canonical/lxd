package validate_test

import (
	"fmt"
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

func Test_IsNvidiaConfigValue(t *testing.T) {
	tests := []struct {
		value     string
		expectErr bool
	}{
		{"", false},
		{"all", false},
		{"compute,utility", false},
		{"cuda>=11.0", false},
		{"brand=tesla,driver>=450", false},
		{"all\n", true},
		{"all\r", true},
		{"all\r\n", true},
		{"foo\nlxc.something = bad", true},
		{"foo\rbar", true},
		{"foo\nbar", true},
	}

	for _, test := range tests {
		err := validate.IsNvidiaConfigValue(test.value)
		if (err != nil) != test.expectErr {
			t.Errorf("IsNvidiaConfigValue(%q) = %v, expected error: %v", test.value, err, test.expectErr)
		}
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
