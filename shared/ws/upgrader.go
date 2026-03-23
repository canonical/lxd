package ws

import (
	"time"

	"github.com/gorilla/websocket"
)

// Upgrader is a websocket upgrader that enforces the request Origin.
var Upgrader = websocket.Upgrader{
	HandshakeTimeout: time.Second * 5,
}
