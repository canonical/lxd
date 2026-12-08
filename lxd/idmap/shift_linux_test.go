//go:build linux && cgo

package idmap

import (
	"bufio"
	"os"
	"strconv"
	"strings"
	"testing"

	"golang.org/x/sys/unix"
)

func readSelfVMDataKB(t *testing.T) int64 {
	t.Helper()

	f, err := os.Open("/proc/self/status")
	if err != nil {
		t.Fatalf("Failed opening /proc/self/status: %v", err)
	}

	defer func() { _ = f.Close() }()

	scanner := bufio.NewScanner(f)
	for scanner.Scan() {
		line := scanner.Text()
		if !strings.HasPrefix(line, "VmData:") {
			continue
		}

		fields := strings.Fields(line)
		if len(fields) < 2 {
			t.Fatalf("Unexpected VmData line: %q", line)
		}

		val, err := strconv.ParseInt(fields[1], 10, 64)
		if err != nil {
			t.Fatalf("Failed parsing VmData %q: %v", fields[1], err)
		}

		return val
	}

	err = scanner.Err()
	if err != nil {
		t.Fatalf("Failed reading /proc/self/status: %v", err)
	}

	t.Fatal("VmData line not found in /proc/self/status")
	return 0
}

func TestDoCloneNoStackLeak(t *testing.T) {
	// Warm up once so initial runtime and libc mappings settle.
	fd := getUsernsFD()
	if fd >= 0 {
		_ = unix.Close(fd)
	}

	before := readSelfVMDataKB(t)

	// Without freeing the 8 MiB stack in do_clone(), 32 iterations leak 256 MiB
	// of anonymous address space.
	const iterations = 32
	for range iterations {
		fd := getUsernsFD()
		if fd >= 0 {
			_ = unix.Close(fd)
		}
	}

	after := readSelfVMDataKB(t)
	growthKB := after - before

	// Allow generous headroom for unrelated Go runtime allocations while still
	// failing reliably if an 8 MiB stack leaks per call (256 MiB total).
	const maxGrowthKB = 64 * 1024
	if growthKB > maxGrowthKB {
		t.Fatalf("VmData grew by %d KiB across %d get_userns_fd calls (before=%d KiB, after=%d KiB); clone stack leaked",
			growthKB, iterations, before, after)
	}
}

func TestProbeIdmapMountInvalidPath(t *testing.T) {
	supported, probed := ProbeIdmapMount("/nonexistent-lxd-idmap-probe-path", "none")
	if supported || probed {
		t.Fatalf("ProbeIdmapMount on missing path returned supported=%v probed=%v, want false, false", supported, probed)
	}
}
