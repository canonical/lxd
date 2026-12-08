//go:build linux && cgo

package seccomp

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"golang.org/x/sys/unix"

	"github.com/canonical/lxd/lxd/cgroup"
	deviceConfig "github.com/canonical/lxd/lxd/device/config"
	"github.com/canonical/lxd/lxd/idmap"
	"github.com/canonical/lxd/shared/api"
)

type idmapCall struct {
	path   string
	fstype string
}

type mockInstance struct {
	expandedConfig map[string]string
	idmapSet       *idmap.IdmapSet
	diskIdmap      *idmap.IdmapSet
	idmapResult    idmap.IdmapStorageType
	idmapCalls     []idmapCall
}

func (m *mockInstance) Name() string                           { return "check-unit" }
func (m *mockInstance) Project() api.Project                   { return api.Project{Name: "default"} }
func (m *mockInstance) ExpandedConfig() map[string]string      { return m.expandedConfig }
func (m *mockInstance) IsPrivileged() bool                     { return false }
func (m *mockInstance) Architecture() int                      { return 0 }
func (m *mockInstance) OpenRootfs() (*os.Root, error)          { return nil, nil }
func (m *mockInstance) CGroup() (*cgroup.CGroup, error)        { return nil, nil }
func (m *mockInstance) CurrentIdmap() (*idmap.IdmapSet, error) { return m.idmapSet, nil }
func (m *mockInstance) DiskIdmap() (*idmap.IdmapSet, error)    { return m.diskIdmap, nil }
func (m *mockInstance) IdmappedStorage(path string, fstype string) idmap.IdmapStorageType {
	m.idmapCalls = append(m.idmapCalls, idmapCall{path: path, fstype: fstype})
	if m.idmapResult != "" {
		return m.idmapResult
	}

	return idmap.IdmapStorageNone
}

func (m *mockInstance) InsertSeccompUnixDevice(prefix string, mDev deviceConfig.Device, pid int, validate func() error) error {
	return nil
}

func TestInstanceNeedsPolicy(t *testing.T) {
	tests := []struct {
		name     string
		config   map[string]string
		expected bool
	}{
		{
			name:     "empty config -> needs policy (default deny)",
			config:   map[string]string{},
			expected: true,
		},
		{
			name: "explicitly disable default deny",
			config: map[string]string{
				"security.syscalls.deny_default": "false",
			},
			expected: false,
		},
		{
			name: "raw seccomp",
			config: map[string]string{
				"raw.seccomp": "some policy",
			},
			expected: true,
		},
		{
			name: "security.syscalls.allow",
			config: map[string]string{
				"security.syscalls.allow": "xxx",
			},
			expected: true,
		},
		{
			name: "security.syscalls.deny",
			config: map[string]string{
				"security.syscalls.deny": "xxx",
			},
			expected: true,
		},
		{
			name: "security.syscalls.deny_compat",
			config: map[string]string{
				"security.syscalls.deny_compat": "true",
			},
			expected: true,
		},
		{
			name: "security.syscalls.intercept.mknod",
			config: map[string]string{
				"security.syscalls.intercept.mknod": "true",
			},
			expected: true,
		},
		{
			name: "security.syscalls.deny_default false but mknod intercept",
			config: map[string]string{
				"security.syscalls.deny_default":    "false",
				"security.syscalls.intercept.mknod": "true",
			},
			expected: true,
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			m := &mockInstance{expandedConfig: tc.config}
			if InstanceNeedsPolicy(m) != tc.expected {
				t.Errorf("Expected %v, got %v", tc.expected, InstanceNeedsPolicy(m))
			}
		})
	}
}

func TestTaskIDs(t *testing.T) {
	pid := os.Getpid()
	uid, gid, _, _, err := TaskIDs(pid)
	if err != nil {
		t.Fatalf("TaskIDs failed: %v", err)
	}

	euid := int64(os.Geteuid())
	egid := int64(os.Getegid())

	if uid != euid {
		t.Errorf("Expected UID %d, got %d", euid, uid)
	}

	if gid != egid {
		t.Errorf("Expected GID %d, got %d", egid, gid)
	}
}

func TestTaskIDsFromStatus(t *testing.T) {
	tests := []struct {
		name      string
		status    string
		wantUID   int64
		wantGID   int64
		wantFsUID int64
		wantFsGID int64
		wantError bool
	}{
		{
			name: "typical status with distinct real/effective/saved/fs ids",
			status: "Name:\tbash\n" +
				"Uid:\t1000\t1001\t1002\t1003\n" +
				"Gid:\t2000\t2001\t2002\t2003\n" +
				"CapEff:\t0000000000000000\n",
			wantUID:   1001,
			wantGID:   2001,
			wantFsUID: 1003,
			wantFsGID: 2003,
		},
		{
			name:      "root ids",
			status:    "Uid:\t0\t0\t0\t0\nGid:\t0\t0\t0\t0\n",
			wantUID:   0,
			wantGID:   0,
			wantFsUID: 0,
			wantFsGID: 0,
		},
		{
			name:      "non-numeric uid",
			status:    "Uid:\tx\tx\tx\tx\nGid:\t0\t0\t0\t0\n",
			wantError: true,
		},
		{
			name:      "truncated uid line",
			status:    "Uid:\t0\t0\nGid:\t0\t0\t0\t0\n",
			wantError: true,
		},
		{
			name:      "missing uid line",
			status:    "Name:\tsh\nGid:\t0\t0\t0\t0\n",
			wantError: true,
		},
		{
			name:      "missing gid line",
			status:    "Name:\tsh\nUid:\t0\t0\t0\t0\n",
			wantError: true,
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			uid, gid, fsuid, fsgid, err := taskIDsFromStatus([]byte(tc.status))
			if tc.wantError {
				if err == nil {
					t.Fatalf("expected error but got nil")
				}

				return
			}

			if err != nil {
				t.Fatalf("unexpected error: %v", err)
			}

			if uid != tc.wantUID || gid != tc.wantGID || fsuid != tc.wantFsUID || fsgid != tc.wantFsGID {
				t.Errorf("got uid=%d gid=%d fsuid=%d fsgid=%d, want uid=%d gid=%d fsuid=%d fsgid=%d",
					uid, gid, fsuid, fsgid, tc.wantUID, tc.wantGID, tc.wantFsUID, tc.wantFsGID)
			}
		})
	}
}

func TestCapEffFromStatus(t *testing.T) {
	const capMknodBit = uint64(1) << unix.CAP_MKNOD

	tests := []struct {
		name      string
		status    string
		wantSet   uint64
		wantMknod bool
		wantError bool
	}{
		{
			name:      "full capability set has CAP_MKNOD",
			status:    "Name:\tsh\nCapEff:\t000001ffffffffff\n",
			wantSet:   0x000001ffffffffff,
			wantMknod: true,
		},
		{
			name:    "CAP_SYS_ADMIN alone lacks CAP_MKNOD",
			status:  "CapEff:\t0000000000200000\n",
			wantSet: 0x0000000000200000,
		},
		{
			name:    "empty effective set",
			status:  "CapEff:\t0000000000000000\n",
			wantSet: 0,
		},
		{
			name:      "missing CapEff line",
			status:    "Name:\tsh\nUid:\t0\t0\t0\t0\n",
			wantError: true,
		},
		{
			name:      "malformed CapEff line",
			status:    "CapEff:\n",
			wantError: true,
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			got, err := capEffFromStatus([]byte(tc.status))
			if tc.wantError {
				if err == nil {
					t.Fatalf("expected error but got nil")
				}

				return
			}

			if err != nil {
				t.Fatalf("unexpected error: %v", err)
			}

			if got != tc.wantSet {
				t.Errorf("got capability set %#x, want %#x", got, tc.wantSet)
			}

			gotMknod := got&capMknodBit != 0
			if gotMknod != tc.wantMknod {
				t.Errorf("got CAP_MKNOD set=%v in %#x, want %v", gotMknod, got, tc.wantMknod)
			}
		})
	}
}

// TestProcFdReaders checks the readers that go through a /proc/<pid> directory fd against
// this process.
func TestProcFdReaders(t *testing.T) {
	procFd, err := unix.Open("/proc/self", unix.O_RDONLY|unix.O_DIRECTORY|unix.O_CLOEXEC, 0)
	if err != nil {
		t.Fatalf("Failed opening /proc/self: %v", err)
	}

	defer func() { _ = unix.Close(procFd) }()

	uid, gid, _, _, err := taskIDsFromProcFd(procFd)
	if err != nil {
		t.Fatalf("taskIDsFromProcFd failed: %v", err)
	}

	if uid != int64(os.Geteuid()) || gid != int64(os.Getegid()) {
		t.Errorf("got uid=%d gid=%d, want uid=%d gid=%d", uid, gid, os.Geteuid(), os.Getegid())
	}

	status, err := os.ReadFile("/proc/self/status")
	if err != nil {
		t.Fatalf("Failed reading /proc/self/status: %v", err)
	}

	wantCapEff, err := capEffFromStatus(status)
	if err != nil {
		t.Fatalf("capEffFromStatus failed: %v", err)
	}

	capEff, err := capEffFromProcFd(procFd)
	if err != nil {
		t.Fatalf("capEffFromProcFd failed: %v", err)
	}

	if capEff != wantCapEff {
		t.Errorf("got capability set %#x, want %#x", capEff, wantCapEff)
	}

	_, err = readProcFdFile(procFd, "does-not-exist")
	if err == nil {
		t.Error("expected error reading a missing file but got nil")
	}
}

func TestMountHandleHugetlbfsArgs(t *testing.T) {
	// Typical unprivileged container idmap: uid/gid 0-65535 in the namespace => 100000-165535 on the host.
	idmapSet := &idmap.IdmapSet{Idmap: []idmap.IdmapEntry{
		{Isuid: true, Isgid: false, Nsid: 0, Hostid: 100000, Maprange: 65536},
		{Isuid: false, Isgid: true, Nsid: 0, Hostid: 100000, Maprange: 65536},
	}}

	tests := []struct {
		name     string
		fstype   string
		data     string
		idmapSet *idmap.IdmapSet
		nsuid    int64
		nsgid    int64
		wantData string
	}{
		{
			name:     "non-hugetlbfs fstype leaves data unchanged",
			fstype:   "ext4",
			data:     "uid=0",
			wantData: "uid=0",
		},
		{
			name:     "empty data uses nsuid and nsgid",
			fstype:   "hugetlbfs",
			nsuid:    100000,
			nsgid:    100000,
			wantData: "uid=100000,gid=100000",
		},
		{
			name:     "uid and gid are shifted into host namespace",
			fstype:   "hugetlbfs",
			data:     "uid=0,gid=0",
			idmapSet: idmapSet,
			nsuid:    100000,
			nsgid:    100000,
			wantData: "uid=100000,gid=100000",
		},
		{
			name:     "uid only - gid appended from nsgid",
			fstype:   "hugetlbfs",
			data:     "uid=0",
			idmapSet: idmapSet,
			nsuid:    100000,
			nsgid:    100001,
			wantData: "uid=100000,gid=100001",
		},
		{
			name:     "gid only - uid appended from nsuid",
			fstype:   "hugetlbfs",
			data:     "gid=0",
			idmapSet: idmapSet,
			nsuid:    100001,
			nsgid:    100000,
			wantData: "gid=100000,uid=100001",
		},
		{
			name:     "non-numeric uid value is passed through unchanged",
			fstype:   "hugetlbfs",
			data:     "uid=notanumber,gid=0",
			idmapSet: idmapSet,
			wantData: "uid=notanumber,gid=0",
		},
		{
			name:     "non-numeric gid value is passed through unchanged",
			fstype:   "hugetlbfs",
			data:     "gid=notanumber",
			idmapSet: idmapSet,
			wantData: "gid=notanumber",
		},
		{
			// uid outside the mapped range causes ShiftIntoNs to return -1.
			name:     "uid outside idmap range is passed through unchanged",
			fstype:   "hugetlbfs",
			data:     "uid=99999,gid=0",
			idmapSet: idmapSet,
			wantData: "uid=99999,gid=0",
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			m := &mockInstance{idmapSet: tc.idmapSet}
			args := &MountArgs{fstype: tc.fstype, data: tc.data}
			var s *Server
			err := s.mountHandleHugetlbfsArgs(m, args, tc.nsuid, tc.nsgid)
			if err != nil {
				t.Fatalf("unexpected error: %v", err)
			}

			if args.data != tc.wantData {
				t.Errorf("expected data %q, got %q", tc.wantData, args.data)
			}
		})
	}
}

func TestSyscallInterceptMountFilter(t *testing.T) {
	tests := []struct {
		name      string
		config    map[string]string
		wantMap   map[string]string
		wantError bool
	}{
		{
			name:    "disabled by default",
			config:  map[string]string{},
			wantMap: map[string]string{},
		},
		{
			name: "explicitly disabled",
			config: map[string]string{
				"security.syscalls.intercept.mount": "false",
			},
			wantMap: map[string]string{},
		},
		{
			name: "allowed filesystems only",
			config: map[string]string{
				"security.syscalls.intercept.mount":         "true",
				"security.syscalls.intercept.mount.allowed": "ext4,xfs",
			},
			wantMap: map[string]string{"ext4": "", "xfs": ""},
		},
		{
			name: "fuse mapping",
			config: map[string]string{
				"security.syscalls.intercept.mount":      "true",
				"security.syscalls.intercept.mount.fuse": "ext4=/usr/bin/fuse2fs",
			},
			wantMap: map[string]string{"ext4": "/usr/bin/fuse2fs"},
		},
		{
			// strings.Cut splits on the first '=' only, so a fuse binary
			// path containing '=' is accepted. It won't work but that's a
			// configuration error.
			name: "fuse binary path with extra equals sign",
			config: map[string]string{
				"security.syscalls.intercept.mount":      "true",
				"security.syscalls.intercept.mount.fuse": "ext4=/usr/bin/fuse2fs=debug",
			},
			wantMap: map[string]string{"ext4": "/usr/bin/fuse2fs=debug"},
		},
		{
			name: "fuse entry missing equals sign returns error",
			config: map[string]string{
				"security.syscalls.intercept.mount":      "true",
				"security.syscalls.intercept.mount.fuse": "ext4",
			},
			wantError: true,
		},
		{
			name: "filesystem in both allowed and fuse returns error",
			config: map[string]string{
				"security.syscalls.intercept.mount":         "true",
				"security.syscalls.intercept.mount.fuse":    "ext4=/usr/bin/fuse2fs",
				"security.syscalls.intercept.mount.allowed": "ext4",
			},
			wantError: true,
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			got, err := SyscallInterceptMountFilter(tc.config)
			if tc.wantError {
				if err == nil {
					t.Errorf("expected error but got nil")
				}

				return
			}

			if err != nil {
				t.Fatalf("unexpected error: %v", err)
			}

			if len(got) != len(tc.wantMap) {
				t.Fatalf("expected map %v, got %v", tc.wantMap, got)
			}

			for k, v := range tc.wantMap {
				if got[k] != v {
					t.Errorf("expected fsMap[%q]=%q, got %q", k, v, got[k])
				}
			}
		})
	}
}

func TestMountFlagsToOpts(t *testing.T) {
	opts := mountFlagsToOpts(knownFlags)
	if opts != "ro,nosuid,nodev,noexec,sync,remount,mand,noatime,nodiratime,bind,strictatime,lazytime" {
		t.Fatal(fmt.Errorf("Mount options parsing failed with invalid option string: %s", opts))
	}

	opts = mountFlagsToOpts(knownFlagsRecursive)
	if opts != "ro,nosuid,nodev,noexec,sync,remount,mand,noatime,nodiratime,rbind,strictatime,lazytime" {
		t.Fatal(fmt.Errorf("Mount options parsing failed with invalid option string: %s", opts))
	}
}

func TestOpenMountSourceInDir(t *testing.T) {
	base := t.TempDir()
	outsideFile := filepath.Join(base, "outside")
	err := os.WriteFile(outsideFile, []byte("host"), 0600)
	if err != nil {
		t.Fatalf("Failed creating outside file: %v", err)
	}

	rootDir := filepath.Join(base, "root")
	devDir := filepath.Join(rootDir, "dev")
	err = os.MkdirAll(devDir, 0755)
	if err != nil {
		t.Fatalf("Failed creating root/dev: %v", err)
	}

	insideFile := filepath.Join(devDir, "sda")
	err = os.WriteFile(insideFile, []byte("guest"), 0600)
	if err != nil {
		t.Fatalf("Failed creating inside file: %v", err)
	}

	err = os.Symlink("../../outside", filepath.Join(devDir, "escape-link"))
	if err != nil {
		t.Fatalf("Failed creating escape symlink: %v", err)
	}

	err = os.Symlink("/dev/sda", filepath.Join(devDir, "abs-inside-link"))
	if err != nil {
		t.Fatalf("Failed creating inside absolute symlink: %v", err)
	}

	rootFd, err := unix.Open(rootDir, unix.O_RDONLY|unix.O_DIRECTORY|unix.O_CLOEXEC, 0)
	if err != nil {
		t.Fatalf("Failed opening rootDir: %v", err)
	}

	defer func() { _ = unix.Close(rootFd) }()

	cwdFd, err := unix.Open(devDir, unix.O_RDONLY|unix.O_DIRECTORY|unix.O_CLOEXEC, 0)
	if err != nil {
		t.Fatalf("Failed opening cwdDir: %v", err)
	}

	defer func() { _ = unix.Close(cwdFd) }()

	var insideStat unix.Stat_t
	err = unix.Stat(insideFile, &insideStat)
	if err != nil {
		t.Fatalf("Failed stating inside file: %v", err)
	}

	t.Run("empty source returns -1 without error", func(t *testing.T) {
		fd, err := openMountSourceInDir(rootFd, cwdFd, "")
		if err != nil || fd != -1 {
			t.Fatalf("got fd=%d err=%v, want -1, nil", fd, err)
		}
	})

	t.Run("absolute path inside root succeeds", func(t *testing.T) {
		fd, err := openMountSourceInDir(rootFd, cwdFd, "/dev/sda")
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}

		defer func() { _ = unix.Close(fd) }()

		var st unix.Stat_t
		err = unix.Fstat(fd, &st)
		if err != nil {
			t.Fatalf("Failed fstat on opened fd: %v", err)
		}

		if st.Ino != insideStat.Ino {
			t.Fatalf("opened inode %d, want %d", st.Ino, insideStat.Ino)
		}
	})

	t.Run("absolute symlink inside root stays confined", func(t *testing.T) {
		fd, err := openMountSourceInDir(rootFd, cwdFd, "/dev/abs-inside-link")
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}

		defer func() { _ = unix.Close(fd) }()

		var st unix.Stat_t
		err = unix.Fstat(fd, &st)
		if err != nil {
			t.Fatalf("Failed fstat on opened fd: %v", err)
		}

		if st.Ino != insideStat.Ino {
			t.Fatalf("opened inode %d, want %d", st.Ino, insideStat.Ino)
		}
	})

	t.Run("absolute dot-dot traversal cannot escape root", func(t *testing.T) {
		fd, err := openMountSourceInDir(rootFd, cwdFd, "/../../../outside")
		if err == nil {
			_ = unix.Close(fd)
			t.Fatal("expected error escaping root via dot-dot, got valid fd")
		}
	})

	t.Run("symlink escaping root is clamped inside root", func(t *testing.T) {
		fd, err := openMountSourceInDir(rootFd, cwdFd, "/dev/escape-link")
		if err == nil {
			_ = unix.Close(fd)
			t.Fatal("expected error following escaping symlink, got valid fd")
		}
	})

	t.Run("relative path inside cwd succeeds", func(t *testing.T) {
		fd, err := openMountSourceInDir(rootFd, cwdFd, "sda")
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}

		defer func() { _ = unix.Close(fd) }()

		var st unix.Stat_t
		err = unix.Fstat(fd, &st)
		if err != nil {
			t.Fatalf("Failed fstat on opened fd: %v", err)
		}

		if st.Ino != insideStat.Ino {
			t.Fatalf("opened inode %d, want %d", st.Ino, insideStat.Ino)
		}
	})

	t.Run("relative dot-dot escape is rejected", func(t *testing.T) {
		fd, err := openMountSourceInDir(rootFd, cwdFd, "../../outside")
		if err == nil {
			_ = unix.Close(fd)
			t.Fatal("expected error escaping cwd via relative dot-dot, got valid fd")
		}
	})
}

func TestResolveMountSyscallShift(t *testing.T) {
	procFd, err := unix.Open("/proc/self", unix.O_RDONLY|unix.O_DIRECTORY|unix.O_CLOEXEC, 0)
	if err != nil {
		t.Fatalf("Failed opening /proc/self: %v", err)
	}

	defer func() { _ = unix.Close(procFd) }()

	existingFile := filepath.Join(t.TempDir(), "devfile")
	err = os.WriteFile(existingFile, []byte("x"), 0600)
	if err != nil {
		t.Fatalf("Failed creating temp file: %v", err)
	}

	shiftConfig := map[string]string{
		"security.syscalls.intercept.mount":       "true",
		"security.syscalls.intercept.mount.shift": "true",
	}

	var s *Server

	t.Run("shift disabled skips probe", func(t *testing.T) {
		m := &mockInstance{
			expandedConfig: map[string]string{"security.syscalls.intercept.mount": "true"},
			idmapResult:    idmap.IdmapStorageIdmapped,
		}

		got, err := s.resolveMountSyscallShift(m, procFd, nil, existingFile, "ext4")
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}

		if got != idmap.IdmapStorageNone || len(m.idmapCalls) != 0 {
			t.Fatalf("got=%q calls=%v, want none and 0 calls", got, m.idmapCalls)
		}
	})

	t.Run("non-nil DiskIdmap skips probe", func(t *testing.T) {
		m := &mockInstance{
			expandedConfig: shiftConfig,
			diskIdmap:      &idmap.IdmapSet{},
			idmapResult:    idmap.IdmapStorageIdmapped,
		}

		got, err := s.resolveMountSyscallShift(m, procFd, nil, existingFile, "ext4")
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}

		if got != idmap.IdmapStorageNone || len(m.idmapCalls) != 0 {
			t.Fatalf("got=%q calls=%v, want none and 0 calls", got, m.idmapCalls)
		}
	})

	t.Run("stale notification aborts before probe", func(t *testing.T) {
		m := &mockInstance{
			expandedConfig: shiftConfig,
			idmapResult:    idmap.IdmapStorageIdmapped,
		}

		validate := func() error { return unix.ENOENT }
		got, err := s.resolveMountSyscallShift(m, procFd, validate, existingFile, "ext4")
		if !errors.Is(err, unix.ENOENT) {
			t.Fatalf("expected ENOENT, got err=%v", err)
		}

		if got != idmap.IdmapStorageNone || len(m.idmapCalls) != 0 {
			t.Fatalf("got=%q calls=%v, want none and 0 calls", got, m.idmapCalls)
		}
	})

	t.Run("existing source probes via /proc/self/fd with actual fstype", func(t *testing.T) {
		m := &mockInstance{
			expandedConfig: shiftConfig,
			idmapResult:    idmap.IdmapStorageIdmapped,
		}

		got, err := s.resolveMountSyscallShift(m, procFd, func() error { return nil }, existingFile, "ext4")
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}

		if got != idmap.IdmapStorageIdmapped {
			t.Fatalf("got=%q, want %q", got, idmap.IdmapStorageIdmapped)
		}

		if len(m.idmapCalls) != 1 {
			t.Fatalf("expected 1 IdmappedStorage call, got %d", len(m.idmapCalls))
		}

		call := m.idmapCalls[0]
		if !strings.HasPrefix(call.path, "/proc/self/fd/") {
			t.Errorf("expected /proc/self/fd/<fd> path, got %q", call.path)
		}

		if call.fstype != "ext4" {
			t.Errorf("expected fstype %q, got %q", "ext4", call.fstype)
		}
	})

	t.Run("missing path does not fall back to host path", func(t *testing.T) {
		m := &mockInstance{
			expandedConfig: shiftConfig,
			idmapResult:    idmap.IdmapStorageIdmapped,
		}

		got, err := s.resolveMountSyscallShift(m, procFd, func() error { return nil }, "/nonexistent-lxd-test-device", "ext4")
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}

		if got != idmap.IdmapStorageNone || len(m.idmapCalls) != 0 {
			t.Fatalf("got=%q calls=%v, want none and 0 calls", got, m.idmapCalls)
		}
	})

	t.Run("nodev label probes with empty path instead of host path", func(t *testing.T) {
		m := &mockInstance{
			expandedConfig: shiftConfig,
			idmapResult:    idmap.IdmapStorageIdmapped,
		}

		got, err := s.resolveMountSyscallShift(m, procFd, func() error { return nil }, "tmpfs-nonexistent-label", "tmpfs")
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}

		if got != idmap.IdmapStorageIdmapped {
			t.Fatalf("got=%q, want %q", got, idmap.IdmapStorageIdmapped)
		}

		if len(m.idmapCalls) != 1 {
			t.Fatalf("expected 1 IdmappedStorage call, got %d", len(m.idmapCalls))
		}

		if m.idmapCalls[0].path != "" || m.idmapCalls[0].fstype != "tmpfs" {
			t.Errorf("got call %+v, want {path:\"\" fstype:\"tmpfs\"}", m.idmapCalls[0])
		}
	})

	t.Run("missing bind mount source does not probe", func(t *testing.T) {
		m := &mockInstance{
			expandedConfig: shiftConfig,
			idmapResult:    idmap.IdmapStorageIdmapped,
		}

		got, err := s.resolveMountSyscallShift(m, procFd, func() error { return nil }, "nonexistent-bind-src", "none")
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}

		if got != idmap.IdmapStorageNone || len(m.idmapCalls) != 0 {
			t.Fatalf("got=%q calls=%v, want none and 0 calls", got, m.idmapCalls)
		}
	})
}
