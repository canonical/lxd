package instance

import (
	"fmt"
	"os"

	"github.com/canonical/lxd/shared/idmap"
)

// RestrictContainerHostDir makes dirPath traversable only by host root and by root of a container using idmapSet.
// The directory gets mode 0710, owner host root and the host group of the container's root, so that root in the
// container can traverse it but cannot change it. A nil idmapSet, or one that does not map root, gives group 0.
func RestrictContainerHostDir(dirPath string, idmapSet *idmap.IdmapSet) error {
	rootGID := int64(0)
	if idmapSet != nil {
		_, rootGID = idmapSet.ShiftIntoNs(0, 0)
		if rootGID < 0 {
			rootGID = 0
		}
	}

	err := os.Chown(dirPath, 0, int(rootGID))
	if err != nil {
		return fmt.Errorf("Failed setting ownership of %q: %w", dirPath, err)
	}

	err = os.Chmod(dirPath, 0o710)
	if err != nil {
		return fmt.Errorf("Failed setting mode of %q: %w", dirPath, err)
	}

	return nil
}
