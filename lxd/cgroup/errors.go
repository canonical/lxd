package cgroup

import (
	"errors"
)

// ErrControllerMissing indicates that the requested controller isn't setup on the system.
var ErrControllerMissing = errors.New("Cgroup controller is missing")
