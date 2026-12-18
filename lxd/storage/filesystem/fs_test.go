package filesystem

import (
	"errors"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"golang.org/x/sys/unix"
)

func TestMkdirAllOwner(t *testing.T) {
	tmpDir := t.TempDir()
	uid := os.Getuid()
	gid := os.Getgid()

	root, err := os.OpenRoot(tmpDir)
	if err != nil {
		t.Fatalf("Failed opening root %q: %v", tmpDir, err)
	}

	defer func() { _ = root.Close() }()

	err = MkdirAllOwner(root, "a/b/c", 0755, uid, gid)
	if err != nil {
		t.Fatalf("Failed creating nested directories: %v", err)
	}

	// Ensure repeated calls are idempotent for existing directories.
	err = MkdirAllOwner(root, "a/b/c", 0755, uid, gid)
	if err != nil {
		t.Fatalf("Failed on idempotent nested directory creation: %v", err)
	}

	createdDir, err := root.Stat("a/b/c")
	if err != nil {
		t.Fatalf("Failed statting created directory: %v", err)
	}

	if !createdDir.IsDir() {
		t.Fatalf("Expected created path to be a directory")
	}

	ownershipChecks := []string{"a", "a/b", "a/b/c"}
	for i := range ownershipChecks {
		info, err := root.Lstat(ownershipChecks[i])
		if err != nil {
			t.Fatalf("Failed statting %q: %v", ownershipChecks[i], err)
		}

		stat, ok := info.Sys().(*syscall.Stat_t)
		if !ok {
			t.Fatalf("Expected syscall.Stat_t for %q", ownershipChecks[i])
		}

		if int(stat.Uid) != uid || int(stat.Gid) != gid {
			t.Fatalf("Expected %q ownership uid=%d gid=%d, got uid=%d gid=%d", ownershipChecks[i], uid, gid, stat.Uid, stat.Gid)
		}
	}
}

func TestMkdirAllOwnerPathExistsAsFile(t *testing.T) {
	tmpDir := t.TempDir()

	root, err := os.OpenRoot(tmpDir)
	if err != nil {
		t.Fatalf("Failed opening root %q: %v", tmpDir, err)
	}

	defer func() { _ = root.Close() }()

	err = os.WriteFile(filepath.Join(tmpDir, "existing-file"), []byte("data"), 0600)
	if err != nil {
		t.Fatalf("Failed creating existing file: %v", err)
	}

	err = MkdirAllOwner(root, "existing-file", 0755, -1, -1)
	if err == nil {
		t.Fatalf("Expected error when path exists as file")
	}

	// The error should match os.MkdirAll's behaviour: a *os.PathError wrapping syscall.ENOTDIR.
	if !errors.Is(err, syscall.ENOTDIR) {
		t.Fatalf("Expected error to wrap syscall.ENOTDIR, got: %v", err)
	}

	var pathErr *os.PathError
	if !errors.As(err, &pathErr) {
		t.Fatalf("Expected error to be a *os.PathError, got: %T", err)
	}

	if pathErr.Op != "mkdir" || pathErr.Path != "existing-file" {
		t.Fatalf("Expected PathError{Op: mkdir, Path: existing-file}, got Op=%q Path=%q", pathErr.Op, pathErr.Path)
	}
}

func TestMkdirAllOwnerExistingDirNotChowned(t *testing.T) {
	tmpDir := t.TempDir()

	root, err := os.OpenRoot(tmpDir)
	if err != nil {
		t.Fatalf("Failed opening root %q: %v", tmpDir, err)
	}

	defer func() { _ = root.Close() }()

	// Pre-create the directory so it already exists before the call.
	err = root.Mkdir("existing-dir", 0755)
	if err != nil {
		t.Fatalf("Failed creating existing directory: %v", err)
	}

	info, err := root.Lstat("existing-dir")
	if err != nil {
		t.Fatalf("Failed statting existing directory: %v", err)
	}

	stat, ok := info.Sys().(*syscall.Stat_t)
	if !ok {
		t.Fatalf("Expected syscall.Stat_t for existing directory")
	}

	// Request ownership that differs from the current owner. Because the directory already
	// exists, MkdirAllOwner must take the fast path and skip Chown entirely, so this must
	// not fail even when running unprivileged (where the Chown would otherwise be denied).
	err = MkdirAllOwner(root, "existing-dir", 0755, int(stat.Uid)+1, int(stat.Gid)+1)
	if err != nil {
		t.Fatalf("Expected no error for existing directory, got: %v", err)
	}

	// Confirm ownership was left untouched.
	after, err := root.Lstat("existing-dir")
	if err != nil {
		t.Fatalf("Failed statting existing directory after call: %v", err)
	}

	afterStat, ok := after.Sys().(*syscall.Stat_t)
	if !ok {
		t.Fatalf("Expected syscall.Stat_t for existing directory after call")
	}

	if afterStat.Uid != stat.Uid || afterStat.Gid != stat.Gid {
		t.Fatalf("Expected ownership to remain uid=%d gid=%d, got uid=%d gid=%d", stat.Uid, stat.Gid, afterStat.Uid, afterStat.Gid)
	}
}

func TestMkdirAllOwnerRootEscapeProtection(t *testing.T) {
	baseDir := t.TempDir()
	rootDir := filepath.Join(baseDir, "root")

	err := os.Mkdir(rootDir, 0755)
	if err != nil {
		t.Fatalf("Failed creating root directory %q: %v", rootDir, err)
	}

	root, err := os.OpenRoot(rootDir)
	if err != nil {
		t.Fatalf("Failed opening root %q: %v", rootDir, err)
	}

	defer func() { _ = root.Close() }()

	escapeTargets := []string{"../outside-a", "safe/../../outside-b"}
	outsidePaths := []string{filepath.Join(baseDir, "outside-a"), filepath.Join(baseDir, "outside-b")}

	for i := range escapeTargets {
		err = MkdirAllOwner(root, escapeTargets[i], 0755, -1, -1)
		if err == nil {
			t.Fatalf("Expected escape attempt %q to fail", escapeTargets[i])
		}

		_, statErr := os.Stat(outsidePaths[i])
		if !errors.Is(statErr, os.ErrNotExist) {
			t.Fatalf("Expected no outside directory at %q, got stat error: %v", outsidePaths[i], statErr)
		}
	}
}

func TestStatDeviceID(t *testing.T) {
	dir := t.TempDir()

	fileA := filepath.Join(dir, "a")
	fileB := filepath.Join(dir, "b")
	require.NoError(t, os.WriteFile(fileA, nil, 0600))
	require.NoError(t, os.WriteFile(fileB, nil, 0600))

	idA, err := StatDeviceID(fileA)
	require.NoError(t, err)
	assert.Regexp(t, `^\d+:\d+$`, idA)

	// Two paths on the same filesystem report the same device ID.
	idB, err := StatDeviceID(fileB)
	require.NoError(t, err)
	assert.Equal(t, idA, idB)

	_, err = StatDeviceID(filepath.Join(dir, "does-not-exist"))
	assert.Error(t, err)
}

func TestGetMountinfo(t *testing.T) {
	dir := t.TempDir()

	fields, err := GetMountinfo("/proc/self/mountinfo", dir)
	require.NoError(t, err)
	require.GreaterOrEqual(t, len(fields), 5)

	// dir is not itself a mount point, so the entry found is the mount it lives
	// in and its mount point (field 4) is an ancestor of dir.
	assert.True(t, strings.HasPrefix(dir, fields[4]), "mount point %q is not an ancestor of %q", fields[4], dir)

	t.Run("path not in the given mountinfo file", func(t *testing.T) {
		// A well-formed mountinfo file that simply holds no entry for dir's mount,
		// which is what reading another mount namespace's file would look like if
		// the path had been resolved in the caller's namespace instead.
		path := filepath.Join(t.TempDir(), "mountinfo")
		require.NoError(t, os.WriteFile(path, []byte("66 25 0:58 / /dev/lxd rw,relatime shared:32 - tmpfs tmpfs rw,size=1024k,mode=711\n"), 0600))

		_, err := GetMountinfo(path, dir)
		assert.ErrorIs(t, err, ErrNoMountInfoEntry)
	})

	t.Run("missing mountinfo file", func(t *testing.T) {
		// A real I/O error, as opposed to "no entry": callers need to be able to
		// tell the two apart.
		_, err := GetMountinfo(filepath.Join(t.TempDir(), "does-not-exist"), dir)
		assert.Error(t, err)
		assert.NotErrorIs(t, err, ErrNoMountInfoEntry)
	})

	t.Run("missing path", func(t *testing.T) {
		_, err := GetMountinfo("/proc/self/mountinfo", filepath.Join(dir, "does-not-exist"))
		assert.ErrorIs(t, err, os.ErrNotExist)
	})
}

func TestGetMountinfoLongLine(t *testing.T) {
	dir := t.TempDir()

	// Take the real mount ID for dir so the synthetic file below can hold an
	// entry that the stat inside GetMountinfo will match.
	current, err := GetMountinfo("/proc/self/mountinfo", dir)
	require.NoError(t, err)
	mountID := current[0]

	// A real overlayfs mount concatenates one entry per lowerdir into its
	// superblock options field, so its mountinfo line can be far longer than
	// bufio.Scanner's default 64 KiB. An unrelated line that long, appearing
	// before the line being looked for, must not stop the scan from reaching it.
	// Deliberately past 1 MiB as well, so this stays a test of "no line length
	// limit" rather than of some particular larger buffer size.
	longOptions := "rw,lowerdir=" + strings.Repeat("/var/lib/lxd/storage-pools/default/images/deadbeef/rootfs:", 40000)
	require.Greater(t, len(longOptions), 1024*1024)

	// Appending a digit keeps this distinct from dir's own mount ID.
	unrelatedID := mountID + "0"

	mountinfo := "" +
		unrelatedID + " 25 0:11 / /some/unrelated/overlay rw,relatime shared:1 - overlay overlay " + longOptions + "\n" +
		mountID + " 25 0:58 / /dev/lxd rw,relatime shared:32 - tmpfs tmpfs rw,size=1024k,mode=711\n"
	path := filepath.Join(t.TempDir(), "mountinfo")
	require.NoError(t, os.WriteFile(path, []byte(mountinfo), 0600))

	fields, err := GetMountinfo(path, dir)
	require.NoError(t, err)
	assert.Equal(t, "0:58", fields[2])
}

func TestGetMountinfoNoTrailingNewline(t *testing.T) {
	dir := t.TempDir()

	current, err := GetMountinfo("/proc/self/mountinfo", dir)
	require.NoError(t, err)
	mountID := current[0]

	// The matching entry is the last line and has no trailing newline, so it is
	// only seen if the final short read is examined rather than discarded.
	mountinfo := mountID + " 25 0:58 / /dev/lxd rw,relatime shared:32 - tmpfs tmpfs rw,size=1024k,mode=711"
	path := filepath.Join(t.TempDir(), "mountinfo")
	require.NoError(t, os.WriteFile(path, []byte(mountinfo), 0600))

	fields, err := GetMountinfo(path, dir)
	require.NoError(t, err)
	assert.Equal(t, "0:58", fields[2])
}

func TestGetMountinfoMalformedLines(t *testing.T) {
	dir := t.TempDir()

	current, err := GetMountinfo("/proc/self/mountinfo", dir)
	require.NoError(t, err)
	mountID := current[0]

	mountinfo := "" +
		"garbage short line\n" +
		"\n" +
		mountID + " 25 0:58 / /dev/lxd rw,relatime shared:32 - tmpfs tmpfs rw,size=1024k,mode=711\n"
	path := filepath.Join(t.TempDir(), "mountinfo")
	require.NoError(t, os.WriteFile(path, []byte(mountinfo), 0600))

	fields, err := GetMountinfo(path, dir)
	require.NoError(t, err)
	assert.Equal(t, "0:58", fields[2])
}

// A "config" entry at the root of a container volume (which liblxc would load as "<lxcpath>/<name>/config")
// must be removed without following symlinks and without touching anything else.
func TestRemoveLXCConfigFile(t *testing.T) {
	t.Run("regular file", func(t *testing.T) {
		volPath := t.TempDir()
		configPath := filepath.Join(volPath, "config")
		rootfsFile := filepath.Join(volPath, "rootfs", "config")

		require.NoError(t, os.WriteFile(configPath, []byte("lxc.hook.pre-start = /bin/evil\n"), 0o600))
		require.NoError(t, os.MkdirAll(filepath.Dir(rootfsFile), 0o755))
		require.NoError(t, os.WriteFile(rootfsFile, []byte("keep"), 0o600))

		require.NoError(t, RemoveLXCConfigFile(volPath))
		assert.NoFileExists(t, configPath)
		assert.FileExists(t, rootfsFile)
	})

	t.Run("symlink", func(t *testing.T) {
		volPath := t.TempDir()
		target := filepath.Join(t.TempDir(), "target")

		require.NoError(t, os.WriteFile(target, []byte("host file"), 0o600))
		require.NoError(t, os.Symlink(target, filepath.Join(volPath, "config")))

		require.NoError(t, RemoveLXCConfigFile(volPath))
		assert.NoFileExists(t, filepath.Join(volPath, "config"))
		assert.FileExists(t, target)
	})

	t.Run("missing", func(t *testing.T) {
		require.NoError(t, RemoveLXCConfigFile(t.TempDir()))
	})
}

// TestSetMountNoSuidNoDev checks that the flags apply to a bind mount and the mounts below it, not to the source.
// Mounting needs root, for example in a user and mount namespace with `unshare -Urm`.
func TestSetMountNoSuidNoDev(t *testing.T) {
	if os.Geteuid() != 0 {
		t.Skip("Needs root to create mounts")
	}

	base := t.TempDir()
	src := filepath.Join(base, "src")
	dst := filepath.Join(base, "dst")
	require.NoError(t, os.Mkdir(src, 0o700))
	require.NoError(t, os.Mkdir(dst, 0o700))

	// A source filesystem with a second filesystem below it, as a recursive disk share has.
	require.NoError(t, unix.Mount("tmpfs", src, "tmpfs", 0, ""))
	t.Cleanup(func() { _ = unix.Unmount(src, unix.MNT_DETACH) })
	require.NoError(t, os.Mkdir(filepath.Join(src, "sub"), 0o700))
	require.NoError(t, unix.Mount("tmpfs", filepath.Join(src, "sub"), "tmpfs", 0, ""))

	// The host-side share mount is a recursive bind mount of the source.
	require.NoError(t, unix.Mount(src, dst, "none", unix.MS_BIND|unix.MS_REC, ""))
	t.Cleanup(func() { _ = unix.Unmount(dst, unix.MNT_DETACH) })

	require.NoError(t, SetMountNoSuidNoDev(dst))

	flags := func(path string) int64 {
		var st unix.Statfs_t
		require.NoError(t, unix.Statfs(path, &st))
		// Statfs_t.Flags is int32 on 32-bit targets such as armhf, so convert it explicitly.
		return int64(st.Flags)
	}

	for _, path := range []string{dst, filepath.Join(dst, "sub")} {
		assert.NotZero(t, flags(path)&unix.ST_NOSUID, "%q is not nosuid", path)
		assert.NotZero(t, flags(path)&unix.ST_NODEV, "%q is not nodev", path)
	}

	// The flags belong to the bind mount, so the source mount keeps its own.
	assert.Zero(t, flags(src)&unix.ST_NOSUID, "source mount became nosuid")
	assert.Zero(t, flags(src)&unix.ST_NODEV, "source mount became nodev")
}

func TestUnescapeMountinfoPath(t *testing.T) {
	tests := []struct {
		in   string
		want string
	}{
		{`/var/lib/lxd/devices/v1/disk.share.mnt`, `/var/lib/lxd/devices/v1/disk.share.mnt`},
		{`/mnt/a\040b`, `/mnt/a b`},
		{`/mnt/tab\011x`, "/mnt/tab\tx"},
		{`/mnt/nl\012x`, "/mnt/nl\nx"},
		{`/mnt/back\134slash`, `/mnt/back\slash`},
		{`/mnt/trailing\`, `/mnt/trailing\`},
		{`/mnt/short\04`, `/mnt/short\04`},
		{`/mnt/notoctal\09x`, `/mnt/notoctal\09x`},
		{`/mnt/toolarge\777`, `/mnt/toolarge\777`},
	}

	for _, tt := range tests {
		assert.Equal(t, tt.want, unescapeMountinfoPath(tt.in), tt.in)
	}
}

// TestIsMountPointSpacedBindMount checks bind mounts on the same filesystem whose paths have spaces.
// The device numbers are equal, so only the mountinfo entry can tell that the path is a mount point.
// The kernel escapes ASCII whitespace in mountinfo but leaves other Unicode whitespace as it is.
// Mounting needs root, for example in a user and mount namespace with `unshare -Urm`.
func TestIsMountPointSpacedBindMount(t *testing.T) {
	if os.Geteuid() != 0 {
		t.Skip("Needs root to create mounts")
	}

	for _, name := range []string{"dst dir", "dst\ttab", "dst\u2003em space", "dst\u00a0no-break space"} {
		t.Run(name, func(t *testing.T) {
			base := filepath.Join(t.TempDir(), "with space")
			require.NoError(t, os.Mkdir(base, 0o700))

			src := filepath.Join(base, "src dir")
			dst := filepath.Join(base, name)
			require.NoError(t, os.Mkdir(src, 0o700))
			require.NoError(t, os.Mkdir(dst, 0o700))

			require.NoError(t, unix.Mount(src, dst, "none", unix.MS_BIND, ""))
			t.Cleanup(func() { _ = unix.Unmount(dst, unix.MNT_DETACH) })

			assert.True(t, IsMountPoint(dst), "bind mount at %q is not detected", dst)
			assert.False(t, IsMountPoint(src), "bind source is not a mount point")
		})
	}
}

// TestSetMountNoSuidNoDevFallback checks the bind remount that runs when the kernel has no mount_setattr.
// Mounting needs root, for example in a user and mount namespace with `unshare -Urm`.
func TestSetMountNoSuidNoDevFallback(t *testing.T) {
	if os.Geteuid() != 0 {
		t.Skip("Needs root to create mounts")
	}

	origMountSetattr := mountSetattr
	mountSetattr = func(int, string, uint, *unix.MountAttr) error { return unix.ENOSYS }
	t.Cleanup(func() { mountSetattr = origMountSetattr })

	base := t.TempDir()
	src := filepath.Join(base, "src")
	dst := filepath.Join(base, "dst")
	require.NoError(t, os.Mkdir(src, 0o700))
	require.NoError(t, os.Mkdir(dst, 0o700))

	require.NoError(t, unix.Mount("tmpfs", src, "tmpfs", 0, ""))
	t.Cleanup(func() { _ = unix.Unmount(src, unix.MNT_DETACH) })
	require.NoError(t, os.Mkdir(filepath.Join(src, "sub"), 0o700))
	require.NoError(t, unix.Mount("tmpfs", filepath.Join(src, "sub"), "tmpfs", 0, ""))

	// A read-only and noexec recursive bind mount, as a read-only disk share can have.
	require.NoError(t, unix.Mount(src, dst, "none", unix.MS_BIND|unix.MS_REC, ""))
	t.Cleanup(func() { _ = unix.Unmount(dst, unix.MNT_DETACH) })
	require.NoError(t, unix.Mount("", dst, "", unix.MS_BIND|unix.MS_REMOUNT|unix.MS_RDONLY|unix.MS_NOEXEC, ""))

	require.NoError(t, SetMountNoSuidNoDev(dst))

	flags := func(path string) int64 {
		var st unix.Statfs_t
		require.NoError(t, unix.Statfs(path, &st))
		return int64(st.Flags)
	}

	for _, flag := range []int64{unix.ST_NOSUID, unix.ST_NODEV, unix.ST_RDONLY, unix.ST_NOEXEC} {
		assert.NotZero(t, flags(dst)&flag, "%q misses flag 0x%x", dst, flag)
	}

	// The remount does not reach the mounts below the share.
	assert.Zero(t, flags(filepath.Join(dst, "sub"))&unix.ST_NOSUID, "submount became nosuid")

	// The flags belong to the bind mount, so the source mount keeps its own.
	assert.Zero(t, flags(src)&unix.ST_NOSUID, "source mount became nosuid")
	assert.Zero(t, flags(src)&unix.ST_RDONLY, "source mount became read-only")
}
