package main

import (
	"errors"
	"fmt"
	"os"
	"path"
	"strings"
	"time"

	"github.com/gorilla/websocket"

	lxdClient "github.com/canonical/lxd/client"
	"github.com/canonical/lxd/lxd/migration"
	"github.com/canonical/lxd/shared/api"
)

// cmdMigrateOversized acts as a migration peer that sends one control message
// larger than migration.MaxMessageSize, and checks the daemon rejects it with a
// read limit error and stays responsive, rather than reading it fully into memory.
func cmdMigrateOversized(client lxdClient.InstanceServer, args []string) error {
	if len(args) != 1 {
		return fmt.Errorf("Usage: %s migrate-oversized <instName>", path.Base(os.Args[0]))
	}

	instName := args[0]

	op, err := client.MigrateInstance(instName, api.InstancePost{
		Migration: true,
		Live:      false,
	})
	if err != nil {
		return fmt.Errorf("Failed starting migration: %w", err)
	}

	opAPI := op.Get()

	secret := func(name string) string {
		value, _ := opAPI.Metadata[name].(string)
		return value
	}

	controlSecret := secret(api.SecretNameControl)
	fsSecret := secret(api.SecretNameFilesystem)
	if controlSecret == "" || fsSecret == "" {
		return fmt.Errorf("Missing migration websocket secrets: %v", opAPI.Metadata)
	}

	// Connect the filesystem channel so the source advances to send its offer
	// and then blocks reading our reply on the control channel.
	fsConn, err := client.GetOperationWebsocket(opAPI.ID, fsSecret)
	if err != nil {
		return fmt.Errorf("Failed connecting filesystem websocket: %w", err)
	}

	defer func() { _ = fsConn.Close() }()

	controlConn, err := client.GetOperationWebsocket(opAPI.ID, controlSecret)
	if err != nil {
		return fmt.Errorf("Failed connecting control websocket: %w", err)
	}

	defer func() { _ = controlConn.Close() }()

	// Read the source's offer header so it advances to the read of our reply.
	_ = controlConn.SetReadDeadline(time.Now().Add(10 * time.Second))

	_, _, err = controlConn.ReadMessage()
	if err != nil {
		return fmt.Errorf("Failed reading migration offer: %w", err)
	}

	// Write one oversized binary message, in chunks so the peer does not hold the
	// whole payload at once. The daemon closes the connection at its read limit,
	// so a mid-write failure here is expected and not an error.
	writer, err := controlConn.NextWriter(websocket.BinaryMessage)
	if err != nil {
		return fmt.Errorf("Failed getting control writer: %w", err)
	}

	chunk := make([]byte, 1024*1024)
	limit := migration.MaxMessageSize + int64(len(chunk))
	var written int64
	for written <= limit {
		n, writeErr := writer.Write(chunk)
		written += int64(n)
		if writeErr != nil {
			break
		}
	}

	_ = writer.Close()

	// The migration must fail, and specifically because of the size limit. The
	// daemon names the limit in its error, so match that rather than the
	// transport's wording.
	err = op.Wait()
	if err == nil {
		return errors.New("Migration accepted an oversized control message")
	}

	if !strings.Contains(err.Error(), "maximum size") {
		return fmt.Errorf("Migration failed but not from the size limit: %w", err)
	}

	// The daemon must still answer the API after refusing the message.
	_, _, err = client.GetServer()
	if err != nil {
		return fmt.Errorf("Daemon unresponsive after oversized message: %w", err)
	}

	fmt.Println("Oversized migration message rejected by the size limit; daemon healthy")
	return nil
}
