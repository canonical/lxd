package dns

import (
	"fmt"
	"net"
	"strings"
	"testing"
	"time"

	"github.com/miekg/dns"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/canonical/lxd/shared/api"
)

// mockResponseWriter is a minimal dns.ResponseWriter for use in tests.
type mockResponseWriter struct {
	remoteAddr net.Addr
	messages   []*dns.Msg
}

func (m *mockResponseWriter) LocalAddr() net.Addr  { return m.remoteAddr }
func (m *mockResponseWriter) RemoteAddr() net.Addr { return m.remoteAddr }
func (m *mockResponseWriter) WriteMsg(msg *dns.Msg) error {
	m.messages = append(m.messages, msg)
	return nil
}

func (m *mockResponseWriter) Write(b []byte) (int, error) { return len(b), nil }
func (m *mockResponseWriter) Close() error                { return nil }
func (m *mockResponseWriter) TsigStatus() error           { return nil }
func (m *mockResponseWriter) TsigTimersOnly(bool)         {}
func (m *mockResponseWriter) Hijack()                     {}

func TestServeDNS_AXFRLargeZone(t *testing.T) {
	var content strings.Builder
	content.WriteString("example.net.\t300\tIN\tSOA\tns1.example.net. admin.example.net. 1 3600 900 604800 300\n")
	for i := range 5000 {
		fmt.Fprintf(&content, "host%d.example.net.\t300\tIN\tTXT\t\"%s\"\n", i, strings.Repeat("x", 32))
	}

	content.WriteString("example.net.\t300\tIN\tSOA\tns1.example.net. admin.example.net. 1 3600 900 604800 300\n")

	zone := &Zone{
		Info: api.NetworkZone{
			Name: "example.net",
			NetworkZonePut: api.NetworkZonePut{
				Config: map[string]string{"peers.test.address": "127.0.0.1"},
			},
		},
		Content: content.String(),
	}

	s := &Server{zoneRetriever: func(name string, full bool) (*Zone, error) {
		return zone, nil
	}}

	h := &dnsHandler{server: s}

	r := new(dns.Msg)
	r.SetQuestion("example.net.", dns.TypeAXFR)

	tcpAddr, err := net.ResolveTCPAddr("tcp", "127.0.0.1:12345")
	require.NoError(t, err)

	w := &mockResponseWriter{remoteAddr: tcpAddr}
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

// blockingResponseWriter is a mockResponseWriter whose WriteMsg waits until unblock is closed.
type blockingResponseWriter struct {
	mockResponseWriter
	writing chan struct{}
	unblock chan struct{}
}

func (m *blockingResponseWriter) WriteMsg(msg *dns.Msg) error {
	close(m.writing)
	<-m.unblock
	return m.mockResponseWriter.WriteMsg(msg)
}

func TestServeDNS_BlockedWriteDoesNotBlockOtherQueries(t *testing.T) {
	h := &dnsHandler{server: &Server{}}

	r := new(dns.Msg)
	r.SetQuestion("example.net.", dns.TypeSOA)

	addr, err := net.ResolveTCPAddr("tcp", "127.0.0.1:12345")
	require.NoError(t, err)

	blocked := &blockingResponseWriter{
		mockResponseWriter: mockResponseWriter{remoteAddr: addr},
		writing:            make(chan struct{}),
		unblock:            make(chan struct{}),
	}

	defer close(blocked.unblock)

	go h.ServeDNS(blocked, r)
	<-blocked.writing

	done := make(chan struct{})
	w := &mockResponseWriter{remoteAddr: addr}

	go func() {
		h.ServeDNS(w, r)
		close(done)
	}()

	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("Query blocked by a client that does not read its answer")
	}

	require.Len(t, w.messages, 1)
}
