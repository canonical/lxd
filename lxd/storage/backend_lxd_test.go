package storage

import (
	"context"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/canonical/lxd/shared/logger"
)

// TestRenameCustomVolumeSnapshotInvalidName checks that the backend refuses a new snapshot name that
// could escape the snapshot directory before it reaches the database or the driver.
func TestRenameCustomVolumeSnapshotInvalidName(t *testing.T) {
	require.NoError(t, logger.InitLogger("", "", true, true, nil))

	// The backend has no state or driver, so any call that gets past the name check would panic.
	b := &lxdBackend{logger: logger.AddContext(logger.Ctx{})}

	for _, newName := range []string{"", ".", "..", "a/b", `a\b`, "a b"} {
		err := b.RenameCustomVolumeSnapshot(context.Background(), "default", "vol/snap0", newName, nil)
		require.ErrorContains(t, err, "snapshot name", "new snapshot name %q", newName)
	}
}

// TestCreateCustomVolumeSnapshotInvalidName checks that the backend refuses a snapshot name that
// could escape the snapshot directory, such as one expanded from snapshots.pattern.
func TestCreateCustomVolumeSnapshotInvalidName(t *testing.T) {
	require.NoError(t, logger.InitLogger("", "", true, true, nil))

	// The backend has no state or driver, so any call that gets past the name check would panic.
	b := &lxdBackend{logger: logger.AddContext(logger.Ctx{})}

	for _, newName := range []string{"", ".", "..", "a/b", `a\b`, "a b"} {
		_, err := b.CreateCustomVolumeSnapshot(context.Background(), "default", "vol", newName, "", nil, nil)
		require.ErrorContains(t, err, "snapshot name", "new snapshot name %q", newName)
	}
}
