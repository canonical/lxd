package project

import (
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/canonical/lxd/lxd/idmap"
	"github.com/canonical/lxd/shared/api"
)

func TestParseHostIDMapRange(t *testing.T) {
	for _, mode := range []string{"uid", "gid", "both"} {
		var isUID, isGID bool
		switch mode {
		case "uid":
			isUID = true
		case "gid":
			isGID = true
		case "both":
			isUID = true
			isGID = true
		}

		idmaps, err := parseHostIDMapRange(isUID, isGID, "foo")
		assert.NotErrorIs(t, err, nil)
		assert.Nil(t, idmaps)

		idmaps, err = parseHostIDMapRange(isUID, isGID, "1000")
		expected := []idmap.IdmapEntry{
			{
				Isuid:    isUID,
				Isgid:    isGID,
				Hostid:   1000,
				Maprange: 1,
				Nsid:     -1,
			},
		}

		assert.ErrorIs(t, err, nil)
		assert.Equal(t, idmaps, expected)

		idmaps, err = parseHostIDMapRange(isUID, isGID, "1000-1001")
		expected = []idmap.IdmapEntry{
			{
				Isuid:    isUID,
				Isgid:    isGID,
				Hostid:   1000,
				Maprange: 2,
				Nsid:     -1,
			},
		}

		assert.ErrorIs(t, err, nil)
		assert.Equal(t, idmaps, expected)

		idmaps, err = parseHostIDMapRange(isUID, isGID, "1000-1001,1002")
		expected = []idmap.IdmapEntry{
			{
				Isuid:    isUID,
				Isgid:    isGID,
				Hostid:   1000,
				Maprange: 2,
				Nsid:     -1,
			},
			{
				Isuid:    isUID,
				Isgid:    isGID,
				Hostid:   1002,
				Maprange: 1,
				Nsid:     -1,
			},
		}

		assert.ErrorIs(t, err, nil)
		assert.Equal(t, idmaps, expected)
	}
}

// checkContainerInstanceRestrictions runs the project restriction checks against a single
// container instance carrying the given config.
func checkContainerInstanceRestrictions(projectConfig map[string]string, instanceConfig map[string]string) error {
	proj := api.Project{
		Name: "proj1",
	}

	proj.Config = projectConfig

	inst := api.Instance{
		Name: "c1",
		Type: string(api.InstanceTypeContainer),
	}

	inst.Config = instanceConfig

	return checkRestrictions(proj, []api.Instance{inst}, []api.Profile{})
}

func TestProjectRestrictedContainerPrivilegeIsolated(t *testing.T) {
	isolatedProject := map[string]string{
		"restricted":                      "true",
		"restricted.containers.privilege": "isolated",
	}

	// A container that omits "security.idmap.isolated" must be rejected, because the key
	// defaults to non-isolated and the restriction must not be bypassable by simply
	// leaving it unset.
	err := checkContainerInstanceRestrictions(isolatedProject, map[string]string{})
	require.ErrorContains(t, err, "Non-isolated containers are forbidden")

	// An explicit "security.idmap.isolated=false" must be rejected.
	err = checkContainerInstanceRestrictions(isolatedProject, map[string]string{
		"security.idmap.isolated": "false",
	})
	require.ErrorContains(t, err, "Non-isolated containers are forbidden")

	// An explicit empty "security.idmap.isolated" must be rejected.
	err = checkContainerInstanceRestrictions(isolatedProject, map[string]string{
		"security.idmap.isolated": "",
	})
	require.ErrorContains(t, err, "Non-isolated containers are forbidden")

	// An isolated container must be allowed.
	err = checkContainerInstanceRestrictions(isolatedProject, map[string]string{
		"security.idmap.isolated": "true",
	})
	require.NoError(t, err)
}

func TestProjectRestrictedNICListEntries(t *testing.T) {
	project := api.Project{
		Name: "p1",
		ProjectPut: api.ProjectPut{
			Config: map[string]string{
				"restricted":             "true",
				"restricted.devices.nic": "allow",
			},
		},
	}

	list := func(n int) string {
		return strings.TrimSuffix(strings.Repeat("192.0.2.1,", n), ",")
	}

	tests := []struct {
		name    string
		device  map[string]string
		wantErr bool
	}{
		{name: "Routed addresses at the limit", device: map[string]string{"nictype": "routed", "ipv4.address": list(nicMaxListEntries)}},
		{name: "Routed addresses above the limit", device: map[string]string{"nictype": "routed", "ipv6.address": list(nicMaxListEntries + 1)}, wantErr: true},
		{name: "Routed routes above the limit", device: map[string]string{"nictype": "routed", "ipv4.routes": list(nicMaxListEntries + 1)}, wantErr: true},
		{name: "IPVLAN addresses above the limit", device: map[string]string{"nictype": "ipvlan", "ipv4.address": list(nicMaxListEntries + 1)}, wantErr: true},
		{name: "Bridged routes above the limit", device: map[string]string{"nictype": "bridged", "ipv4.routes": list(nicMaxListEntries + 1)}, wantErr: true},
		{name: "P2P routes at the limit", device: map[string]string{"nictype": "p2p", "ipv6.routes": list(nicMaxListEntries)}},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			tc.device["type"] = "nic"

			instances := []api.Instance{{
				Name: "c1",
				Type: "container",
				InstancePut: api.InstancePut{
					Devices: map[string]map[string]string{"eth0": tc.device},
				},
			}}

			err := checkRestrictions(project, instances, nil)
			if tc.wantErr {
				require.ErrorContains(t, err, "Too many entries")
			} else {
				require.NoError(t, err)
			}
		})
	}
}
