package migration

import (
	"errors"
	"fmt"
	"io"

	"github.com/gorilla/websocket"
	"google.golang.org/protobuf/proto"

	"github.com/canonical/lxd/shared"
)

// MaxMessageSize caps the memory one migration control message or header frame
// can occupy on the receiving daemon. It bounds protocol metadata only;
// filesystem payloads stream in ws.BulkBufferSize chunks and are not read whole.
const MaxMessageSize int64 = 16 * 1024 * 1024

// sizeLimitError turns a read error that hit MaxMessageSize into a message that
// names the limit, and returns any other error unchanged. Both guards surface
// here: the websocket read limit on a single message, and the bounded reader
// across a whole frame.
func sizeLimitError(err error) error {
	var maxBytesErr *shared.MaxBytesError
	if errors.Is(err, websocket.ErrReadLimit) || errors.As(err, &maxBytesErr) {
		// A message can exceed the limit when it carries too many snapshots or
		// an oversized configuration value.
		return fmt.Errorf("Migration message exceeds the maximum size of %d MiB: %w", MaxMessageSize/(1024*1024), err)
	}

	return err
}

// ReadFrame reads one migration header frame from conn into memory, bounded to
// MaxMessageSize. A frame spans every message up to the barrier, so the
// per-message websocket read limit alone does not bound it.
func ReadFrame(conn io.Reader) ([]byte, error) {
	buf, err := io.ReadAll(shared.MaxBytesReader(conn, MaxMessageSize))
	if err != nil {
		return nil, sizeLimitError(err)
	}

	return buf, nil
}

// ProtoRecv gets a protobuf message from a websocket.
func ProtoRecv(ws *websocket.Conn, msg proto.Message) error {
	if ws == nil {
		return errors.New("Empty websocket connection")
	}

	// gorilla returns websocket.ErrReadLimit here when one frame is larger than
	// the migration websocket's read limit. Wrap it so the error names the size
	// limit, which makes an oversized migration diagnosable.
	mt, r, err := ws.NextReader()
	if err != nil {
		return sizeLimitError(err)
	}

	if mt != websocket.BinaryMessage {
		return errors.New("Only binary messages allowed")
	}

	buf, err := ReadFrame(r)
	if err != nil {
		return err
	}

	err = proto.Unmarshal(buf, msg)
	if err != nil {
		return err
	}

	return nil
}

// ProtoSend sends a protobuf message over a websocket.
func ProtoSend(ws *websocket.Conn, msg proto.Message) error {
	if ws == nil {
		return errors.New("Empty websocket connection")
	}

	w, err := ws.NextWriter(websocket.BinaryMessage)
	if err != nil {
		return err
	}

	defer func() { _ = w.Close() }()

	data, err := proto.Marshal(msg)
	if err != nil {
		return err
	}

	err = shared.WriteAll(w, data)
	if err != nil {
		return err
	}

	return w.Close()
}

// ProtoSendFrame writes a protobuf message as one barrier framed message, for channels that drivers only see as an io.ReadWriteCloser rather than a websocket.
func ProtoSendFrame(conn io.ReadWriteCloser, msg proto.Message) error {
	data, err := proto.Marshal(msg)
	if err != nil {
		return err
	}

	err = shared.WriteAll(conn, data)
	if err != nil {
		return err
	}

	return conn.Close() // End the frame.
}

// ProtoRecvFrame reads one barrier framed message into a protobuf message, for channels that drivers only see as an io.Reader rather than a websocket.
func ProtoRecvFrame(conn io.Reader, msg proto.Message) error {
	buf, err := ReadFrame(conn)
	if err != nil {
		return err
	}

	// A peer that closed without writing reads as an empty buffer, which unmarshals into a zero message. The
	// caller would then negotiate against values nobody sent and report a later failure instead of this one.
	if len(buf) == 0 {
		return errors.New("Empty migration frame")
	}

	return proto.Unmarshal(buf, msg)
}

// ProtoSendControl sends a migration control message over a websocket.
func ProtoSendControl(ws *websocket.Conn, err error) {
	message := ""
	if err != nil {
		message = err.Error()
	}

	msg := MigrationControl{
		Success: new(err == nil),
		Message: new(message),
	}

	_ = ProtoSend(ws, &msg)
}
