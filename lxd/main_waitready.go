package main

import (
	"context"
	"fmt"
	"net/http"
	"strconv"
	"time"

	"github.com/spf13/cobra"

	"github.com/canonical/lxd/client"
	"github.com/canonical/lxd/shared/api"
	"github.com/canonical/lxd/shared/logger"
)

type cmdWaitready struct {
	global *cmdGlobal

	flagTimeout uint64
	flagNetwork bool
	flagStorage bool
}

// Command returns a cobra.Command object representing the "waitready" command.
func (c *cmdWaitready) Command() *cobra.Command {
	cmd := &cobra.Command{}
	cmd.Use = "waitready"
	cmd.Short = "Wait for LXD to be ready to process requests"
	cmd.Long = `Description:
  Wait for LXD to be ready to process requests

  This command will block until LXD is reachable over its REST API and
  is done with early start tasks like re-starting previously started
  instances. If the daemon is shutting down, wait for the next daemon.

  Optional flags can be set to wait for additional resources to be ready.
`
	cmd.RunE = c.Run
	cmd.Flags().Uint64VarP(&c.flagTimeout, "timeout", "t", 0, "Number of seconds to wait before giving up")
	cmd.Flags().BoolVar(&c.flagNetwork, "network", false, "Whether to wait for all networks to be ready")
	cmd.Flags().BoolVar(&c.flagStorage, "storage", false, "Whether to wait for all storage pools to be ready")

	return cmd
}

// Run executes the "waitready" command.
func (c *cmdWaitready) Run(cmd *cobra.Command, args []string) error {
	ctx := context.Background() // Default to no timeout.
	var deadline time.Time
	if c.flagTimeout > 0 {
		var cancel context.CancelFunc

		// Add 100ms longer than timeout to allow receipt of response message from server so we can
		// differentiate between the server being unreachable or just not ready yet.
		deadline = time.Now().Add(time.Duration(c.flagTimeout) * time.Second)
		ctx, cancel = context.WithDeadline(ctx, deadline.Add(100*time.Millisecond))
		defer cancel()
	}

	log := func(i int, format string, args ...any) {
		// Start logging only after the 10'th attempt (about 5seconds).
		// Then after the 30'th attempt (about 15 seconds), log only only one attempt every 10 attempts
		// (about 5 seconds), to avoid being too verbose.
		doLog := false
		if i > 10 {
			doLog = i < 30 || ((i % 10) == 0)
		}

		if doLog {
			logger.Debugf(format, args...)
		}
	}

	finalCheck := false
	for i := 0; !finalCheck && ctx.Err() == nil; i++ {
		timeout := c.flagTimeout
		if i > 0 {
			delay := time.Second
			if !deadline.IsZero() {
				delay = min(delay, time.Until(deadline))
			}

			time.Sleep(delay)

			if !deadline.IsZero() {
				remaining := time.Until(deadline)
				finalCheck = remaining <= 0
				timeout = uint64(max(remaining, 0) / time.Second)
			}
		}

		log(i, "Connecting to LXD daemon (attempt %d)", i)

		var d lxd.InstanceServer
		d, err := lxd.ConnectLXDUnixWithContext(ctx, "", &lxd.ConnectionArgs{
			SkipGetServer: true,
		})
		if err != nil {
			log(i, "Failed connecting to LXD daemon (attempt %d): %v", i, err)
			continue
		}

		log(i, "Checking if LXD daemon is ready (attempt %d)", i)

		u := api.NewURL().Path("internal", "ready")
		// Omit the timeout to check immediately when less than a second remains.
		// An explicit zero tells the daemon to wait indefinitely.
		if timeout > 0 || c.flagTimeout == 0 {
			u.WithQuery("timeout", strconv.FormatUint(timeout, 10))
		}

		// Add the network query parameter to the URL to wait for all networks to be ready.
		if c.flagNetwork {
			u.WithQuery("network", "1")
		}

		// Add the storage query parameter to the URL to wait for all storage pools to be ready.
		if c.flagStorage {
			u.WithQuery("storage", "1")
		}

		_, _, err = d.RawQuery(http.MethodGet, u.String(), nil, "")
		if err != nil {
			// A bounded retry may exhaust its whole seconds before the deadline.
			// Recheck at the deadline before reporting which resource timed out.
			if api.StatusErrorCheck(err, http.StatusServiceUnavailable) && err.Error() != errDaemonShuttingDown.Error() {
				if i == 0 || !time.Now().Before(deadline) {
					return fmt.Errorf("%s after %ds timeout", err.Error(), c.flagTimeout)
				}
			}

			log(i, "Failed checking if LXD daemon is ready (attempt %d): %v", i, err)
			continue
		}

		return nil // LXD is ready.
	}

	return fmt.Errorf("LXD daemon not reachable after %ds timeout", c.flagTimeout)
}
