package migration

import (
	"testing"

	"github.com/stretchr/testify/require"
)

// TestValidateRequestedSnapshots asserts that a migration target can only request each offered snapshot once.
func TestValidateRequestedSnapshots(t *testing.T) {
	offered := []string{"snap0", "snap1", "snap2"}

	tests := []struct {
		name      string
		offered   []string
		requested []string
		wantError string
	}{
		{
			name:      "Nothing requested",
			offered:   offered,
			requested: nil,
		},
		{
			name:      "All offered snapshots",
			offered:   offered,
			requested: []string{"snap0", "snap1", "snap2"},
		},
		{
			name:      "Subset of the offered snapshots",
			offered:   offered,
			requested: []string{"snap1"},
		},
		{
			name:      "Snapshot the source never offered",
			offered:   offered,
			requested: []string{"snap0", "snap9"},
			wantError: `Requested snapshot "snap9" was not offered by the source`,
		},
		{
			name:      "Path traversal name",
			offered:   offered,
			requested: []string{"../../containers/other"},
			wantError: `Requested snapshot "../../containers/other" was not offered by the source`,
		},
		{
			name:      "Empty name",
			offered:   offered,
			requested: []string{""},
			wantError: `Requested snapshot "" was not offered by the source`,
		},
		{
			name:      "Snapshot requested when none was offered",
			offered:   nil,
			requested: []string{"snap0"},
			wantError: `Requested snapshot "snap0" was not offered by the source`,
		},
		{
			name:      "Duplicate of an offered snapshot",
			offered:   offered,
			requested: []string{"snap0", "snap1", "snap0"},
			wantError: `Requested snapshot "snap0" more than once`,
		},
	}

	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			err := ValidateRequestedSnapshots(test.offered, test.requested)
			if test.wantError != "" {
				require.EqualError(t, err, test.wantError)
			} else {
				require.NoError(t, err)
			}
		})
	}
}
