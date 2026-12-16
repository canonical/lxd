package instance

import (
	"errors"
	"fmt"
	"io/fs"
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

// CreateContainerHostDir creates dirPath, if it is missing, with the access that RestrictContainerHostDir gives.
// An existing dirPath is left as it is, as container start and the upgrade patch already restrict it.
func CreateContainerHostDir(dirPath string, idmapSet *idmap.IdmapSet) error {
	err := os.Mkdir(dirPath, 0o710)
	if err != nil {
		if errors.Is(err, fs.ErrExist) {
			return nil
		}

		return fmt.Errorf("Failed creating %q: %w", dirPath, err)
	}

	return RestrictContainerHostDir(dirPath, idmapSet)
}
