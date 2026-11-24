package filesystem

import (
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"golang.org/x/sys/unix"

	"github.com/canonical/lxd/shared/osroot"
)

const plantName = "target"

// plantFunc plants an entry named plantName inside dir.
type plantFunc func(t *testing.T, dir string)

func plantRegular(data string) plantFunc {
	return func(t *testing.T, dir string) {
		require.NoError(t, os.WriteFile(filepath.Join(dir, plantName), []byte(data), 0600))
	}
}

func plantFIFO(t *testing.T, dir string) {
	require.NoError(t, unix.Mkfifo(filepath.Join(dir, plantName), 0600))
}

func plantDir(t *testing.T, dir string) {
	require.NoError(t, os.Mkdir(filepath.Join(dir, plantName), 0700))
}

func plantCharDevice(t *testing.T, dir string) {
	if os.Geteuid() != 0 {
		t.Skip("Creating device nodes requires root")
	}

	require.NoError(t, unix.Mknod(filepath.Join(dir, plantName), unix.S_IFCHR|0600, int(unix.Mkdev(1, 3))))
}

func plantSymlink(dest string) plantFunc {
	return func(t *testing.T, dir string) {
		require.NoError(t, os.Symlink(dest, filepath.Join(dir, plantName)))
	}
}

// plantSymlinkInRoot plants the given entry as "real" inside dir and a relative symlink plantName pointing to it.
func plantSymlinkInRoot(plant plantFunc) plantFunc {
	return func(t *testing.T, dir string) {
		sub := t.TempDir()
		plant(t, sub)
		require.NoError(t, os.Rename(filepath.Join(sub, plantName), filepath.Join(dir, "real")))
		require.NoError(t, os.Symlink("real", filepath.Join(dir, plantName)))
	}
}

// withTimeout runs fn and fails the test if it does not return in time (e.g. blocking on a FIFO).
func withTimeout(t *testing.T, fn func()) {
	t.Helper()

	done := make(chan struct{})
	go func() {
		defer close(done)
		fn()
	}()

	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("Call blocked, likely opened a FIFO")
	}
}

func openTestRoot(t *testing.T, plant plantFunc) (*osroot.Root, string) {
	t.Helper()

	dir := t.TempDir()
	if plant != nil {
		plant(t, dir)
	}

	root, err := osroot.OpenRoot(dir)
	require.NoError(t, err)
	t.Cleanup(func() { _ = root.Close() })

	return root, dir
}

func TestOpenRegularFileInRoot(t *testing.T) {
	outside := t.TempDir()
	secret := filepath.Join(outside, "secret")
	require.NoError(t, os.WriteFile(secret, []byte("secret"), 0600))
	missingOutside := filepath.Join(outside, "new")

	tests := []struct {
		name     string
		plant    plantFunc
		flag     int
		wantErr  bool
		errIs    error
		wantData string
	}{
		{name: "Existing regular file", plant: plantRegular("data"), flag: os.O_RDONLY, wantData: "data"},
		{name: "Existing regular file truncate", plant: plantRegular("data"), flag: os.O_WRONLY | os.O_TRUNC},
		{name: "Missing without O_CREATE", flag: os.O_RDONLY, wantErr: true, errIs: fs.ErrNotExist},
		{name: "Missing with O_CREATE", flag: os.O_WRONLY | os.O_CREATE},
		{name: "FIFO", plant: plantFIFO, flag: os.O_RDONLY | syscall.O_NONBLOCK, wantErr: true},
		{name: "FIFO with O_CREATE", plant: plantFIFO, flag: os.O_WRONLY | os.O_CREATE | syscall.O_NONBLOCK, wantErr: true},
		{name: "Directory", plant: plantDir, flag: os.O_RDONLY, wantErr: true},
		{name: "Char device", plant: plantCharDevice, flag: os.O_RDONLY, wantErr: true},
		{name: "Symlink to regular file in root", plant: plantSymlinkInRoot(plantRegular("data")), flag: os.O_RDONLY, wantData: "data"},
		{name: "Symlink to FIFO in root", plant: plantSymlinkInRoot(plantFIFO), flag: os.O_RDONLY | syscall.O_NONBLOCK, wantErr: true},
		{name: "Symlink escaping root", plant: plantSymlink(secret), flag: os.O_RDONLY, wantErr: true},
		{name: "Dangling symlink escaping root with O_CREATE", plant: plantSymlink(missingOutside), flag: os.O_WRONLY | os.O_CREATE, wantErr: true},
		{name: "Symlink to /dev/null", plant: plantSymlink("/dev/null"), flag: os.O_RDONLY, wantErr: true},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			root, dir := openTestRoot(t, tc.plant)

			f, err := OpenRegularFileInRoot(root, plantName, tc.flag, 0600)
			if tc.wantErr {
				assert.Error(t, err)
				assert.Nil(t, f)
				if tc.errIs != nil {
					assert.ErrorIs(t, err, tc.errIs)
				}

				if f != nil {
					_ = f.Close()
				}

				// Nothing must have been created or changed outside of the root.
				assert.NoFileExists(t, missingOutside)
				data, err := os.ReadFile(secret)
				require.NoError(t, err)
				assert.Equal(t, "secret", string(data))
				return
			}

			require.NoError(t, err)
			defer func() { _ = f.Close() }()

			info, err := f.Stat()
			require.NoError(t, err)
			assert.True(t, info.Mode().IsRegular())

			if tc.wantData != "" {
				data := make([]byte, len(tc.wantData)+1)
				n, _ := f.Read(data)
				assert.Equal(t, tc.wantData, string(data[:n]))
			}

			assert.FileExists(t, filepath.Join(dir, plantName))
		})
	}
}

func TestReadRegularFileInRoot(t *testing.T) {
	outside := t.TempDir()
	secret := filepath.Join(outside, "secret")
	require.NoError(t, os.WriteFile(secret, []byte("secret"), 0600))

	tests := []struct {
		name     string
		plant    plantFunc
		wantErr  bool
		errIs    error
		wantData string
	}{
		{name: "Regular file", plant: plantRegular("data"), wantData: "data"},
		{name: "Empty regular file", plant: plantRegular(""), wantData: ""},
		{name: "Regular file at size limit", plant: plantRegular(strings.Repeat("a", maxRegularFileBytes)), wantData: strings.Repeat("a", maxRegularFileBytes)},
		{name: "Regular file exceeding size limit", plant: plantRegular(strings.Repeat("a", maxRegularFileBytes+1)), wantErr: true},
		{name: "Missing", wantErr: true, errIs: fs.ErrNotExist},
		{name: "FIFO", plant: plantFIFO, wantErr: true},
		{name: "Directory", plant: plantDir, wantErr: true},
		{name: "Char device", plant: plantCharDevice, wantErr: true},
		{name: "Symlink to regular file in root", plant: plantSymlinkInRoot(plantRegular("data")), wantData: "data"},
		{name: "Symlink escaping root", plant: plantSymlink(secret), wantErr: true},
		{name: "Symlink to /dev/null", plant: plantSymlink("/dev/null"), wantErr: true},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			root, dir := openTestRoot(t, tc.plant)

			var data []byte
			var err error
			withTimeout(t, func() {
				data, err = ReadRegularFileInRoot(root, plantName)
			})

			if tc.wantErr {
				assert.Error(t, err)
				assert.Nil(t, data)
				if tc.errIs != nil {
					assert.ErrorIs(t, err, tc.errIs)
				}

				if tc.plant == nil {
					// Reading must never create the file.
					assert.NoFileExists(t, filepath.Join(dir, plantName))
				}

				return
			}

			require.NoError(t, err)
			assert.Equal(t, tc.wantData, string(data))
		})
	}
}

func TestWriteRegularFileInRoot(t *testing.T) {
	oldUmask := unix.Umask(0)
	t.Cleanup(func() { unix.Umask(oldUmask) })

	outside := t.TempDir()
	secret := filepath.Join(outside, "secret")
	require.NoError(t, os.WriteFile(secret, []byte("secret"), 0600))
	missingOutside := filepath.Join(outside, "new")

	tests := []struct {
		name    string
		plant   plantFunc
		wantErr bool
		// Path relative to the root where the written data is expected to end up.
		wantFile string
		// Whether the planted entry must remain a FIFO after a failed write.
		wantFIFO bool
	}{
		{name: "Missing file is created", wantFile: plantName},
		{name: "Existing longer file is truncated", plant: plantRegular("much longer existing content"), wantFile: plantName},
		{name: "FIFO", plant: plantFIFO, wantErr: true, wantFIFO: true},
		{name: "Directory", plant: plantDir, wantErr: true},
		{name: "Char device", plant: plantCharDevice, wantErr: true},
		{name: "Symlink to regular file in root", plant: plantSymlinkInRoot(plantRegular("old")), wantFile: "real"},
		{name: "Symlink escaping root", plant: plantSymlink(secret), wantErr: true},
		{name: "Dangling symlink escaping root", plant: plantSymlink(missingOutside), wantErr: true},
		{name: "Symlink to /dev/null", plant: plantSymlink("/dev/null"), wantErr: true},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			root, dir := openTestRoot(t, tc.plant)

			var err error
			withTimeout(t, func() {
				err = WriteRegularFileInRoot(root, plantName, []byte("new"), 0640)
			})

			if tc.wantErr {
				assert.Error(t, err)

				// Nothing must have been created or changed outside of the root.
				assert.NoFileExists(t, missingOutside)
				data, err := os.ReadFile(secret)
				require.NoError(t, err)
				assert.Equal(t, "secret", string(data))

				if tc.wantFIFO {
					info, err := os.Lstat(filepath.Join(dir, plantName))
					require.NoError(t, err)
					assert.Equal(t, fs.ModeNamedPipe, info.Mode().Type())
				}

				return
			}

			require.NoError(t, err)

			path := filepath.Join(dir, tc.wantFile)
			data, err := os.ReadFile(path)
			require.NoError(t, err)
			assert.Equal(t, "new", string(data))

			info, err := os.Stat(path)
			require.NoError(t, err)
			assert.True(t, info.Mode().IsRegular())

			if tc.plant == nil {
				// Permissions only apply on creation.
				assert.Equal(t, os.FileMode(0640), info.Mode().Perm())
			}
		})
	}
}

func TestOpenAndReadRegularFileNoFollowInRoot(t *testing.T) {
	outside := t.TempDir()
	secret := filepath.Join(outside, "secret")
	require.NoError(t, os.WriteFile(secret, []byte("secret"), 0600))

	tests := []struct {
		name        string
		plant       plantFunc
		wantErr     bool
		errIs       error
		errContains string
		wantData    string
	}{
		{name: "Regular file", plant: plantRegular("hello"), wantData: "hello"},
		{name: "Regular file at size limit", plant: plantRegular(strings.Repeat("a", maxRegularFileBytes)), wantData: strings.Repeat("a", maxRegularFileBytes)},
		{name: "Regular file exceeding size limit", plant: plantRegular(strings.Repeat("a", maxRegularFileBytes+1)), wantErr: true},
		{name: "Missing", wantErr: true, errIs: fs.ErrNotExist},
		{name: "FIFO", plant: plantFIFO, wantErr: true},
		{name: "Directory", plant: plantDir, wantErr: true},
		{name: "Char device", plant: plantCharDevice, wantErr: true},
		{name: "Symlink to regular file in root", plant: plantSymlinkInRoot(plantRegular("hello")), wantErr: true, errContains: "not a regular file"},
		{name: "Dangling symlink in root", plant: plantSymlink("missing-in-root"), wantErr: true, errContains: "not a regular file"},
		{name: "Symlink escaping root", plant: plantSymlink(secret), wantErr: true, errContains: "path escapes from parent"},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			root, _ := openTestRoot(t, tc.plant)

			var data []byte
			var err error
			withTimeout(t, func() {
				data, err = ReadRegularFileNoFollowInRoot(root, plantName)
			})

			if tc.wantErr {
				assert.Error(t, err)
				assert.Nil(t, data)
				if tc.errIs != nil {
					assert.ErrorIs(t, err, tc.errIs)
				}

				if tc.errContains != "" {
					assert.Contains(t, err.Error(), tc.errContains)
				}

				return
			}

			require.NoError(t, err)
			assert.Equal(t, tc.wantData, string(data))
		})
	}
}

func TestWriteFileExclusiveInRoot(t *testing.T) {
	oldUmask := unix.Umask(0)
	t.Cleanup(func() { unix.Umask(oldUmask) })

	outside := t.TempDir()
	secret := filepath.Join(outside, "secret")
	require.NoError(t, os.WriteFile(secret, []byte("secret"), 0600))

	t.Run("breaks hard link and replaces regular file", func(t *testing.T) {
		dir := t.TempDir()
		victim := filepath.Join(dir, "victim")
		require.NoError(t, os.WriteFile(victim, []byte("original"), 0600))
		require.NoError(t, os.Link(victim, filepath.Join(dir, "hardlink")))

		root, err := osroot.OpenRoot(dir)
		require.NoError(t, err)

		defer func() { _ = root.Close() }()

		for _, name := range []string{"hardlink", "fresh"} {
			err = WriteFileExclusiveInRoot(root, name, []byte("updated-"+name), 0400)
			require.NoError(t, err, name)

			info, err := root.Lstat(name)
			require.NoError(t, err, name)
			assert.True(t, info.Mode().IsRegular(), name)
			assert.Equal(t, os.FileMode(0400), info.Mode().Perm(), name)

			got, err := ReadRegularFileNoFollowInRoot(root, name)
			require.NoError(t, err, name)
			assert.Equal(t, []byte("updated-"+name), got, name)
		}

		// Confirm the hard-linked victim file was untouched.
		victimData, err := os.ReadFile(victim)
		require.NoError(t, err)
		assert.Equal(t, []byte("original"), victimData)
	})

	t.Run("rejects symlinks and special files", func(t *testing.T) {
		tests := []struct {
			name        string
			plant       plantFunc
			errContains string
		}{
			{name: "FIFO", plant: plantFIFO, errContains: "not a regular file"},
			{name: "Directory", plant: plantDir, errContains: "not a regular file"},
			{name: "Char device", plant: plantCharDevice, errContains: "not a regular file"},
			{name: "Symlink to regular file in root", plant: plantSymlinkInRoot(plantRegular("old")), errContains: "not a regular file"},
			{name: "Dangling symlink in root", plant: plantSymlink("missing-in-root"), errContains: "not a regular file"},
			{name: "Symlink escaping root", plant: plantSymlink(secret), errContains: "path escapes from parent"},
		}

		for _, tc := range tests {
			t.Run(tc.name, func(t *testing.T) {
				root, _ := openTestRoot(t, tc.plant)

				var err error
				withTimeout(t, func() {
					err = WriteFileExclusiveInRoot(root, plantName, []byte("new"), 0400)
				})

				require.Error(t, err)
				require.Contains(t, err.Error(), tc.errContains)

				data, readErr := os.ReadFile(secret)
				require.NoError(t, readErr)
				assert.Equal(t, "secret", string(data))
			})
		}
	})
}
