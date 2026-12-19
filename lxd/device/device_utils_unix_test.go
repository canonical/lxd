package device

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	deviceConfig "github.com/canonical/lxd/lxd/device/config"
	"github.com/canonical/lxd/lxd/state"
	"github.com/canonical/lxd/lxd/sys"
)

var unixDeviceFileTests = []struct {
	name       string
	files      []string
	deviceName string
	optPrefix  string
	ourFile    string
	ourTarget  string
}{
	{
		name:       "Device name prefix of another device",
		files:      []string{"unix.foo1.dev-foo1", "unix.foo13.dev-foo13"},
		deviceName: "foo1",
		ourFile:    "unix.foo1.dev-foo1",
		ourTarget:  "dev/foo1",
	},
	{
		name:       "Specific path prefix of another path",
		files:      []string{"unix.hp.dev-ttyACM2", "unix.hp.dev-ttyACM28"},
		deviceName: "hp",
		optPrefix:  "dev/ttyACM2",
		ourFile:    "unix.hp.dev-ttyACM2",
		ourTarget:  "dev/ttyACM2",
	},
	{
		name:       "Path with a dot",
		files:      []string{"unix.foo.dev-foo.bar", "unix.other.dev-baz"},
		deviceName: "foo",
		ourFile:    "unix.foo.dev-foo.bar",
		ourTarget:  "dev/foo.bar",
	},
	{
		name:       "Path with a dot and another path with the same extension",
		files:      []string{"unix.foo.dev-a.x", "unix.other.dev-b.x"},
		deviceName: "foo",
		ourFile:    "unix.foo.dev-a.x",
		ourTarget:  "dev/a.x",
	},
	{
		name:       "Another path ending with a dot and our path",
		files:      []string{"unix.foo.dev-ttyS0", "unix.bar.tmp-x.dev-ttyS0"},
		deviceName: "foo",
		ourFile:    "unix.foo.dev-ttyS0",
		ourTarget:  "dev/ttyS0",
	},
	{
		name:       "Device name with a dot",
		files:      []string{"unix.foo+bar.dev-baz", "unix.foo.dev-qux"},
		deviceName: "foo.bar",
		ourFile:    "unix.foo+bar.dev-baz",
		ourTarget:  "dev/baz",
	},
	{
		name:       "Device name with a dot in a file named before dots were written as plus",
		files:      []string{"unix.foo.bar.dev-baz", "unix.other.dev-qux"},
		deviceName: "foo.bar",
		ourFile:    "unix.foo.bar.dev-baz",
		ourTarget:  "dev/baz",
	},
}

func TestUnixValidOctalFileMode(t *testing.T) {
	for _, value := range []string{"", "0660", "660", "7777"} {
		assert.NoError(t, unixValidOctalFileMode(value), "Mode %q", value)
	}

	// File type bits, such as those of a block device, cannot be set through the mode.
	for _, value := range []string{"060660", "020660", "10000", "abc"} {
		assert.Error(t, unixValidOctalFileMode(value), "Mode %q", value)
	}
}

func TestUnixDeviceRemove(t *testing.T) {
	for _, tt := range unixDeviceFileTests {
		t.Run(tt.name, func(t *testing.T) {
			devicesPath := t.TempDir()
			for _, file := range tt.files {
				err := os.Symlink("/dev/null", filepath.Join(devicesPath, file))
				require.NoError(t, err)
			}

			runConf := deviceConfig.RunConfig{}
			err := unixDeviceRemove(devicesPath, "unix", tt.deviceName, tt.optPrefix, &runConf)
			require.NoError(t, err)

			assert.Equal(t, []deviceConfig.MountEntryItem{{TargetPath: tt.ourTarget}}, runConf.Mounts)
			assert.Len(t, runConf.CGroups, 1)
		})
	}
}

func TestUnixDeviceHasFile(t *testing.T) {
	for _, tt := range unixDeviceFileTests {
		t.Run(tt.name, func(t *testing.T) {
			devicesPath := t.TempDir()
			for _, file := range tt.files {
				err := os.WriteFile(filepath.Join(devicesPath, file), nil, 0600)
				require.NoError(t, err)
			}

			found, err := unixDeviceHasFile(devicesPath, "unix", tt.deviceName, tt.optPrefix)
			require.NoError(t, err)
			assert.True(t, found)

			// Another device on the same instance never set up this path.
			found, err = unixDeviceHasFile(devicesPath, "unix", "other", tt.optPrefix)
			require.NoError(t, err)
			assert.False(t, found)
		})
	}

	t.Run("Path not set up by the device", func(t *testing.T) {
		devicesPath := t.TempDir()
		err := os.WriteFile(filepath.Join(devicesPath, "unix.hp.dev-input-event3"), nil, 0600)
		require.NoError(t, err)

		found, err := unixDeviceHasFile(devicesPath, "unix", "hp", "dev/input/event4")
		require.NoError(t, err)
		assert.False(t, found)
	})

	t.Run("Missing devices directory", func(t *testing.T) {
		found, err := unixDeviceHasFile(filepath.Join(t.TempDir(), "missing"), "unix", "hp", "dev/input/event3")
		require.NoError(t, err)
		assert.False(t, found)
	})
}

func TestUnixDeviceDeleteFiles(t *testing.T) {
	s := &state.State{OS: &sys.OS{}}

	for _, tt := range unixDeviceFileTests {
		t.Run(tt.name, func(t *testing.T) {
			devicesPath := t.TempDir()
			for _, file := range tt.files {
				err := os.WriteFile(filepath.Join(devicesPath, file), nil, 0600)
				require.NoError(t, err)
			}

			err := unixDeviceDeleteFiles(s, devicesPath, "unix", tt.deviceName, tt.optPrefix)
			require.NoError(t, err)

			for _, file := range tt.files {
				_, err := os.Lstat(filepath.Join(devicesPath, file))
				if file == tt.ourFile {
					assert.ErrorIs(t, err, os.ErrNotExist)
				} else {
					assert.NoError(t, err)
				}
			}
		})
	}
}
