package shared

import (
	"net/http"
	"net/url"
	"testing"
)

func TestProxyFromConfigNoProxy(t *testing.T) {
	const httpsProxy = "http://proxy.example:3128"

	tests := []struct {
		name       string
		noProxy    string
		rawURL     string
		wantBypass bool
	}{
		// IPv4 address and CIDR.
		{name: "IPv4 address", noProxy: "10.1.2.3", rawURL: "https://10.1.2.3:8443/", wantBypass: true},
		{name: "IPv4 CIDR", noProxy: "10.0.0.0/8", rawURL: "https://10.1.2.3:8443/", wantBypass: true},
		{name: "IPv4 CIDR no match", noProxy: "10.0.0.0/8", rawURL: "https://11.1.2.3:8443/", wantBypass: false},

		// IPv6 address and CIDR. NO_PROXY has no brackets around a bare
		// address, matching curl and net/http's httpproxy.
		{name: "IPv6 address", noProxy: "2001:db8:0:400::7", rawURL: "https://[2001:db8:0:400::7]:8443/", wantBypass: true},
		{name: "IPv6 address uppercase", noProxy: "2001:DB8:0:400::7", rawURL: "https://[2001:db8:0:400::7]:8443/", wantBypass: true},
		{name: "IPv6 address bracketed", noProxy: "[2001:db8:0:400::7]", rawURL: "https://[2001:db8:0:400::7]:8443/", wantBypass: true},
		{name: "IPv6 address with port", noProxy: "[2001:db8::1]:443", rawURL: "https://[2001:db8::1]/", wantBypass: true},
		{name: "IPv6 CIDR /64", noProxy: "2001:db8:0:400::/64", rawURL: "https://[2001:db8:0:400::7]:8443/", wantBypass: true},
		{name: "IPv6 CIDR /48", noProxy: "2001:db8::/48", rawURL: "https://[2001:db8:0:400::7]:8443/", wantBypass: true},
		{name: "IPv6 CIDR no match", noProxy: "2001:db8::/32", rawURL: "https://[2001:db9::1]:8443/", wantBypass: false},

		// Host names.
		{name: "exact host", noProxy: "example.com", rawURL: "https://example.com/", wantBypass: true},
		{name: "parent domain", noProxy: "example.com", rawURL: "https://api.example.com/", wantBypass: true},
		{name: "leading dot", noProxy: ".example.com", rawURL: "https://api.example.com/", wantBypass: true},
		{name: "leading dot exact", noProxy: ".example.com", rawURL: "https://example.com/", wantBypass: true},
		{name: "host with port", noProxy: "example.com:8443", rawURL: "https://example.com:8443/", wantBypass: true},
		{name: "different host", noProxy: "example.com", rawURL: "https://notexample.com/", wantBypass: false},

		// Special entries.
		{name: "wildcard", noProxy: "*", rawURL: "https://example.com/", wantBypass: true},
		{name: "empty entry ignored", noProxy: " , 10.0.0.0/8", rawURL: "https://10.1.2.3/", wantBypass: true},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			req := &http.Request{URL: mustParseURL(t, tt.rawURL)}
			proxy, err := ProxyFromConfig(httpsProxy, "", tt.noProxy)(req)
			if err != nil {
				t.Fatalf("ProxyFromConfig() error = %v", err)
			}

			if got := proxy == nil; got != tt.wantBypass {
				t.Fatalf("ProxyFromConfig() bypass = %v, want %v (proxy = %v)", got, tt.wantBypass, proxy)
			}

			if !tt.wantBypass && proxy != nil && proxy.String() != httpsProxy {
				t.Fatalf("ProxyFromConfig() proxy = %q, want %q", proxy.String(), httpsProxy)
			}
		})
	}
}

func TestProxyFromConfigNoProxyDefaults(t *testing.T) {
	t.Run("localhost", func(t *testing.T) {
		req := &http.Request{URL: mustParseURL(t, "https://localhost/")}
		proxy, err := ProxyFromConfig("http://proxy.example:3128", "", "")(req)
		if err != nil {
			t.Fatalf("ProxyFromConfig() error = %v", err)
		}

		if proxy != nil {
			t.Fatalf("expected localhost to bypass the proxy, got %v", proxy)
		}
	})

	t.Run("IPv4 loopback", func(t *testing.T) {
		req := &http.Request{URL: mustParseURL(t, "https://127.0.0.1/")}
		proxy, err := ProxyFromConfig("http://proxy.example:3128", "", "")(req)
		if err != nil {
			t.Fatalf("ProxyFromConfig() error = %v", err)
		}

		if proxy != nil {
			t.Fatalf("expected loopback to bypass the proxy, got %v", proxy)
		}
	})

	t.Run("IPv6 loopback", func(t *testing.T) {
		req := &http.Request{URL: mustParseURL(t, "https://[::1]/")}
		proxy, err := ProxyFromConfig("http://proxy.example:3128", "", "")(req)
		if err != nil {
			t.Fatalf("ProxyFromConfig() error = %v", err)
		}

		if proxy != nil {
			t.Fatalf("expected loopback to bypass the proxy, got %v", proxy)
		}
	})
}

func mustParseURL(t *testing.T, raw string) *url.URL {
	t.Helper()

	u, err := url.Parse(raw)
	if err != nil {
		t.Fatalf("failed to parse URL %q: %v", raw, err)
	}

	if u.Host == "" {
		t.Fatalf("URL %q has no host", raw)
	}

	return u
}
