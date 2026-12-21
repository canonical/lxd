package drivers

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"golang.org/x/sys/unix"

	"github.com/canonical/lxd/lxd/refcount"
	"github.com/canonical/lxd/shared/logger"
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
	require.ErrorContains(t, err, "No room for a recovery snapshot name")
}

func TestLVMCreateVolumeSnapshotNameInUse(t *testing.T) {
	t.Setenv("LXD_DIR", t.TempDir())
	d := &lvm{name: "pool"}
	vol := NewVolume(d, d.name, VolumeTypeCustom, ContentTypeFS, "target", nil, nil)
	snap, err := vol.NewSnapshot("a")
	require.NoError(t, err)
	require.NoError(t, os.MkdirAll(snap.MountPath(), 0o711))

	err = d.CreateVolumeSnapshot(snap, nil)
	require.ErrorIs(t, err, os.ErrExist)
	require.DirExists(t, snap.MountPath())
}

func TestLVMActivationSerialized(t *testing.T) {
	bin := t.TempDir()
	state := t.TempDir()
	vgName := "test-vg-serial"
	logFile := filepath.Join(state, "lvchange.log")
	entered := filepath.Join(state, "entered")
	release := filepath.Join(state, "release")

	script := fmt.Sprintf(`#!/bin/sh
echo "$*" >> %q
touch %q
while [ ! -e %q ]; do sleep 0.01; done
exit 0
`, logFile, entered, release)
	require.NoError(t, os.WriteFile(filepath.Join(bin, "lvchange"), []byte(script), 0o755))
	t.Setenv("PATH", bin+string(os.PathListSeparator)+os.Getenv("PATH"))

	d := &lvm{
		name:   "pool-" + filepath.Base(state),
		config: map[string]string{"lvm.use_thinpool": "false", "lvm.vg_name": vgName},
		logger: logger.AddContext(logger.Ctx{}),
	}

	parent := NewVolume(d, d.name, VolumeTypeContainer, ContentTypeFS, "c1", nil, d.config)
	snap := NewVolume(d, d.name, VolumeTypeContainer, ContentTypeFS, "c1/snap0", nil, d.config)

	require.Equal(t, d.activationRefCountName(parent), d.activationRefCountName(snap))
	t.Cleanup(func() {
		for refcount.Get(d.activationRefCountName(parent)) > 0 {
			d.activationRefCountDecrement(parent)
		}
	})

	// Hold activateVolume(snap) inside fake lvchange and verify activateVolume(parent)
	// waits on the shared origin lock rather than racing ahead.
	snapDone := make(chan error, 1)
	go func() {
		activated, err := d.activateVolume(snap)
		if err == nil && !activated {
			err = errors.New("expected snap activateVolume to run lvchange")
		}

		snapDone <- err
	}()

	require.Eventually(t, func() bool {
		_, err := os.Stat(entered)
		return err == nil
	}, 2*time.Second, 10*time.Millisecond)

	parentDone := make(chan error, 1)
	go func() {
		_, err := d.activateVolume(parent)
		parentDone <- err
	}()

	select {
	case err := <-parentDone:
		t.Fatalf("activateVolume(parent) returned before activateVolume(snap) released lock: %v", err)
	case <-time.After(50 * time.Millisecond):
	}

	require.NoError(t, os.WriteFile(release, nil, 0o600))
	require.NoError(t, <-snapDone)
	require.NoError(t, <-parentDone)
	require.Equal(t, uint(2), refcount.Get(d.activationRefCountName(parent)))

	logBytes, err := os.ReadFile(logFile)
	require.NoError(t, err)
	require.Len(t, strings.Split(strings.TrimSpace(string(logBytes)), "\n"), 2)

	// Verify deactivation and activationRefCountDecrementLocked also share the origin refcount.
	deactivated, err := d.deactivateVolume(snap)
	require.NoError(t, err)
	require.False(t, deactivated)
	require.Equal(t, uint(1), refcount.Get(d.activationRefCountName(parent)))

	d.activationRefCountDecrementLocked(parent)
	require.Equal(t, uint(0), refcount.Get(d.activationRefCountName(parent)))
}

func TestLVMThinpoolTmpSnapshotVolume(t *testing.T) {
	bin := t.TempDir()
	// Pretend the tmp snapshot LV exists while the original LV does not.
	require.NoError(t, os.WriteFile(filepath.Join(bin, "lvs"), []byte("#!/bin/sh\necho 1\n"), 0o755))
	t.Setenv("PATH", bin)

	d := &lvm{
		name:   "pool-" + filepath.Base(bin),
		config: map[string]string{"lvm.use_thinpool": "true", "lvm.vg_name": "test-vg-thin"},
		logger: logger.AddContext(logger.Ctx{}),
	}

	snap := NewVolume(d, d.name, VolumeTypeContainer, ContentTypeFS, "c1/snap0", nil, d.config)

	activeVol, exists, err := d.tmpSnapshotVolume(snap)
	require.NoError(t, err)
	require.True(t, exists)
	require.Equal(t, snap.name+tmpVolSuffix, activeVol.name)
	require.NotEqual(t, d.activationRefCountName(snap), d.activationRefCountName(activeVol))

	// Non-snapshot volume must bypass tmpSnapshotVolume without running lvs.
	parent := NewVolume(d, d.name, VolumeTypeContainer, ContentTypeFS, "c1", nil, d.config)
	got, exists, err := d.tmpSnapshotVolume(parent)
	require.NoError(t, err)
	require.False(t, exists)
	require.Equal(t, parent.name, got.name)
}
