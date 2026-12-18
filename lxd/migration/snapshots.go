package migration

import (
	"fmt"
)

// ValidateRequestedSnapshots returns an error unless the requested snapshot names are a subset of the offered names without duplicates.
func ValidateRequestedSnapshots(offered []string, requested []string) error {
	offeredNames := make(map[string]struct{}, len(offered))
	for _, name := range offered {
		offeredNames[name] = struct{}{}
	}

	seen := make(map[string]struct{}, len(requested))
	for _, name := range requested {
		_, found := offeredNames[name]
		if !found {
			return fmt.Errorf("Requested snapshot %q was not offered by the source", name)
		}

		_, found = seen[name]
		if found {
			return fmt.Errorf("Requested snapshot %q more than once", name)
		}

		seen[name] = struct{}{}
	}

	return nil
}
