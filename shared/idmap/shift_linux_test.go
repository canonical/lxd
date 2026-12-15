//go:build linux && cgo
// +build linux,cgo

package idmap

import (
	"encoding/binary"
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"golang.org/x/sys/unix"
)

// aclWithUser returns a POSIX ACL xattr value granting read access to uid.
func aclWithUser(uid uint32) []byte {
	entries := []struct {
		tag  uint16
		perm uint16
		id   uint32
	}{
		{0x01, 6, 0xffffffff}, // ACL_USER_OBJ
		{0x02, 4, uid},        // ACL_USER
		{0x04, 4, 0xffffffff}, // ACL_GROUP_OBJ
		{0x10, 4, 0xffffffff}, // ACL_MASK
		{0x20, 4, 0xffffffff}, // ACL_OTHER
	}

	buf := make([]byte, 4+8*len(entries))
	binary.LittleEndian.PutUint32(buf, 2)
	for i, entry := range entries {
		off := 4 + 8*i
		binary.LittleEndian.PutUint16(buf[off:], entry.tag)
		binary.LittleEndian.PutUint16(buf[off+2:], entry.perm)
		binary.LittleEndian.PutUint32(buf[off+4:], entry.id)
	}

	return buf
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
