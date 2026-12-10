package cgroup

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"strings"
)

// processPath reads the process's path relative to the cgroup v2 mount.
func processPath(pid string) (string, error) {
	data, err := os.ReadFile(filepath.Join("/proc", pid, "cgroup"))
	if err != nil {
		return "", err
	}

	return unifiedPath(string(data))
}

func unifiedPath(membership string) (string, error) {
	for line := range strings.SplitSeq(membership, "\n") {
		path, ok := strings.CutPrefix(line, "0::")
		if !ok {
			continue
		}

		if !filepath.IsAbs(path) || filepath.Clean(path) != path {
			return "", fmt.Errorf("Invalid cgroup v2 path %q", path)
		}

		return path, nil
	}

	return "", errors.New("LXD requires a unified cgroup v2 hierarchy on the host")
}

// NewFileReadWriter returns a CGroup using the process's cgroup directory.
func NewFileReadWriter(pid int) (*CGroup, error) {
	path, err := processPath(strconv.Itoa(pid))
	if err != nil {
		return nil, fmt.Errorf("Failed locating cgroup for PID %d: %w", pid, err)
	}

	// For systemd PID 1, use the containing cgroup for instance-wide limits.
	path, _ = strings.CutSuffix(path, "/init.scope")
	return &CGroup{rw: &fileReadWriter{path: filepath.Join(cgPath, path)}, UnifiedCapable: true}, nil
}

type fileReadWriter struct {
	path string
}

// Get reads a file in the process's cgroup.
func (rw *fileReadWriter) Get(_ Backend, _ string, key string) (string, error) {
	value, err := os.ReadFile(filepath.Join(rw.path, key))
	if err != nil {
		return "", err
	}

	return strings.TrimSpace(string(value)), nil
}

// Set writes a file in the process's cgroup.
func (rw *fileReadWriter) Set(_ Backend, _ string, key string, value string) error {
	return os.WriteFile(filepath.Join(rw.path, key), []byte(value), 0600)
}
