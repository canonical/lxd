package storage

import (
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/canonical/lxd/shared/logger"
)

// TestRenameCustomVolumeSnapshotInvalidName checks that the backend refuses a new snapshot name that
// could escape the snapshot directory before it reaches the database or the driver.
func TestRenameCustomVolumeSnapshotInvalidName(t *testing.T) {
	// The backend has no state or driver, so any call that gets past the name check would panic.
	b := &lxdBackend{logger: logger.Log}

	for _, newName := range []string{"", ".", "..", "a/b", `a\b`, "a b"} {
		err := b.RenameCustomVolumeSnapshot("default", "vol/snap0", newName, nil)
		require.Error(t, err, "new snapshot name %q", newName)
		require.Contains(t, err.Error(), "snapshot name", "new snapshot name %q", newName)
	}
}

// TestCreateCustomVolumeSnapshotInvalidName checks that the backend refuses a snapshot name that
// could escape the snapshot directory, such as one expanded from snapshots.pattern.
func TestCreateCustomVolumeSnapshotInvalidName(t *testing.T) {
	// The backend has no state or driver, so any call that gets past the name check would panic.
	b := &lxdBackend{logger: logger.Log}

	for _, newName := range []string{"", ".", "..", "a/b", `a\b`, "a b"} {
		err := b.CreateCustomVolumeSnapshot("default", "vol", newName, time.Time{}, nil)
		require.Error(t, err, "new snapshot name %q", newName)
		require.Contains(t, err.Error(), "snapshot name", "new snapshot name %q", newName)
	}
}
