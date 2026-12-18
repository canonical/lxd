//go:build !windows

package subprocess

import (
	"fmt"
	"io"
	"os"

	"gopkg.in/yaml.v2"
)

// NewProcess is a constructor for a process object. Represents a process with argument config.
// stdoutPath and stderrPath arguments are optional. Returns an address to process.
func NewProcess(name string, args []string, stdoutPath string, stderrPath string) (*Process, error) {
	var stdout, stderr io.WriteCloser
	var err error
	// Setup output capture.
	if stdoutPath != "" {
		stdout, err = os.Create(stdoutPath)
		if err != nil {
			return nil, fmt.Errorf("Unable to open stdout file %q: %w", stdoutPath, err)
		}
	}
	if stderrPath == stdoutPath {
		stderr = stdout
	} else if stderrPath != "" {
		stderr, err = os.Create(stderrPath)
		if err != nil {
			return nil, fmt.Errorf("Unable to open stderr file %q: %w", stderrPath, err)
		}
	}

	p := NewProcessWithFds(name, args, nil, stdout, stderr)
	p.closeFds = true

	return p, nil
}

// NewProcessWithFds is a constructor for a process object. Represents a process with argument config. Returns an address to process.
func NewProcessWithFds(name string, args []string, stdin io.ReadCloser, stdout io.WriteCloser, stderr io.WriteCloser) *Process {
	proc := Process{
		Name:   name,
		Args:   args,
		Stdin:  stdin,
		Stdout: stdout,
		Stderr: stderr,
	}

	return &proc
}

// NewProcessFromPID returns a process object for a running process that was not started by this package.
// It records the boot ID and start time of the process, so that a saved record whose PID was reused by
// another process is not acted on once imported. It fails closed if either cannot be read.
func NewProcessFromPID(name string, args []string, pid int) (*Process, error) {
	starttime, err := processStartTime(pid)
	if err != nil {
		return nil, fmt.Errorf("Failed reading start time for PID %d: %w", pid, err)
	}

	bootID, err := currentBootID()
	if err != nil {
		return nil, fmt.Errorf("Failed reading current boot ID: %w", err)
	}

	proc := NewProcessWithFds(name, args, nil, nil, nil)
	proc.PID = int64(pid)
	proc.StartTime = starttime
	proc.BootID = bootID

	return proc, nil
}

// ImportProcess imports a saved process into a subprocess object.
func ImportProcess(path string) (*Process, error) {
	dat, err := os.ReadFile(path)
	if err != nil {
		return nil, fmt.Errorf("Unable to read PID file %q: %w", path, err)
	}

	proc := Process{}
	err = yaml.Unmarshal(dat, &proc)
	if err != nil {
		return nil, fmt.Errorf("Unable to parse YAML in PID file %q: %w", path, err)
	}

	if proc.PID <= 0 {
		return nil, fmt.Errorf("%w %d in PID file %q", ErrBadPID, proc.PID, path)
	}

	if proc.BootID != "" {
		bootID, err := currentBootID()
		if err == nil {
			if bootID != proc.BootID {
				return &proc, nil
			}
		}
	}

	// On unix, FindProcess always returns successfully (with a 'done' process if pidfd_open
	// returned with ESRCH).
	proc.proc, _ = os.FindProcess(int(proc.PID))
	if proc.StartTime != 0 {
		starttime, err := processStartTime(int(proc.PID))
		if err == nil {
			if proc.StartTime != starttime {
				_ = proc.proc.Release()
				proc.proc = nil
				return &proc, nil
			}
		}
	}

	return &proc, nil
}
