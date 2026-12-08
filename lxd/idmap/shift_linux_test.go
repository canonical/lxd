//go:build linux && cgo

package idmap

import (
	"bufio"
	"encoding/binary"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"golang.org/x/sys/unix"
)

// aclWithUser returns a POSIX ACL xattr value granting read access to uid.
func aclWithUser(uid uint32) []byte {
	buf := binary.LittleEndian.AppendUint32(nil, 2)
	for _, entry := range []struct {
		tag  uint16
		perm uint16
		id   uint32
	}{
		{0x01, 6, 0xffffffff}, // ACL_USER_OBJ
		{0x02, 4, uid},        // ACL_USER
		{0x04, 4, 0xffffffff}, // ACL_GROUP_OBJ
		{0x10, 4, 0xffffffff}, // ACL_MASK
		{0x20, 4, 0xffffffff}, // ACL_OTHER
	} {
		buf = binary.LittleEndian.AppendUint16(buf, entry.tag)
		buf = binary.LittleEndian.AppendUint16(buf, entry.perm)
		buf = binary.LittleEndian.AppendUint32(buf, entry.id)
	}

	return buf
}

func TestUidShiftIntoContainerPathForms(t *testing.T) {
	tests := []struct {
		name string
		path func(tmp string) string
	}{
		{"absolute", func(tmp string) string { return filepath.Join(tmp, "my-dir") }},
		{"trailing slash", func(tmp string) string { return filepath.Join(tmp, "my-dir") + "/" }},
		{"relative", func(_ string) string { return "my-dir" }},
		{"dot relative", func(_ string) string { return "./my-dir" }},
		{"relative trailing slash", func(_ string) string { return "my-dir/" }},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			tmp := t.TempDir()
			require.NoError(t, os.MkdirAll(filepath.Join(tmp, "my-dir", "sub"), 0700))
			require.NoError(t, os.WriteFile(filepath.Join(tmp, "my-dir", "sub", "file"), nil, 0600))
			t.Chdir(tmp)

			set := IdmapSet{Idmap: []IdmapEntry{{Isuid: true, Isgid: true, Hostid: 100000, Nsid: 0, Maprange: 65536}}}
			require.NoError(t, set.UidShiftIntoContainer(tt.path(tmp), true))
		})
	}
}

func TestUnshiftRootfsKeepsOutsideFilesWhenParentIsSwapped(t *testing.T) {
	tmp := t.TempDir()
	dir := filepath.Join(tmp, "vol")
	outside := filepath.Join(tmp, "vol-outside")

	require.NoError(t, os.MkdirAll(filepath.Join(dir, "sub"), 0700))
	require.NoError(t, os.WriteFile(filepath.Join(dir, "sub", "file"), nil, 0600))
	require.NoError(t, os.MkdirAll(outside, 0700))

	outsideFile := filepath.Join(outside, "file")
	require.NoError(t, os.WriteFile(outsideFile, nil, 0600))

	acl := aclWithUser(3000)
	err := unix.Setxattr(outsideFile, "system.posix_acl_access", acl, 0)
	if err != nil {
		t.Skipf("POSIX ACLs are not supported: %v", err)
	}

	insideFile := filepath.Join(dir, "file")
	require.NoError(t, os.WriteFile(insideFile, nil, 0600))
	require.NoError(t, unix.Setxattr(insideFile, "system.posix_acl_access", acl, 0))

	set := IdmapSet{Idmap: []IdmapEntry{{Isuid: true, Hostid: 3000, Nsid: 2000, Maprange: 1}}}

	// Replace the parent directory of an entry with a symlink after it was listed.
	skipper := func(_ string, path string, _ os.FileInfo) bool {
		if path == filepath.Join(dir, "sub", "file") {
			require.NoError(t, os.Rename(filepath.Join(dir, "sub"), filepath.Join(dir, "sub.old")))
			require.NoError(t, os.Symlink(outside, filepath.Join(dir, "sub")))
		}

		return false
	}

	_ = set.UnshiftRootfs(dir, skipper)

	buf := make([]byte, 128)
	n, err := unix.Getxattr(outsideFile, "system.posix_acl_access", buf)
	require.NoError(t, err)
	assert.Equal(t, acl, buf[:n], "ACL of a file outside of the shifted tree was changed")

	n, err = unix.Getxattr(insideFile, "system.posix_acl_access", buf)
	require.NoError(t, err)
	assert.Equal(t, aclWithUser(2000), buf[:n], "ACL of a file inside of the shifted tree was not shifted")
}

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
