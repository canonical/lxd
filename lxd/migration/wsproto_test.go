package migration

import (
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/gorilla/websocket"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"google.golang.org/protobuf/proto"

	"github.com/canonical/lxd/shared"
)

// zeroReader yields an unlimited stream of zero bytes without allocating it.
type zeroReader struct{}

func (zeroReader) Read(p []byte) (int, error) {
	for i := range p {
		p[i] = 0
	}

	return len(p), nil
}

// countingReader records how many bytes a reader consumes, so a test can check
// that a bound stops the read instead of draining the whole stream.
type countingReader struct {
	reader io.Reader
	read   int64
}

func (c *countingReader) Read(p []byte) (int, error) {
	n, err := c.reader.Read(p)
	c.read += int64(n)

	return n, err
}

// TestReadFrameBounded checks that ReadFrame stops reading at MaxMessageSize, so
// a peer cannot drive an unbounded allocation through a header read.
func TestReadFrameBounded(t *testing.T) {
	source := &countingReader{reader: io.LimitReader(zeroReader{}, MaxMessageSize*4)}
	_, err := ReadFrame(source)

	var limitErr *shared.MaxBytesError
	require.ErrorAs(t, err, &limitErr, "expected a MaxBytesError")
	assert.LessOrEqual(t, source.read, MaxMessageSize+1, "ReadFrame must stop reading at the limit")
	assert.Contains(t, err.Error(), "maximum size", "the error must name the size limit")
}

// TestReadFrameUnderLimit checks that a header within the limit reads in full.
func TestReadFrameUnderLimit(t *testing.T) {
	const size = 1024 * 1024 // 1 MiB, a generous legitimate header.
	buf, err := ReadFrame(io.LimitReader(zeroReader{}, size))
	require.NoError(t, err)
	assert.Len(t, buf, size)
}

// wsServer upgrades one connection, runs handle against it, and returns the
// client end. The server read limit matches the one the migration websockets set in
// production so the test exercises the same bound.
func wsServer(t *testing.T, handle func(conn *websocket.Conn)) *websocket.Conn {
	t.Helper()

	done := make(chan struct{})
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		conn, err := shared.WebsocketUpgrader.Upgrade(w, r, nil)
		if err != nil {
			return
		}

		// Close the upgraded connection when the handler returns. httptest's
		// server.Close does not close a hijacked connection, and without this a
		// rejected peer's remaining writes could block instead of failing.
		defer func() { _ = conn.Close() }()

		conn.SetReadLimit(MaxMessageSize)
		handle(conn)
		close(done)
	}))
	t.Cleanup(server.Close)

	url := "ws" + strings.TrimPrefix(server.URL, "http")
	client, _, err := websocket.DefaultDialer.Dial(url, nil)
	require.NoError(t, err)
	t.Cleanup(func() { _ = client.Close() })
	t.Cleanup(func() {
		select {
		case <-done:
		case <-time.After(5 * time.Second):
		}
	})

	return client
}

// TestProtoRecvBounded checks that ProtoRecv rejects a control message that
// exceeds MaxMessageSize instead of reading it fully into memory.
func TestProtoRecvBounded(t *testing.T) {
	recvErr := make(chan error, 1)
	client := wsServer(t, func(conn *websocket.Conn) {
		msg := MigrationControl{}
		recvErr <- ProtoRecv(conn, &msg)
	})

	// One oversized binary message, written in chunks so the test does not hold
	// the whole payload in memory at once.
	w, err := client.NextWriter(websocket.BinaryMessage)
	require.NoError(t, err)

	chunk := make([]byte, 1024*1024)
	var written int64
	for written <= MaxMessageSize {
		n, writeErr := w.Write(chunk)
		written += int64(n)
		if writeErr != nil {
			break
		}
	}

	_ = w.Close()

	err = <-recvErr
	require.Error(t, err)
	assert.Contains(t, err.Error(), "maximum size", "the error must name the size limit")
}

// TestProtoRecvUnderLimit checks that a normal control message still round-trips.
func TestProtoRecvUnderLimit(t *testing.T) {
	recvErr := make(chan error, 1)
	recvMsg := make(chan string, 1)
	client := wsServer(t, func(conn *websocket.Conn) {
		msg := MigrationControl{}
		err := ProtoRecv(conn, &msg)
		recvErr <- err
		recvMsg <- msg.GetMessage()
	})

	require.NoError(t, ProtoSend(client, &MigrationControl{
		Success: proto.Bool(false),
		Message: proto.String("normal message"),
	}))

	require.NoError(t, <-recvErr)
	assert.Equal(t, "normal message", <-recvMsg)
}
