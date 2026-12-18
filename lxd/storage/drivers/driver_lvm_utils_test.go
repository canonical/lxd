package drivers

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
	"golang.org/x/sys/unix"
)

func Example_lvm_parseLogicalVolumeName() {
	d := &lvm{}
	d.name = "pool"

	type testVol struct {
		lvName string
		parent Volume
	}

	parentCT := Volume{
		contentType: ContentTypeFS,
		volType:     VolumeTypeContainer,
		name:        "proj_testct-with-hyphens",
	}

	parentVM := Volume{
		contentType: ContentTypeBlock,
		volType:     VolumeTypeVM,
		name:        "proj_testvm-with-hyphens",
	}

	custVol := Volume{
		contentType: ContentTypeFS,
		volType:     VolumeTypeCustom,
		name:        "proj_testvol-with-hyphens.block", // .block ending doesn't indicate a block vol.
	}

	tests := []testVol{
		// Test container snapshots.
		{parent: parentCT, lvName: "containers_proj_testct--with--hyphens"},
		{parent: parentCT, lvName: "containers_proj_testct--with--hyphens-snap1--with--hyphens"},
		{parent: parentCT, lvName: "containers_proj_testct--with--hyphens-snap1--with--hyphens.block"},
		// Test container with name containing snapshot prefix.
		{parent: parentCT, lvName: "containers_proj_testct--with--hyphens--snap0"},
		// Test virtual machine snapshots.
		{parent: parentVM, lvName: "virtual-machines_proj_testvm--with--hyphens.block"},
		{parent: parentVM, lvName: "virtual-machines_proj_testvm--with--hyphens-snap1--with--hyphens.block"},
		{parent: parentVM, lvName: "virtual-machines_proj_testvm--with--hyphens-snap1--with--hyphens.block.block"},
		// Test custom volume filesystem snapshots.
		{parent: custVol, lvName: "custom_proj_testvol--with--hyphens.block"},
		{parent: custVol, lvName: "custom_proj_testvol--with--hyphens.block-snap1--with--hyphens.block"},
	}

	for _, test := range tests {
		snapName := d.parseLogicalVolumeSnapshot(test.parent, test.lvName)
		if snapName == "" {
			fmt.Printf("%s: Unrecognised\n", test.lvName)
		} else {
			fmt.Printf("%s: %s\n", test.lvName, snapName)
		}
	}

	// Output: containers_proj_testct--with--hyphens: Unrecognised
	// containers_proj_testct--with--hyphens-snap1--with--hyphens: snap1-with-hyphens
	// containers_proj_testct--with--hyphens-snap1--with--hyphens.block: snap1-with-hyphens.block
	// containers_proj_testct--with--hyphens--snap0: Unrecognised
	// virtual-machines_proj_testvm--with--hyphens.block: Unrecognised
	// virtual-machines_proj_testvm--with--hyphens-snap1--with--hyphens.block: snap1-with-hyphens
	// virtual-machines_proj_testvm--with--hyphens-snap1--with--hyphens.block.block: snap1-with-hyphens.block
	// custom_proj_testvol--with--hyphens.block: Unrecognised
	// custom_proj_testvol--with--hyphens.block-snap1--with--hyphens.block: snap1-with-hyphens.block
}

func TestLVMRsyncRefreshSnapshotName(t *testing.T) {
	const id = "abcdef01-2345-4678-9012-abcdef012345"
	d := &lvm{}
	d.config = map[string]string{"lvm.use_thinpool": "false"}
	vol := NewVolume(d, "pool", VolumeTypeCustom, ContentTypeFS, "v-v", nil, nil)

	// Report an existing snapshot named "0" when the shortened UUID is already in use.
	bin := t.TempDir()
	require.NoError(t, os.WriteFile(filepath.Join(bin, "lvs"), []byte("#!/bin/sh\necho custom_v--v-0\n"), 0o755))
	t.Setenv("PATH", bin)

	d.config["lvm.vg_name"] = "lxdtest-KGL-non-thinpool-lvm-migration"
	name, err := d.rsyncRefreshSnapshotName(vol, nil, id)
	require.NoError(t, err)
	require.Equal(t, strings.ReplaceAll(id, "-", ""), name)

	// Leave exactly one byte between the escaped LV name and the classic snapshot's -cow suffix.
	vgLen := unix.DM_NAME_LEN - 1 - len("-custom_v----v--a-cow")
	d.config["lvm.vg_name"] = strings.Repeat("v", vgLen)
	name, err = d.rsyncRefreshSnapshotName(vol, []string{"a"}, id)
	require.NoError(t, err)
	require.Equal(t, "1", name)

	d.config["lvm.vg_name"] += "v"
	_, err = d.rsyncRefreshSnapshotName(vol, nil, id)
	require.Error(t, err)
	require.Contains(t, err.Error(), "No room for a recovery snapshot name")
}

func TestLVMCreateVolumeSnapshotNameInUse(t *testing.T) {
	t.Setenv("LXD_DIR", t.TempDir())
	d := &lvm{common: common{name: "pool"}}
	vol := NewVolume(d, d.name, VolumeTypeCustom, ContentTypeFS, "target", nil, nil)
	snap, err := vol.NewSnapshot("a")
	require.NoError(t, err)
	require.NoError(t, os.MkdirAll(snap.MountPath(), 0o711))

	err = d.CreateVolumeSnapshot(snap, nil)
	require.ErrorIs(t, err, os.ErrExist)
	require.DirExists(t, snap.MountPath())
}
