package main

/*
 * A small LXD client used to test specific edge cases.
 */

import (
	"fmt"
	"os"
	"strings"

	lxdClient "github.com/canonical/lxd/client"
)

type commandFunc func(client lxdClient.InstanceServer, args []string) error

var commands = map[string]commandFunc{
	"migrate-oversized": cmdMigrateOversized,
}

func run(args []string) error {
	client, err := lxdClient.ConnectLXDUnix("", nil)
	if err != nil {
		return err
	}

	defer client.Disconnect()

	cmdName := ""
	if len(args) > 1 {
		cmdName = args[1]
	}

	// Find an run command.
	for name, run := range commands {
		if name == cmdName {
			return run(client, args[2:])
		}
	}

	// Command not found, show available commands.
	names := make([]string, 0, len(commands))
	for name := range commands {
		names = append(names, name)
	}

	return fmt.Errorf("Unknown command %q\n\nAvailable commands:\n%s", cmdName, strings.Join(names, "\n"))
}

func main() {
	err := run(os.Args)
	if err != nil {
		fmt.Fprintln(os.Stderr, "Error:", err)
		os.Exit(1)
	}
}
