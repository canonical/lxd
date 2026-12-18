package drivers

import (
	"testing"

	"github.com/stretchr/testify/require"
)

// Test_zfs_validateDatasetHeader asserts that snapshot names provided by the peer in a ZFS
// migration header are rejected when they could escape the volume or are listed twice.
func Test_zfs_validateDatasetHeader(t *testing.T) {
	driver := &zfs{}

	tests := []struct {
		name      string
		datasets  []ZFSDataset
		wantError string
	}{
		{
			name:     "No snapshots",
			datasets: nil,
		},
		{
			name:     "Valid snapshots",
			datasets: []ZFSDataset{{Name: "snap0", GUID: "1"}, {Name: "snap1", GUID: "2"}},
		},
		{
			name:      "Traversal in the snapshot name is rejected",
			datasets:  []ZFSDataset{{Name: "snap0", GUID: "1"}, {Name: "x/../../../../etc/shadow", GUID: "2"}},
			wantError: `Invalid dataset snapshot name "x/../../../../etc/shadow": Invalid instance snapshot name "x/../../../../etc/shadow": Cannot contain *, spaces, forward or back slashes`,
		},
		{
			name:      "Dot dot as the snapshot name is rejected",
			datasets:  []ZFSDataset{{Name: "..", GUID: "1"}},
			wantError: `Invalid dataset snapshot name "..": Invalid instance snapshot name ".."`,
		},
		{
			name:      "Dot as the snapshot name is rejected",
			datasets:  []ZFSDataset{{Name: ".", GUID: "1"}},
			wantError: `Invalid dataset snapshot name "."`,
		},
		{
			name:      "Empty snapshot name is rejected",
			datasets:  []ZFSDataset{{Name: "", GUID: "1"}},
			wantError: `Invalid dataset snapshot name "": Invalid instance snapshot name, cannot be empty`,
		},
		{
			name:      "Duplicate snapshot name is rejected",
			datasets:  []ZFSDataset{{Name: "snap0", GUID: "1"}, {Name: "snap0", GUID: "2"}},
			wantError: `Dataset snapshot "snap0" is listed more than once`,
		},
	}

	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			err := driver.validateDatasetHeader(ZFSMetaDataHeader{SnapshotDatasets: test.datasets})
			if test.wantError != "" {
				require.EqualError(t, err, test.wantError)
			} else {
				require.NoError(t, err)
			}
		})
	}
}

// Test_zfs_validateSnapshotsToSync asserts that a ZFS migration refresh target only receives
// snapshots that were negotiated for the migration or that it already has.
func Test_zfs_validateSnapshotsToSync(t *testing.T) {
	driver := &zfs{}

	tests := []struct {
		name       string
		sync       []string
		negotiated []string
		local      []string
		wantError  string
	}{
		{
			name: "Nothing to sync",
		},
		{
			name:       "Negotiated snapshots",
			sync:       []string{"snap1", "snap2"},
			negotiated: []string{"snap1", "snap2"},
			local:      []string{"snap0"},
		},
		{
			name:       "Full resync includes snapshots already on the target",
			sync:       []string{"snap0", "snap1"},
			negotiated: []string{"snap1"},
			local:      []string{"snap0"},
		},
		{
			name:       "Snapshot neither negotiated nor on the target is rejected",
			sync:       []string{"snap1", "rogue"},
			negotiated: []string{"snap1"},
			local:      []string{"snap0"},
			wantError:  `Dataset snapshot "rogue" was not negotiated for this migration`,
		},
	}

	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			err := driver.validateSnapshotsToSync(test.sync, test.negotiated, test.local)
			if test.wantError != "" {
				require.EqualError(t, err, test.wantError)
			} else {
				require.NoError(t, err)
			}
		})
	}
}
