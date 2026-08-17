//go:build !windows

package subprocess

import (
	"fmt"
)

// ErrNotRunning is returned when performing an action against a stopped process.
var ErrNotRunning = fmt.Errorf("The process isn't running")

// ErrBadPID is returned when an import file contains a facially incorrect/dangerous PID <= 0.
var ErrBadPID = fmt.Errorf("Invalid PID")
