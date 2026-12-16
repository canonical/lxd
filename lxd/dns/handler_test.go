package dns

import (
	"fmt"
	"net"
	"strings"
	"testing"

	"github.com/miekg/dns"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/canonical/lxd/shared/api"
)

// mockResponseWriter is a minimal dns.ResponseWriter for use in tests.
type mockResponseWriter struct {
	remoteAddr net.Addr
	tsigStatus error
	written    *dns.Msg
	messages   []*dns.Msg
}

func (m *mockResponseWriter) LocalAddr() net.Addr  { return m.remoteAddr }
func (m *mockResponseWriter) RemoteAddr() net.Addr { return m.remoteAddr }
func (m *mockResponseWriter) WriteMsg(msg *dns.Msg) error {
	m.written = msg
	m.messages = append(m.messages, msg)
	return nil
}

func (m *mockResponseWriter) Write(b []byte) (int, error) { return len(b), nil }
func (m *mockResponseWriter) Close() error                { return nil }
func (m *mockResponseWriter) TsigStatus() error           { return m.tsigStatus }
func (m *mockResponseWriter) TsigTimersOnly(bool)         {}
func (m *mockResponseWriter) Hijack()                     {}

// newMockWriter returns a mockResponseWriter whose remote address is addr (host:port).
func newMockWriter(addr string, tsigStatus error) *mockResponseWriter {
	tcpAddr, _ := net.ResolveTCPAddr("tcp", addr)
	return &mockResponseWriter{
		remoteAddr: tcpAddr,
		tsigStatus: tsigStatus,
	}
}

func TestServeDNS_AXFRLargeZone(t *testing.T) {
	t.Parallel()

	var content strings.Builder
	content.WriteString("example.net.\t300\tIN\tSOA\tns1.example.net. admin.example.net. 1 3600 900 604800 300\n")
	for i := range 5000 {
		fmt.Fprintf(&content, "host%d.example.net.\t300\tIN\tTXT\t\"%s\"\n", i, strings.Repeat("x", 32))
	}

	content.WriteString("example.net.\t300\tIN\tSOA\tns1.example.net. admin.example.net. 1 3600 900 604800 300\n")

	zone := &Zone{
		Info: api.NetworkZone{
			Name:   "example.net",
			Config: map[string]string{"peers.test.address": "127.0.0.1"},
		},
		Content: content.String(),
	}

	s := &Server{zoneRetriever: func(name string, full bool) (*Zone, error) {
		return zone, nil
	}}
	h := &dnsHandler{server: s}

	r := new(dns.Msg)
	r.SetQuestion("example.net.", dns.TypeAXFR)

	w := newMockWriter("127.0.0.1:12345", nil)
	h.ServeDNS(w, r)

	require.Greater(t, len(w.messages), 1, "Expected the transfer to span several messages")

	records := 0
	for _, m := range w.messages {
		packed, err := m.Pack()
		require.NoError(t, err)
		assert.LessOrEqual(t, len(packed), dns.MaxMsgSize)
		records += len(m.Answer)
	}

	assert.Equal(t, 5002, records)

	// UDP cannot carry several messages, so the client is told to retry over TCP.
	udpAddr, err := net.ResolveUDPAddr("udp", "127.0.0.1:12345")
	require.NoError(t, err)

	w = &mockResponseWriter{remoteAddr: udpAddr}
	h.ServeDNS(w, r)

	require.Len(t, w.messages, 1)
	assert.True(t, w.messages[0].Truncated)
	assert.Empty(t, w.messages[0].Answer)
}
