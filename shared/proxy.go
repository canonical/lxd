package shared

import (
	"fmt"
	"net"
	"net/http"
	"net/url"
	"os"
	"strings"
	"sync"
)

var (
	httpProxyEnv = &envOnce{
		names: []string{"HTTP_PROXY", "http_proxy"},
	}

	httpsProxyEnv = &envOnce{
		names: []string{"HTTPS_PROXY", "https_proxy"},
	}

	noProxyEnv = &envOnce{
		names: []string{"NO_PROXY", "no_proxy"},
	}
)

type envOnce struct {
	names []string
	once  sync.Once
	val   string
}

// Get retrieves the value of the first non-empty environment variable.
func (e *envOnce) Get() string {
	e.once.Do(e.init)
	return e.val
}

func (e *envOnce) init() {
	for _, n := range e.names {
		e.val = os.Getenv(n)
		if e.val != "" {
			return
		}
	}
}

// ProxyFromEnvironment minic's golang's ProxyFromEnvironment, except it
// doesn't fall back to http_proxy when https_proxy isn't around, which is
// incorrect behavior. It still respects HTTP_PROXY, HTTPS_PROXY, and NO_PROXY.
func ProxyFromEnvironment(req *http.Request) (*url.URL, error) {
	return ProxyFromConfig("", "", "")(req)
}

// ProxyFromConfig returns the URL with which the request should be
// proxied, based on the provided httpsProxy, httpProxy, and noProxy
// values. If httpsProxy or httpProxy is empty, it will fall back to the
// environment variables HTTPS_PROXY, HTTP_PROXY, and NO_PROXY respectively.
func ProxyFromConfig(httpsProxy string, httpProxy string, noProxy string) func(req *http.Request) (*url.URL, error) {
	return func(req *http.Request) (*url.URL, error) {
		var proxy, port string
		var err error

		switch req.URL.Scheme {
		case "https":
			proxy = httpsProxy
			if proxy == "" {
				proxy = httpsProxyEnv.Get()
			}

			port = ":443"
		case "http":
			proxy = httpProxy
			if proxy == "" {
				proxy = httpProxyEnv.Get()
			}

			port = ":80"
		default:
			return nil, fmt.Errorf("unknown scheme %s", req.URL.Scheme)
		}

		if proxy == "" {
			return nil, nil
		}

		addr := req.URL.Host
		if !hasPort(addr) {
			addr = addr + port
		}

		use, err := useProxy(addr, noProxy)
		if err != nil {
			return nil, err
		}

		if !use {
			return nil, nil
		}

		proxyURL, err := url.Parse(proxy)
		if err != nil || (!strings.HasPrefix(proxyURL.Scheme, "http") && proxyURL.Scheme != "socks5") {
			// proxy was bogus. Try prepending "http://" to it and
			// see if that parses correctly. If not, we fall
			// through and complain about the original one.
			proxyURL, err := url.Parse("http://" + proxy)
			if err == nil {
				return proxyURL, nil
			}
		}
		if err != nil {
			return nil, fmt.Errorf("invalid proxy address %q: %w", proxy, err)
		}

		return proxyURL, nil
	}
}

func hasPort(s string) bool {
	return strings.LastIndex(s, ":") > strings.LastIndex(s, "]")
}

func useProxy(addr string, noProxy string) (bool, error) {
	if noProxy == "" {
		noProxy = noProxyEnv.Get()
	}

	if len(addr) == 0 {
		return true, nil
	}

	host, _, err := net.SplitHostPort(addr)
	if err != nil {
		return false, nil
	}

	host = strings.ToLower(strings.TrimSpace(host))

	if host == "localhost" {
		return false, nil
	}

	ip := net.ParseIP(host)
	if ip != nil && ip.IsLoopback() {
		return false, nil
	}

	for p := range strings.SplitSeq(noProxy, ",") {
		p = proxyEntryHost(p)
		if p == "" {
			continue
		}

		if p == "*" {
			return false, nil
		}

		if ip != nil {
			if _, pnet, err := net.ParseCIDR(p); err == nil && pnet.Contains(ip) {
				// IPv4/CIDR or IPv6/CIDR.
				return false, nil
			}

			if pip := net.ParseIP(p); pip != nil && pip.Equal(ip) {
				// Bare IPv4 or IPv6 literal.
				return false, nil
			}
		}

		if host == p {
			return false, nil
		}

		if p[0] == '.' && (host == p[1:] || strings.HasSuffix(host, p)) {
			// noProxy ".foo.com" matches "bar.foo.com" or "foo.com"
			return false, nil
		}

		if p[0] != '.' && strings.HasSuffix(host, p) && len(host) > len(p) && host[len(host)-len(p)-1] == '.' {
			// noProxy "foo.com" matches "bar.foo.com"
			return false, nil
		}
	}
	return true, nil
}

// proxyEntryHost normalises a single NO_PROXY entry. It lowercases and trims
// the value, removes an optional ":port" suffix, and strips the brackets
// around an IPv6 literal. Bare IPv6 addresses and IPv6 CIDR blocks are left
// intact: they contain more than one colon and are not split as host:port.
func proxyEntryHost(entry string) string {
	entry = strings.ToLower(strings.TrimSpace(entry))
	if entry == "" {
		return ""
	}

	// "[2001:db8::1]:443" and "example.com:443" both split cleanly.
	if host, _, err := net.SplitHostPort(entry); err == nil {
		return host
	}

	// "[2001:db8::1]" (no port).
	if strings.HasPrefix(entry, "[") && strings.HasSuffix(entry, "]") {
		return entry[1 : len(entry)-1]
	}

	return entry
}
