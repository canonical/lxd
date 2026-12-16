//go:build linux && cgo

package seccomp

import (
	"fmt"
	"os"
	"path/filepath"
	"testing"

	"golang.org/x/sys/unix"
)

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
