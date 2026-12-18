package zone

import (
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
)

func TestValidateZoneFileName(t *testing.T) {
	tests := []struct {
		name        string
		expectError bool
	}{
		{name: "lxd.example.net"},
		{name: "lxd.example.net/withslash"},
		{name: "2.0.192.in-addr.arpa"},
		{name: "_sip._tcp.lxd.example.net"},
		{name: "*.lxd.example.net"},
		{name: "a b.example.net", expectError: true},
		{name: "a\nb.example.net", expectError: true},
		{name: "a;b.example.net", expectError: true},
		{name: "a(b.example.net", expectError: true},
		{name: `a"b.example.net`, expectError: true},
		{name: `a\.example.net`, expectError: true},
		{name: "a..example.net", expectError: true},
		{name: ".example.net", expectError: true},
		{name: "example.net.", expectError: true},
		{name: strings.Repeat("a", 64) + ".example.net", expectError: true},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			err := validateZoneFileName(tc.name)
			if tc.expectError {
				assert.Error(t, err)
			} else {
				assert.NoError(t, err)
			}
		})
	}
}
