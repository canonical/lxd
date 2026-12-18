//go:build !armhf && !arm && !arm32

package cdi

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"tags.cncf.io/container-device-interface/specs-go"

	"github.com/canonical/lxd/shared"
)

func TestFindSpecInCDICache(t *testing.T) {
	specDir := t.TempDir()
	specPath := filepath.Join(specDir, "nvidia.yaml")
	spec := specs.Spec{
		Version: "0.5.0",
		Kind:    "nvidia.com/gpu",
		Devices: []specs.Device{
			{
				Name: "0",
				ContainerEdits: specs.ContainerEdits{
					DeviceNodes: []*specs.DeviceNode{
						{
							Path:        "/dev/null",
							HostPath:    "/dev/null",
							Major:       1,
							Minor:       3,
							Permissions: "rwm",
						},
					},
				},
			},
		},
	}

	specJSON, err := json.Marshal(spec)
	require.NoError(t, err)

	err = os.WriteFile(specPath, specJSON, 0644)
	require.NoError(t, err)

	found, err := findSpecInCDICache(ID{Vendor: NVIDIA, Class: GPU, Name: "0"}, specDir)
	require.NoError(t, err)
	require.NotNil(t, found)
	assert.Equal(t, spec.Kind, found.Kind)
	assert.Equal(t, spec.Devices[0].Name, found.Devices[0].Name)

	found, err = findSpecInCDICache(ID{Vendor: NVIDIA, Class: GPU, Name: "1"}, specDir)
	require.NoError(t, err)
	assert.Nil(t, found)

	// Without explicit directories, findSpecInCDICache must not fall back to default host directories.
	found, err = findSpecInCDICache(ID{Vendor: NVIDIA, Class: GPU, Name: "0"})
	require.NoError(t, err)
	assert.Nil(t, found)

	// Malformed specs must return an error instead of silently falling back to spec generation.
	brokenDir := t.TempDir()
	brokenPath := filepath.Join(brokenDir, "broken.json")
	err = os.WriteFile(brokenPath, []byte("{invalid"), 0644)
	require.NoError(t, err)

	found, err = findSpecInCDICache(ID{Vendor: NVIDIA, Class: GPU, Name: "0"}, brokenDir)
	require.Error(t, err)
	assert.Nil(t, found)
	assert.Contains(t, err.Error(), brokenPath)
}

func TestTestCDISpecDirs(t *testing.T) {
	t.Setenv(cdiTestSpecDirsEnv, "")
	assert.Nil(t, testCDISpecDirs())

	t.Setenv(cdiTestSpecDirsEnv, " : : ")
	assert.Empty(t, testCDISpecDirs())

	t.Setenv("SNAP", "/snap/lxd/current")
	t.Setenv("SNAP_NAME", "lxd")

	rawDirs := []string{"/tmp/cdi-a", "/tmp/cdi-b"}
	t.Setenv(cdiTestSpecDirsEnv, strings.Join([]string{"", rawDirs[0], " ", rawDirs[1], ""}, string(os.PathListSeparator)))

	dirs := testCDISpecDirs()
	require.Len(t, dirs, len(rawDirs))
	for i, specDir := range rawDirs {
		assert.Equal(t, shared.HostPathFollow(specDir), dirs[i])
	}
}
