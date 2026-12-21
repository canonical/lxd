//go:build linux && cgo

package device

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/canonical/lxd/lxd/db"
	"github.com/canonical/lxd/lxd/db/cluster"
	"github.com/canonical/lxd/lxd/instance"
	"github.com/canonical/lxd/lxd/instance/instancetype"
	"github.com/canonical/lxd/lxd/instance/operationlock"
	"github.com/canonical/lxd/lxd/state"
	"github.com/canonical/lxd/shared/api"
)

type pciTestInstance struct {
	instance.Instance

	name       string
	project    string
	statusCode api.StatusCode
}

func (i *pciTestInstance) Name() string         { return i.name }
func (i *pciTestInstance) Project() api.Project { return api.Project{Name: i.project} }
func (i *pciTestInstance) Location() string     { return "none" }
func (i *pciTestInstance) State() string        { return strings.ToUpper(i.statusCode.String()) }
func (i *pciTestInstance) IsRunning() bool {
	return i.statusCode != api.Error && i.statusCode != api.Stopped
}

func (i *pciTestInstance) LocalConfig() map[string]string {
	return map[string]string{"volatile.uuid": i.name}
}

// TestClaimPCIDevice tests that a PCI device held by another instance cannot be claimed.
func TestClaimPCIDevice(t *testing.T) {
	const slot = "0000:01:00.0"

	tests := []struct {
		name        string
		holder      string         // Instance whose volatile config records the PCI slot.
		project     string         // Project of the holder.
		statusCode  api.StatusCode // Status of the holder.
		starting    bool
		expectedErr string
	}{
		{name: "Unused device"},
		{name: "Held by a running instance", holder: "v1", statusCode: api.Running, expectedErr: `PCI device "0000:01:00.0" is already in use by instance "v1"`},
		{name: "Held by an instance in an error state", holder: "v1", statusCode: api.Error, expectedErr: `PCI device "0000:01:00.0" is already in use by instance "v1"`},
		{name: "Held by a starting instance", holder: "v1", statusCode: api.Stopped, starting: true, expectedErr: `PCI device "0000:01:00.0" is already in use by instance "v1"`},
		{name: "Held by an instance in another project", holder: "v1", project: "other", statusCode: api.Running, expectedErr: `PCI device "0000:01:00.0" is already in use by an instance in another project`},
		{name: "Left over by a stopped instance", holder: "v1", statusCode: api.Stopped},
		{name: "Held by ourselves", holder: "v2", statusCode: api.Running},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			s, cleanup := state.NewTestState(t)
			defer cleanup()

			project := api.ProjectDefaultName
			if tt.project != "" {
				project = tt.project
			}

			if tt.holder != "" {
				err := s.DB.Cluster.Transaction(context.Background(), func(ctx context.Context, tx *db.ClusterTx) error {
					if project != api.ProjectDefaultName {
						_, err := cluster.CreateProject(ctx, tx.Tx(), cluster.Project{Name: project})
						if err != nil {
							return err
						}
					}

					id, err := cluster.CreateInstance(ctx, tx.Tx(), cluster.Instance{Project: project, Name: tt.holder, Node: "none", Type: instancetype.VM, Architecture: 1})
					if err != nil {
						return err
					}

					return cluster.CreateInstanceConfig(ctx, tx.Tx(), id, map[string]string{
						"volatile.uuid":                        tt.holder,
						"volatile.g1.last_state.pci.slot.name": slot,
					})
				})
				require.NoError(t, err)
			}

			if tt.starting {
				op, err := operationlock.Create(project, tt.holder, operationlock.ActionStart, false, false)
				require.NoError(t, err)

				defer op.Done(nil)
			}

			instanceLoad := instance.Load
			defer func() { instance.Load = instanceLoad }()

			instance.Load = func(_ *state.State, args db.InstanceArgs, p api.Project) (instance.Instance, error) {
				return &pciTestInstance{name: args.Name, project: p.Name, statusCode: tt.statusCode}, nil
			}

			d := &deviceCommon{state: s, inst: &pciTestInstance{name: "v2", project: api.ProjectDefaultName}, name: "g2"}

			unlock, err := d.claimPCIDevice(slot)
			if tt.expectedErr != "" {
				assert.EqualError(t, err, tt.expectedErr)
				return
			}

			require.NoError(t, err)
			unlock()
		})
	}
}

// TestPCIFunctionSlots tests finding the functions of a PCI device that share its IOMMU group.
func TestPCIFunctionSlots(t *testing.T) {
	sysPath := t.TempDir()
	groupPath := filepath.Join(sysPath, "0000:01:00.0", "iommu_group", "devices")
	require.NoError(t, os.MkdirAll(groupPath, 0700))

	for _, slot := range []string{"0000:01:00.0", "0000:01:00.1", "0000:02:00.0"} {
		require.NoError(t, os.WriteFile(filepath.Join(groupPath, slot), nil, 0600))
	}

	slots, err := pciFunctionSlots(sysPath, "0000:01:00.0")
	require.NoError(t, err)
	assert.Equal(t, []string{"0000:01:00.0", "0000:01:00.1"}, slots)

	// Without an IOMMU group only the device itself is returned.
	slots, err = pciFunctionSlots(sysPath, "0000:03:00.0")
	require.NoError(t, err)
	assert.Equal(t, []string{"0000:03:00.0"}, slots)
}
