package main

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestForkDNSLeaseLookup(t *testing.T) {
	leaseFile := filepath.Join(t.TempDir(), "dnsmasq.leases")
	leases := "duid 00:01:00:01:2f:a2:9c:11:10:66:6a:00:00:01\n"
	leases += "1794747409 1 fd42::2 c1 00:02" + strings.Repeat(":00", 24998) + "\n"
	leases += "1794747409 10:66:6a:00:00:02 10.0.0.2 c2 01:10:66:6a:00:00:02\n"
	require.NoError(t, os.WriteFile(leaseFile, []byte(leases), 0o644))

	h := &dnsHandler{domain: "lxd", leaseFile: leaseFile}

	tests := []struct {
		name   string
		lookup func() (string, error)
		want   string
	}{
		{
			name:   "Address by DNS name after a line longer than the bufio.Scanner limit",
			lookup: func() (string, error) { return h.getLeaseHostByDNSName("c2.lxd.") },
			want:   "10.0.0.2",
		},
		{
			name:   "Hostname by reverse name after a line longer than the bufio.Scanner limit",
			lookup: func() (string, error) { return h.getLeaseHostByReverseIPName("2.0.0.10.in-addr.arpa.") },
			want:   "c2",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got, err := tt.lookup()
			require.NoError(t, err)
			assert.Equal(t, tt.want, got)
		})
	}
}
