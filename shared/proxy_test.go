package shared

import (
	"net/http"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// TestProxyFromConfigIgnoreHosts checks which requests bypass the proxy for a given list of hosts to ignore.
func TestProxyFromConfigIgnoreHosts(t *testing.T) {
	const proxy = "http://proxy.example:3128"

	const urlIPv4 = "https://10.1.2.3:8443/"
	const urlIPv6 = "https://[2001:db8:0:400::7]:8443/"
	const urlName = "https://images.example.com/"

	tests := []struct {
		name        string
		ignoreHosts string
		url         string
		direct      bool
	}{
		// IPv4.
		{name: "IPv4 address", ignoreHosts: "10.1.2.3", url: urlIPv4, direct: true},
		{name: "IPv4 address with port", ignoreHosts: "10.1.2.3:8443", url: urlIPv4, direct: true},
		{name: "IPv4 subnet", ignoreHosts: "10.0.0.0/8", url: urlIPv4, direct: true},
		{name: "Other IPv4 address", ignoreHosts: "10.1.2.4", url: urlIPv4, direct: false},
		{name: "Other IPv4 subnet", ignoreHosts: "192.0.2.0/24", url: urlIPv4, direct: false},

		// IPv6.
		{name: "IPv6 address in brackets", ignoreHosts: "[2001:db8:0:400::7]", url: urlIPv6, direct: true},
		{name: "IPv6 address in brackets with port", ignoreHosts: "[2001:db8:0:400::7]:8443", url: urlIPv6, direct: true},
		{name: "IPv6 address", ignoreHosts: "2001:db8:0:400::7", url: urlIPv6, direct: true},
		{name: "IPv6 address, request without port", ignoreHosts: "2001:db8:0:400::7", url: "https://[2001:db8:0:400::7]/", direct: true},
		{name: "IPv6 address in another notation", ignoreHosts: "2001:DB8:0:400:0:0:0:7", url: urlIPv6, direct: true},
		{name: "IPv6 address in brackets in another notation", ignoreHosts: "[2001:DB8:0:400:0:0:0:7]", url: urlIPv6, direct: true},
		{name: "IPv6 subnet", ignoreHosts: "2001:db8:0:400::/64", url: urlIPv6, direct: true},
		{name: "Shorter IPv6 subnet", ignoreHosts: "2001:db8::/32", url: urlIPv6, direct: true},
		{name: "Other IPv6 address", ignoreHosts: "2001:db8:0:400::8", url: urlIPv6, direct: false},
		{name: "Other IPv6 address ending in the port", ignoreHosts: "2001:db8:0:400::7:8443", url: urlIPv6, direct: false},
		{name: "Other IPv6 subnet", ignoreHosts: "2001:db8:0:500::/64", url: urlIPv6, direct: false},
		{name: "IPv4 subnet, IPv6 request", ignoreHosts: "0.0.0.0/0", url: urlIPv6, direct: false},
		{name: "IPv6 subnet, IPv4 request", ignoreHosts: "::/0", url: urlIPv4, direct: false},

		// Names.
		{name: "Name", ignoreHosts: "images.example.com", url: urlName, direct: true},
		{name: "Name with port", ignoreHosts: "images.example.com:443", url: urlName, direct: true},
		{name: "Name in upper case", ignoreHosts: "IMAGES.EXAMPLE.COM", url: urlName, direct: true},
		{name: "Parent domain", ignoreHosts: "example.com", url: urlName, direct: true},
		{name: "Parent domain with leading dot", ignoreHosts: ".example.com", url: urlName, direct: true},
		{name: "Domain with leading dot, request for the domain", ignoreHosts: ".example.com", url: "https://example.com/", direct: true},
		{name: "Other domain", ignoreHosts: "example.org", url: urlName, direct: false},
		{name: "Suffix that is not a parent domain", ignoreHosts: "ample.com", url: urlName, direct: false},

		// Lists.
		{name: "IPv6 subnet in a list", ignoreHosts: "example.org, 10.0.0.0/8 ,2001:db8::/32,,localhost", url: urlIPv6, direct: true},
		{name: "IPv6 address in a list", ignoreHosts: "example.org,2001:db8:0:400::7,10.0.0.0/8", url: urlIPv6, direct: true},
		{name: "List without a match", ignoreHosts: "example.org,10.0.0.0/8,2001:db8:0:500::/64", url: urlIPv6, direct: false},
		{name: "Wildcard", ignoreHosts: "*", url: urlIPv6, direct: true},

		// Never proxied.
		{name: "localhost", ignoreHosts: "example.org", url: "https://localhost:8443/", direct: true},
		{name: "IPv4 loopback", ignoreHosts: "example.org", url: "https://127.0.0.1:8443/", direct: true},
		{name: "IPv6 loopback", ignoreHosts: "example.org", url: "https://[::1]:8443/", direct: true},

		// Entries that match nothing.
		{name: "Port only", ignoreHosts: ":8443", url: urlIPv4, direct: false},
		{name: "Colon only", ignoreHosts: "example.org,:", url: urlName, direct: false},
		{name: "IPv6 subnet with port", ignoreHosts: "2001:db8:0:400::/64:8443", url: urlIPv6, direct: false},
		{name: "IPv6 address with one bracket", ignoreHosts: "2001:db8:0:400::7]", url: urlIPv6, direct: false},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			req, err := http.NewRequest(http.MethodGet, tt.url, nil)
			require.NoError(t, err)

			proxyURL, err := ProxyFromConfig(proxy, proxy, tt.ignoreHosts)(req)
			require.NoError(t, err)

			if tt.direct {
				assert.Nil(t, proxyURL, "Expected the request to bypass the proxy.")
			} else {
				require.NotNil(t, proxyURL, "Expected the request to be sent to the proxy.")
				assert.Equal(t, proxy, proxyURL.String())
			}
		})
	}
}
